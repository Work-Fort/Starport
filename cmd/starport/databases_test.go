// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	_ "embed"

	"github.com/Work-Fort/Starport/internal/app"
	"github.com/Work-Fort/Starport/internal/domain"
	"github.com/Work-Fort/Starport/internal/infra/dbtest"
	"github.com/Work-Fort/Starport/internal/infra/factory"
	"github.com/Work-Fort/Starport/internal/infra/nexus"
	"github.com/Work-Fort/Starport/internal/infra/secretfiles"
	"github.com/Work-Fort/Starport/internal/infra/sqlstore"
)

func decode64(t *testing.T, s string) []byte {
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		t.Error(err)
	}
	return b
}

func fails(t *testing.T, err, wanted error) {
	t.Helper()
	if !errors.Is(err, wanted) {
		t.Fatalf("%v, want %v", err, wanted)
	}
}

// world is everything around the service, which outlives it. Nexus and Factory are
// fakes, and what talks to them is real.
type world struct {
	*testing.T
	path, dir string
	store     *sqlstore.Store
	authority *authority
	service   *app.Service
	worker    *app.Worker
	tasks     *app.Tasks
	nexus     *dbNexus
	factory   *fakeFactory
	grants    []domain.Grant
	clock     time.Duration
	id        domain.InstallationID
	keys      int
}

// write puts a secret or credential where the service reads it.
func (w *world) write(name, content string) {
	w.Helper()
	file := filepath.Join(w.dir, name)
	must(w.T, os.MkdirAll(filepath.Dir(file), 0o700))
	must(w.T, os.WriteFile(file, []byte(content+"\n"), 0o600))
}

// enroll allows a project one more installation with the slug web.
func (w *world) enroll(n int, project string) {
	w.Helper()
	credential := fmt.Sprint("pin-", n)
	prefix := fmt.Sprintf("web%d.", n)
	w.write("credentials/"+credential, credential+"-token")
	w.factory.mu.Lock()
	w.factory.grants[credential+"-token"] = prefix
	w.factory.mu.Unlock()
	must(w.T, w.store.ApplyOperator(w.Context(), domain.Operator{Enrollments: []domain.Enrollment{{ID: fmt.Sprint("enr_", n), ProjectID: project, Slug: "web",
		PinPrefix: prefix, PinCredential: credential, PullCredential: "pull", NetworkCIDR: fmt.Sprintf("10.91.%d.0/24", n), RestoreCIDR: fmt.Sprintf("10.92.%d.0/24", n), Secrets: []string{"sec_db"}}}}))
}

func (w *world) allow(grants ...domain.Grant) {
	w.Helper()
	w.grants = append(w.grants, grants...)
	must(w.T, w.store.ApplyOperator(w.Context(), domain.Operator{Grants: w.grants}))
}

func (w *world) submit(caller domain.Principal, c domain.Change) (domain.Operation, error) {
	w.Helper()
	w.keys++
	c.Caller, c.Key = caller, fmt.Sprint("change", w.keys)
	if c.Kind == domain.OperationDeploy {
		c.Slug, c.DisplayName = "web", "Web"
	} else {
		c.ProjectID, c.Installation, c.Expected = "prj_1", w.id, w.generation()
	}
	if c.Kind == domain.OperationDeploy || c.Kind == domain.OperationRollout && c.Release == nil {
		c.Release = &domain.Release{Components: []domain.Component{{Name: "web", Role: domain.RoleWorker, Cores: 1, MemoryMiB: 64,
			Image: domain.ImageRef{Repository: "web", Digest: digest("a")}, SecretFiles: job().SecretFiles}}}
	}
	return w.service.Submit(w.Context(), c)
}

func newWorld(t *testing.T, path string) *world {
	t.Helper()
	w := &world{T: t, path: path, dir: dbtest.Dir(t), factory: newFactory(t)}
	var url string
	w.nexus, url = startNexus(t)
	w.write("secrets/sec_db/ver_1", "hunter2-one")
	w.write("secrets/sec_db/ver_2", "hunter2-two")
	w.write("credentials/nexus", "nexus-token")
	w.write("credentials/pull", "pull-token")
	w.factory.grants["pull-token"] = "read"
	w.factory.images["repo_postgres@"+digest("c")] = true
	w.factory.images["repo_migrate@"+digest("d")] = true
	w.restart()
	must(t, w.store.ApplyOperator(t.Context(), domain.Operator{Settings: &domain.Settings{FactoryURL: w.factory.url, RegistryHost: "registry.example",
		NexusURL: url, NexusCredential: "nexus"}, SecretGrants: []domain.SecretGrant{{Principal: "user:admin", Ref: "sec_db"}, {Principal: "user:other", Ref: "sec_db"}}}))
	w.enroll(1, "prj_1")
	w.allow(domain.Grant{Principal: "user:admin", ProjectID: "prj_1", Permission: domain.PermissionAdmin},
		domain.Grant{Principal: "user:writer", ProjectID: "prj_1", Permission: domain.PermissionWrite},
		domain.Grant{Principal: "user:other", ProjectID: "prj_2", Permission: domain.PermissionAdmin},
		domain.Grant{Principal: "user:other", ProjectID: "prj_2", Permission: domain.PermissionRunJob})
	o, err := w.submit("user:admin", domain.Change{Kind: domain.OperationDeploy, ProjectID: "prj_1"})
	must(t, err)
	w.id = o.InstallationID
	w.nexus.networks["net_app"], w.nexus.networks["net_quarantine"] = networksOf("net_app", "net_quarantine", w.id, 1)
	w.allow(domain.Grant{Principal: "user:runner", ProjectID: "prj_1", Installation: w.id, Permission: domain.PermissionRead},
		domain.Grant{Principal: "user:runner", ProjectID: "prj_1", Installation: w.id, Permission: domain.PermissionRunJob})
	return w
}

// networksOf returns the networks that Starport makes for an installation with the nth
// enrollment.
func networksOf(app, quarantine string, id domain.InstallationID, n int) (obj, obj) {
	sum := sha256.Sum256(fmt.Appendf(nil, "%q", []any{id}))
	short := hex.EncodeToString(sum[:6])
	return obj{"id": app, "name": "starport-" + short, "cidr": fmt.Sprintf("10.91.%d.0/24", n), "isolation": "strict", "vpn_expose": false, "firewall_rules": []any{}},
		obj{"id": quarantine, "name": "sp-rst-" + short, "cidr": fmt.Sprintf("10.92.%d.0/24", n), "isolation": "strict", "vpn_expose": false, "firewall_rules": []any{}}
}

func (w *world) databases() nexus.Databases {
	return nexus.NewDatabases(nexus.New(w.store, secretfiles.New(w.dir)))
}

// restart ends the service, and starts another one on the same database.
func (w *world) restart() {
	w.Helper()
	if w.store != nil {
		must(w.T, w.store.Close())
	}
	s, err := sqlstore.Open(context.Background(), w.path)
	must(w.T, err)
	w.store, w.authority = s, &authority{Store: s}
	w.Cleanup(func() { _ = s.Close() })
	secrets := secretfiles.New(w.dir)
	w.worker = app.NewWorker(s, app.Runtimes{Databases: w.databases(), Jobs: nexus.NewJobs(nexus.New(s, secrets)), Secrets: secrets,
		Registry: factory.New(s, secrets), Now: func() time.Time { return time.Now().Add(w.clock) }})
	w.service = app.NewService(w.authority, s, s)
	w.tasks = app.NewTasks(w.service, s)
}

func spec() domain.DatabaseSpec {
	return domain.DatabaseSpec{EngineVersion: "17", Image: domain.ImageRef{Repository: "repo_postgres", Digest: digest("c")}, StorageGiB: 20,
		Resources: domain.Resources{Cores: 2, MemoryMiB: 2048}, Role: "app", Credential: domain.SecretVersion{Ref: "sec_db", Version: "ver_1"}}
}

func (w *world) ensure(s domain.DatabaseSpec) domain.Database {
	w.Helper()
	d, err := w.store.EnsureDatabase(w.Context(), domain.NewDatabase{InstallationID: w.id, Network: "net_app", Quarantine: "net_quarantine", Spec: s})
	must(w.T, err)
	return d
}

// components has the runtime do whatever is asked of it.
func (w *world) components() {
	w.Helper()
	ops, err := w.store.OpenOperations(w.Context(), 10)
	must(w.T, err)
	for _, o := range ops {
		must(w.T, w.store.CompleteOperation(w.Context(), o.ID, domain.Observation{ResourceID: "r", Generation: o.Generation, State: o.Desired}))
	}
}

func (w *world) pass() {
	w.Helper()
	if err := w.worker.Pass(w.Context()); err != nil {
		w.Log(err)
	}
}

func (w *world) database() domain.Database {
	w.Helper()
	d, err := w.store.Database(w.Context(), w.id)
	must(w.T, err)
	return d
}

func (w *world) generation() int64 {
	w.Helper()
	i, err := w.store.Installation(w.Context(), w.id)
	must(w.T, err)
	return i.Generation
}

// up is a world with a database that runs.
func up(t *testing.T, path string) *world {
	w := newWorld(t, path)
	w.ensure(spec())
	w.components()
	w.pass()
	if d := w.database(); d.State != domain.DatabaseRunning || d.Ready != d.Epoch || d.Writer != d.Epoch {
		t.Fatalf("it doesn't run: %+v", d)
	}
	return w
}

func (w *world) request(caller domain.Principal, n domain.NewTask) (domain.Task, error) {
	w.Helper()
	w.keys++
	n.InstallationID, n.Expected, n.IdempotencyKey = w.id, w.generation(), fmt.Sprint("key", w.keys)
	return w.tasks.Request(w.Context(), caller, "prj_1", n)
}

// finish passes until the task has ended.
func (w *world) finish(id domain.OperationID) domain.Task {
	w.Helper()
	for range 12 {
		w.pass()
		task, err := w.store.Task(w.Context(), id)
		must(w.T, err)
		if !task.FinishedAt.IsZero() {
			return task
		}
	}
	w.Fatal("the task doesn't end")
	return domain.Task{}
}

func (w *world) do(n domain.NewTask) domain.Task {
	w.Helper()
	task, err := w.request("user:admin", n)
	must(w.T, err)
	if task = w.finish(task.ID); task.State != domain.TaskSucceeded {
		w.Fatalf("%+v", task)
	}
	w.components()
	return task
}

func each(t *testing.T, test func(t *testing.T, path string)) {
	t.Parallel()
	dbtest.Each(t, test)
}

func TestTheDatabaseIsPrivate(t *testing.T) {
	each(t, func(t *testing.T, path string) {
		w := up(t, path)
		vm := w.nexus.one("sp-db")
		if vm.body["network_id"] != "net_app" || vm.body["project_id"] != "prj_1" || vm.body["image"] != "registry.example/apps/repo_postgres@"+digest("c") {
			t.Errorf("%v", vm.body)
		}
		env, err := json.Marshal(vm.body["env"])
		must(t, err)
		if bytes.Contains(env, []byte("hunter2")) || vm.body["secret_files"] != nil {
			t.Error("the password is in the environment, or was sent before Nexus was checked")
		}
		if p := w.factory.pins["repo_postgres/web1.database.deployed"]; len(w.factory.pins) != 1 || p.digest != digest("c") {
			t.Errorf("pins %v", w.factory.pins)
		}
		if pins, err := w.store.Pins(t.Context(), w.id); err != nil || len(pins) != 1 || pins[0].Revision != 1 {
			t.Errorf("%+v, %v", pins, err)
		}

	})
}

// spoiled are networks that aren't as Starport makes them, and members that it
// didn't put there.
var spoiled = map[string]func(network obj, foreign func(labels obj)){
	"vpc":         func(n obj, _ func(obj)) { n["isolation"] = "vpc" },
	"none":        func(n obj, _ func(obj)) { n["isolation"] = "none" },
	"sandbox":     func(n obj, _ func(obj)) { n["isolation"] = "sandbox" },
	"unknown":     func(n obj, _ func(obj)) { delete(n, "isolation") },
	"on the VPN":  func(n obj, _ func(obj)) { n["vpn_expose"] = true },
	"a deny rule": func(n obj, _ func(obj)) { n["firewall_rules"] = []obj{{"direction": "egress", "action": "deny"}} },
	"an allow rule": func(n obj, _ func(obj)) {
		n["firewall_rules"] = []obj{{"direction": "egress", "action": "allow", "cidr": "10.0.0.0/8"}}
	},
	"another block": func(n obj, _ func(obj)) { n["cidr"] = "10.99.0.0/24" },
	"a stranger":    func(_ obj, foreign func(obj)) { foreign(nil) },
	"another tenant": func(_ obj, foreign func(obj)) {
		foreign(obj{"starport.network": "starport-other", "starport.key": "spd_other"})
	},
}

// stranger puts a VM on network that Starport didn't make for it.
func (n *dbNexus) stranger(network obj) func(labels obj) {
	return func(labels obj) {
		n.foreign = []obj{{"id": "vm_x", "name": "x", "state": "running", "network_id": network["id"], "labels": labels}}
	}
}

func TestNoDatabaseOrJobOnAnOpenNetwork(t *testing.T) {
	t.Parallel()
	changes := maps.Clone(spoiled)
	changes["another name"] = func(n obj, _ func(obj)) { n["name"] = "starport-other" }
	changes["another ID"] = func(n obj, _ func(obj)) { n["id"] = "net_other" }
	for name, spoil := range changes {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, path string) {
				w := newWorld(t, path)
				w.ensure(spec())
				network := w.nexus.networks["net_app"]
				good := maps.Clone(network)
				spoil(network, w.nexus.stranger(network))
				fails(t, w.worker.Pass(t.Context()), domain.ErrPermissionDenied)
				if w.nexus.one("sp-db") != nil {
					t.Fatal("a database runs there")
				}
				w.nexus.networks["net_app"], w.nexus.foreign = good, nil
				w.components()
				w.pass()
				if w.nexus.one("sp-db") == nil {
					t.Fatal("no database runs on the good one")
				}
				w.approve(domain.JobBootstrap)
				_, err := w.request("user:runner", domain.NewTask{Kind: domain.OperationJob, Purpose: domain.JobBootstrap, Job: job()})
				must(t, err)
				w.nexus.networks["net_app"] = network
				spoil(network, w.nexus.stranger(network))
				fails(t, w.worker.Pass(t.Context()), domain.ErrPermissionDenied)
				if w.nexus.one("sp-job") != nil {
					t.Error("a job runs there")
				}
			})
		})
	}
}

// TestARestoreIsCheckedApart: nothing else is on the network for it, not even
// another VM of Starport's, and it has no port on the host.
func TestARestoreIsCheckedApart(t *testing.T) {
	t.Parallel()
	changes := maps.Clone(spoiled)
	changes["another check"] = nil
	changes["a published port"] = nil
	for name, spoil := range changes {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, path string) {
				w := up(t, path)
				backup := w.do(domain.NewTask{Kind: domain.OperationBackup})
				network := w.nexus.networks["net_quarantine"]
				good := maps.Clone(network)
				switch name {
				case "another check":
					w.nexus.stranger(network)(obj{"starport.network": network["name"], "starport.key": "spo_other"})
				case "a published port":
					w.nexus.publishes = true
				default:
					spoil(network, w.nexus.stranger(network))
				}
				task, err := w.request("user:admin", domain.NewTask{Kind: domain.OperationRestore, BackupID: backup.BackupID, Target: "again"})
				must(t, err)
				before := w.database()
				fails(t, w.worker.Pass(t.Context()), domain.ErrPermissionDenied)
				if after := w.database(); after.Drive != before.Drive || len(w.nexus.vms) != 1 {
					t.Fatalf("%d VMs, %+v", len(w.nexus.vms), after)
				}
				w.nexus.networks["net_quarantine"], w.nexus.foreign, w.nexus.publishes = good, nil, false
				if task = w.finish(task.ID); task.State != domain.TaskSucceeded {
					t.Errorf("%+v", task)
				}
			})
		})
	}
}

func TestRetentionIsTheDefaultAndTheOnlyPolicy(t *testing.T) {
	each(t, func(t *testing.T, path string) {
		w := up(t, path)
		before := w.database()
		if before.Spec.Retention != domain.RetentionRetain {
			t.Fatalf("retention %q", before.Spec.Retention)
		}
		deleting := spec()
		deleting.Retention = "delete"
		_, err := w.store.EnsureDatabase(t.Context(), domain.NewDatabase{InstallationID: w.id, Network: "net_app", Quarantine: "net_quarantine", Spec: deleting})
		fails(t, err, domain.ErrInvalid)

		_, err = w.submit("user:writer", domain.Change{Kind: domain.OperationUninstall})
		fails(t, err, domain.ErrPermissionDenied)
		_, err = w.submit("user:admin", domain.Change{Kind: domain.OperationUninstall})
		must(t, err)
		w.restart()
		w.pass()
		if w.nexus.one("sp-db").state != "running" {
			t.Error("the database stopped before the components")
		}
		_, err = w.submit("user:admin", domain.Change{Kind: domain.OperationStart})
		fails(t, err, domain.ErrUninstalled)
		w.components()
		w.restart()
		w.pass()
		i, err := w.store.Installation(t.Context(), w.id)
		must(t, err)
		after := w.database()
		if i.UninstalledAt.IsZero() || !i.UninstallRequested || i.Slug != "web" {
			t.Errorf("%+v", i)
		}
		if after.ID != before.ID || after.Drive != before.Drive || after.State != domain.DatabaseRetained || after.Writer != 0 {
			t.Errorf("%+v", after)
		}
		if d := w.nexus.drive(before.Drive); d == nil || d.vm != "" || w.nexus.one("sp-db") != nil {
			t.Error("the drive is gone or in use")
		}
		_, err = w.request("user:admin", domain.NewTask{Kind: domain.OperationBackup})
		fails(t, err, domain.ErrUninstalled)
		w.pass()
		if w.nexus.one("sp-db") != nil {
			t.Error("a retained database runs again")
		}
		// The slug is free. The new installation gets nothing of the old one.
		_, err = w.submit("user:admin", domain.Change{Kind: domain.OperationDeploy, ProjectID: "prj_1"})
		fails(t, err, domain.ErrPermissionDenied) // the enrollment was for the one before
		w.enroll(2, "prj_1")
		again, err := w.submit("user:admin", domain.Change{Kind: domain.OperationDeploy, ProjectID: "prj_1"})
		must(t, err)
		_, err = w.store.Database(t.Context(), again.InstallationID)
		fails(t, err, domain.ErrNotFound)
	})
}

func TestThereIsNeverASecondWriter(t *testing.T) {
	each(t, func(t *testing.T, path string) {
		w := up(t, path)
		d := w.database()
		bigger := spec()
		bigger.Resources.Cores = 4
		w.ensure(bigger)
		fails(t, w.store.ClaimWriter(t.Context(), d.ID, d.Epoch+1, d.Drive), domain.ErrSingleWriter)

		// While Nexus doesn't say that the first one has stopped, no other starts.
		w.nexus.down = true
		w.pass()
		if now := w.database(); now.Writer != d.Epoch {
			t.Fatalf("%+v", now)
		}
		w.nexus.down = false
		first := w.nexus.one("sp-db").id
		w.pass()
		if now := w.database(); now.Writer != now.Epoch || now.Epoch <= d.Epoch || w.nexus.one("sp-db").id == first {
			t.Fatalf("%+v", now)
		}

		// Something else has the drive: Starport doesn't take it away.
		w.nexus.mu.Lock()
		vm := w.nexus.vms[w.nexus.one2("sp-db")]
		vm.state = "stopped"
		w.nexus.drive(d.Drive).vm = "vm_foreign"
		w.nexus.mu.Unlock()
		fails(t, w.worker.Pass(t.Context()), domain.ErrSingleWriter)
		if vm.state == "running" || w.nexus.drive(d.Drive).vm != "vm_foreign" {
			t.Error("there are two writers")
		}
	})
}

// TestALateInstanceIsRemoved has one from an epoch that was given up already, as
// when two processes overlap in a rolling deploy.
func TestALateInstanceIsRemoved(t *testing.T) {
	each(t, func(t *testing.T, path string) {
		w := up(t, path)
		d, late := w.database(), w.nexus.one("sp-db").id
		must(t, w.store.ReleaseWriter(t.Context(), d.ID, d.Epoch, d.State))
		w.pass()
		now, vm := w.database(), w.nexus.one("sp-db")
		if vm == nil || vm.id == late || w.nexus.drive(d.Drive).vm != vm.id || now.Ready != d.Epoch+1 || w.nexus.conflicts != 0 {
			t.Errorf("%+v", now)
		}
		// The one before can't be brought back, nor take the new one away.
		fails(t, w.store.ClaimWriter(t.Context(), d.ID, d.Epoch, d.Drive), domain.ErrSingleWriter)
		fails(t, w.databases().Fence(t.Context(), string(d.ID), d.Epoch, d.Drive), domain.ErrStale)
		if w.nexus.one("sp-db") != vm || vm.state != "running" {
			t.Error("a late fence stopped the new instance")
		}
	})
}

func (n *dbNexus) one2(prefix string) string {
	for name := range n.vms {
		if strings.HasPrefix(name, prefix) {
			return name
		}
	}
	return ""
}

func TestBackupAndRestore(t *testing.T) {
	each(t, func(t *testing.T, path string) {
		w := up(t, path)
		generation := w.generation()
		backup := w.do(domain.NewTask{Kind: domain.OperationBackup})
		if w.generation() != generation || w.database().LastBackupAt.IsZero() {
			t.Error("a backup raised the generation or wasn't recorded")
		}
		live := w.database()

		for _, c := range []struct {
			n    domain.NewTask
			want error
		}{
			{domain.NewTask{BackupID: "spb_other", Target: "fresh"}, domain.ErrNotFound},
			{domain.NewTask{Target: "fresh"}, domain.ErrInvalid},
			{domain.NewTask{BackupID: backup.BackupID}, domain.ErrInvalid},
			{domain.NewTask{BackupID: backup.BackupID, Target: "data"}, domain.ErrConflict}, // the drive in use
			{domain.NewTask{BackupID: backup.BackupID, Target: "fresh", StorageGiB: 10}, domain.ErrInvalid},
		} {
			c.n.Kind = domain.OperationRestore
			_, err := w.request("user:admin", c.n)
			fails(t, err, c.want)
		}
		_, err := w.request("user:writer", domain.NewTask{Kind: domain.OperationRestore, BackupID: backup.BackupID, Target: "fresh"})
		fails(t, err, domain.ErrPermissionDenied)

		// A fresh drive that fails its check never replaces the one in use.
		w.nexus.fail = func(mode string) bool { return mode == "verify" }
		bad, err := w.request("user:admin", domain.NewTask{Kind: domain.OperationRestore, BackupID: backup.BackupID, Target: "bad"})
		must(t, err)
		if bad = w.finish(bad.ID); bad.State != domain.TaskFailed || w.database().Drive != live.Drive || w.database().Writer == 0 {
			t.Fatalf("%+v, %+v", bad, w.database())
		}
		w.nexus.fail = nil
		w.components()

		w.do(domain.NewTask{Kind: domain.OperationRestore, BackupID: backup.BackupID, Target: "fresh"})
		now := w.database()
		if now.Drive == live.Drive || !slices.Equal(now.RetainedDrives, []string{live.Drive}) || now.ID != live.ID || now.State != domain.DatabaseRunning {
			t.Fatalf("%+v", now)
		}
		if d := w.nexus.drive(live.Drive); d == nil || d.vm != "" {
			t.Error("the drive before isn't kept, or is in use")
		}
		if w.generation() != generation+2 {
			t.Errorf("generation %d", w.generation())
		}
		_, err = w.request("user:admin", domain.NewTask{Kind: domain.OperationRestore, BackupID: backup.BackupID, Target: "fresh"})
		fails(t, err, domain.ErrConflict)
	})
}

// TestEveryAnswerCanBeLost loses the answer to each change in turn, and restarts
// the service then. What there is in the end is always the same.
func TestEveryAnswerCanBeLost(t *testing.T) {
	t.Parallel()
	for lost := 1; ; lost++ {
		w := newWorld(t, dbtest.File(t))
		w.nexus.loseAt = lost
		w.ensure(spec())
		w.components()
		for range 4 {
			w.pass()
			w.restart()
		}
		run := func(n domain.NewTask) domain.Task {
			task, err := w.request("user:admin", n)
			must(t, err)
			for range 12 {
				w.pass()
				w.restart()
				if task, err = w.store.Task(t.Context(), task.ID); err != nil || task.State == domain.TaskSucceeded {
					break
				}
			}
			if err != nil || task.State != domain.TaskSucceeded {
				t.Fatalf("lost %d: %+v, %v", lost, task, err)
			}
			w.components()
			return task
		}
		backup := run(domain.NewTask{Kind: domain.OperationBackup})
		run(domain.NewTask{Kind: domain.OperationRestore, BackupID: backup.BackupID, Target: "fresh"})
		run(domain.NewTask{Kind: domain.OperationRotate, Version: "ver_2"})
		d := w.database()
		vm := w.nexus.one("sp-db")
		if len(w.nexus.drives) != 2 || len(w.nexus.snapshots) != 1 || w.nexus.conflicts != 0 || vm == nil || w.nexus.drive(d.Drive).vm != vm.id {
			t.Fatalf("lost %d: %d drives, %d snapshots, %d second writers", lost, len(w.nexus.drives), len(w.nexus.snapshots), w.nexus.conflicts)
		}
		if d.State != domain.DatabaseRunning || d.Spec.Credential.Version != "ver_2" || !slices.Equal(d.Retired, []string{"ver_1"}) || len(d.RetainedDrives) != 1 {
			t.Fatalf("lost %d: %+v", lost, d)
		}
		if w.nexus.changes < lost {
			if lost < 15 {
				t.Errorf("only %d changes", w.nexus.changes)
			}
			return
		}
	}
}

func TestRotationOnlyGoesForward(t *testing.T) {
	each(t, func(t *testing.T, path string) {
		w := up(t, path)
		for _, version := range []string{"", "latest", "ver_1"} {
			_, err := w.request("user:admin", domain.NewTask{Kind: domain.OperationRotate, Version: version})
			fails(t, err, domain.ErrInvalid)
		}
		missing, err := w.request("user:admin", domain.NewTask{Kind: domain.OperationRotate, Version: "ver_3"})
		must(t, err)
		instance := w.nexus.one("sp-db").id
		w.pass()
		if missing, err = w.store.Task(t.Context(), missing.ID); err != nil || missing.State != domain.TaskBlocked || missing.Code != domain.FailureSecretsMissing {
			t.Fatalf("%+v, %v", missing, err)
		}
		if d := w.database(); d.Pending != "" || w.nexus.one("sp-db").id != instance {
			t.Error("the database was touched without a new password")
		}
		// Components wait for the password, and other changes for the rotation.
		if ops, err := w.store.OpenOperations(t.Context(), 9); err != nil || len(ops) != 0 {
			t.Errorf("%+v, %v", ops, err)
		}
		_, err = w.submit("user:admin", domain.Change{Kind: domain.OperationStop})
		fails(t, err, domain.ErrInProgress)

		w.write("secrets/sec_db/ver_3", "hunter2-three")
		// The role may have it already when this fails, so it doesn't end.
		w.nexus.fail = func(mode string) bool { return mode == "serve" }
		for range 7 {
			w.pass()
		}
		if got, err := w.store.Task(t.Context(), missing.ID); err != nil || !got.FinishedAt.IsZero() || w.database().Pending != "ver_3" {
			t.Fatalf("%+v, %v", got, err)
		}
		w.nexus.fail = nil
		if got := w.finish(missing.ID); got.State != domain.TaskSucceeded {
			t.Fatalf("%+v", got)
		}
		w.components()
		d := w.database()
		if d.Spec.Credential.Version != "ver_3" || !slices.Equal(d.Retired, []string{"ver_1"}) || d.Pending != "" {
			t.Errorf("%+v", d)
		}
		_, err = w.request("user:admin", domain.NewTask{Kind: domain.OperationRotate, Version: "ver_1"})
		fails(t, err, domain.ErrInvalid)

		// The components have the new version in a revision of its own, and no release
		// can name the old one.
		i, err := w.store.Installation(t.Context(), w.id)
		must(t, err)
		r, err := w.store.Revision(t.Context(), i.ActiveRevision)
		if err != nil || r.Sequence != 2 || r.Release.Components[0].SecretFiles[0].Version != "ver_3" {
			t.Errorf("%+v, %v", r, err)
		}
		_, err = w.submit("user:admin", domain.Change{Kind: domain.OperationRollout})
		fails(t, err, domain.ErrInvalid)
		_, err = w.submit("user:admin", domain.Change{Kind: domain.OperationRollout, Release: &r.Release})
		must(t, err)
	})
}

func job() domain.JobSpec {
	return domain.JobSpec{Name: "bootstrap", Image: domain.ImageRef{Repository: "repo_migrate", Digest: digest("d")},
		Resources: domain.Resources{Cores: 1, MemoryMiB: 512}, MaxDurationSec: 600,
		SecretFiles: []domain.SecretFile{{Filename: "db-password", Ref: "sec_db", Version: "ver_1", UID: 1000}}}
}

func (w *world) approve(p domain.JobPurpose) domain.JobApproval {
	w.Helper()
	a := domain.JobApproval{Purpose: p, Image: job().Image, Network: "net_app", Secrets: []domain.SecretVersion{{Ref: "sec_db", Version: "ver_1"}}}
	must(w.T, w.store.ApproveJob(w.Context(), w.id, a))
	return a
}

func TestAnAdHocJobRunsOnce(t *testing.T) {
	each(t, func(t *testing.T, path string) {
		w := up(t, path)
		n := domain.NewTask{Kind: domain.OperationJob, Purpose: domain.JobBootstrap, Job: job()}
		w.approve(domain.JobBootstrap)
		for caller, want := range map[domain.Principal]error{"user:writer": domain.ErrPermissionDenied, "user:admin": domain.ErrPermissionDenied, "user:other": domain.ErrNotFound, "user:nobody": domain.ErrNotFound} {
			_, err := w.request(caller, n)
			fails(t, err, want)
		}
		if tasks, err := w.store.OpenTasks(t.Context(), 9); err != nil || len(tasks) != 0 || w.nexus.one("sp-job") != nil {
			t.Fatalf("a refusal left something: %+v, %v", tasks, err)
		}
		migration := n
		migration.Purpose = domain.JobMigration
		_, err := w.request("user:runner", migration)
		fails(t, err, domain.ErrInvalid)

		generation := w.generation()
		task, err := w.request("user:runner", n)
		must(t, err)
		w.pass()
		vm := w.nexus.one("sp-job")
		if vm == nil || vm.started != 1 || vm.body["network_id"] != "net_app" || vm.body["restart_policy"] != "none" || vm.told["STARPORT_DATABASE_HOST"] != w.nexus.one("sp-db").ip || len(vm.told) != 4 {
			t.Fatalf("%+v", vm)
		}
		if files := vm.secrets; len(files) != 1 || files[0].(obj)["name"] != "db-password" {
			t.Errorf("it has %d secret files", len(files))
		}
		w.nexus.end(vm, obj{"exit_reason": "exited", "last_exit_code": 0})
		if task = w.finish(task.ID); task.State != domain.TaskSucceeded || w.generation() != generation || vm.started != 1 {
			t.Errorf("%+v, started %d times", task, vm.started)
		}

		// One that doesn't end is stopped, and has failed.
		task, err = w.request("user:runner", n)
		must(t, err)
		w.pass()
		w.clock = 11 * time.Minute
		if task = w.finish(task.ID); task.State != domain.TaskFailed || task.Code != domain.FailureJob {
			t.Errorf("%+v", task)
		}
	})
}

func migration(w *world) app.Migration {
	return app.Migration{Kind: domain.OperationRollout, InstallationID: w.id, Generation: w.generation(), Compatibility: domain.CompatibleBackward, Job: job(),
		Binding: domain.MigrationBinding{RolloutID: "spo_r", RevisionID: "spr_2", DatabaseID: w.database().ID}}
}

// TestAnUnknownMigrationBlocksTheSwitch until Nexus says what it did. Nothing else
// ends it.
func TestAnUnknownMigrationBlocksTheSwitch(t *testing.T) {
	for _, c := range []struct {
		name     string
		exitCode int
		action   domain.MigrationAction
		why      error
	}{
		{"succeeded", 0, domain.MigrationSwitch, nil},
		{"failed", 1, domain.MigrationFail, domain.ErrJobFailed},
	} {
		t.Run(c.name, func(t *testing.T) { unknownMigration(t, c.exitCode, c.action, c.why) })
	}
}

func unknownMigration(t *testing.T, exitCode int, outcome domain.MigrationAction, why error) {
	each(t, func(t *testing.T, path string) {
		w := up(t, path)
		m := migration(w)
		step := func(want domain.MigrationAction, why error) {
			t.Helper()
			action, err := w.worker.StepMigration(t.Context(), m)
			if action != want || !errors.Is(err, why) {
				t.Fatalf("%s, %v; want %s, %v", action, err, want, why)
			}
		}
		for _, c := range []domain.Compatibility{domain.DestructiveNoBack, domain.MajorUpgrade} {
			m.Compatibility = c
			step(domain.MigrationFail, domain.ErrNotAutomatic)
		}
		m.Compatibility = domain.CompatibleBackward
		step(domain.MigrationFail, domain.ErrPermissionDenied) // nobody approved it
		if w.nexus.one("sp-job") != nil {
			t.Fatal("a refused migration ran")
		}
		approval := w.approve(domain.JobMigration)

		// The answer to the start is lost. It ran, and Starport finds that out.
		w.nexus.loseAt = w.nexus.changes + 3
		step(domain.MigrationBlock, domain.ErrUnavailable)
		w.restart()
		step(domain.MigrationWait, nil)
		vm := w.nexus.one("sp-job")
		w.nexus.end(vm, obj{"exit_reason": "runtime_lost"})
		w.pass()
		w.restart()
		must(t, w.store.RevokeJob(t.Context(), w.id, approval))
		w.clock = 24 * time.Hour
		for range 3 {
			w.pass()
			step(domain.MigrationBlock, domain.ErrOutcomeUnknown)
		}
		if vm.started != 1 {
			t.Fatalf("it was started %d times", vm.started)
		}
		r, err := w.store.Migration(t.Context(), m.Binding)
		must(t, err)
		if r.State != domain.JobUnknown || r.Code != domain.FailureOutcomeUnknown {
			t.Fatalf("%s %s", r.State, r.Code)
		}
		w.nexus.end(vm, obj{"exit_reason": "exited", "last_exit_code": exitCode})
		step(domain.MigrationBlock, domain.ErrOutcomeUnknown) // it wasn't looked up yet
		w.pass()
		step(outcome, why)
		w.pass()
		step(outcome, why)
		if vm.started != 1 {
			t.Error("a completed migration ran again")
		}
	})
}

// TestAJobThatIsGoneIsUnknown has Nexus forget a job. It isn't taken for one that
// never ran.
func TestAJobThatIsGoneIsUnknown(t *testing.T) {
	each(t, func(t *testing.T, path string) {
		w := up(t, path)
		approval := w.approve(domain.JobMigration)
		m := migration(w)
		if action, err := w.worker.StepMigration(t.Context(), m); action != domain.MigrationWait || err != nil {
			t.Fatal(action, err)
		}
		w.nexus.mu.Lock()
		delete(w.nexus.vms, w.nexus.one2("sp-job"))
		w.nexus.mu.Unlock()
		must(t, w.store.RevokeJob(t.Context(), w.id, approval))
		w.clock = time.Hour
		w.pass()
		if action, err := w.worker.StepMigration(t.Context(), m); action != domain.MigrationBlock || !errors.Is(err, domain.ErrOutcomeUnknown) {
			t.Fatal(action, err)
		}
		if w.nexus.one("sp-job") != nil {
			t.Error("it runs again")
		}
	})
}

// TestAReplayIsTheSameTask repeats a request whose answer was lost. Access and
// approval are checked again.
func TestAReplayIsTheSameTask(t *testing.T) {
	each(t, func(t *testing.T, path string) {
		w := up(t, path)
		approval := w.approve(domain.JobBootstrap)
		n := domain.NewTask{InstallationID: w.id, Kind: domain.OperationJob, Expected: w.generation(), IdempotencyKey: "same", Purpose: domain.JobBootstrap, Job: job()}
		ask := func(n domain.NewTask) (domain.Task, error) {
			return w.tasks.Request(t.Context(), "user:runner", "prj_1", n)
		}
		first, err := ask(n)
		must(t, err)
		w.pass()
		w.restart()
		second, err := ask(n)
		if err != nil || second.ID != first.ID || second.JobRunID != first.JobRunID {
			t.Fatalf("%+v, %v; want %s", second, err, first.ID)
		}
		w.pass()
		if vm := w.nexus.one("sp-job"); vm.started != 1 {
			t.Errorf("it was started %d times", vm.started)
		}
		other := n
		other.Purpose, other.Job.MaxDurationSec = domain.JobBootstrap, 5
		_, err = ask(other)
		fails(t, err, domain.ErrIdempotencyMismatch)
		other.IdempotencyKey = "another"
		_, err = ask(other)
		fails(t, err, domain.ErrInProgress)
		must(t, w.store.RevokeJob(t.Context(), w.id, approval))
		_, err = ask(n)
		fails(t, err, domain.ErrPermissionDenied)
	})
}

// TestNothingStartsUnpinned has no registry:pin for the prefix at first.
func TestNothingStartsUnpinned(t *testing.T) {
	each(t, func(t *testing.T, path string) {
		w := up(t, path)
		w.approve(domain.JobMigration)
		m := migration(w)
		w.factory.grants["pin-1-token"] = "read" // there is no other way to pin
		if action, err := w.worker.StepMigration(t.Context(), m); action != domain.MigrationBlock || !errors.Is(err, domain.ErrPermissionDenied) {
			t.Fatal(action, err)
		}
		if w.nexus.one("sp-job") != nil {
			t.Fatal("it was started")
		}
		w.factory.grants["pin-1-token"] = "web1."
		if action, err := w.worker.StepMigration(t.Context(), m); action != domain.MigrationWait || err != nil {
			t.Fatal(action, err)
		}
	})
}

// TestAnApprovalIsCheckedBeforeTheStart revokes it after the request.
func TestAnApprovalIsCheckedBeforeTheStart(t *testing.T) {
	each(t, func(t *testing.T, path string) {
		w := up(t, path)
		approval := w.approve(domain.JobBootstrap)
		task, err := w.request("user:runner", domain.NewTask{Kind: domain.OperationJob, Purpose: domain.JobBootstrap, Job: job()})
		must(t, err)
		must(t, w.store.RevokeJob(t.Context(), w.id, approval))
		if task = w.finish(task.ID); task.State != domain.TaskFailed || task.Code != domain.FailureDenied || w.nexus.one("sp-job") != nil {
			t.Errorf("%+v", task)
		}
	})
}

// TestTenantsAreApart has two installations in different projects.
func TestTenantsAreApart(t *testing.T) {
	each(t, func(t *testing.T, path string) {
		w := up(t, path)
		backup := w.do(domain.NewTask{Kind: domain.OperationBackup})
		mine, first := w.id, w.database()
		w.enroll(2, "prj_2")
		i, err := w.submit("user:other", domain.Change{Kind: domain.OperationDeploy, ProjectID: "prj_2"})
		must(t, err)
		w.id = i.InstallationID
		w.nexus.networks["net_app2"], w.nexus.networks["net_quarantine2"] = networksOf("net_app2", "net_quarantine2", w.id, 2)
		_, err = w.store.EnsureDatabase(t.Context(), domain.NewDatabase{InstallationID: w.id, Network: "net_app2", Quarantine: "net_quarantine2", Spec: spec()})
		must(t, err)
		w.components()
		w.pass()
		second := w.database()
		if second.State != domain.DatabaseRunning || second.Drive == first.Drive || second.ID == first.ID || len(w.nexus.vms) != 2 {
			t.Fatalf("%+v", second)
		}
		ask := func(project string, id domain.InstallationID, want error) {
			t.Helper()
			_, err := w.tasks.Request(t.Context(), "user:other", project, domain.NewTask{InstallationID: id, Kind: domain.OperationRestore, Expected: 1,
				IdempotencyKey: "x", BackupID: backup.BackupID, Target: "stolen"})
			fails(t, err, want)
		}
		ask("prj_1", mine, domain.ErrNotFound)
		ask("prj_2", mine, domain.ErrNotFound)
		ask("prj_2", w.id, domain.ErrNotFound) // the backup of someone else
		w.authority.down = true
		ask("prj_2", w.id, domain.ErrUnavailable)
	})
}

func TestNothingShowsASecret(t *testing.T) {
	each(t, func(t *testing.T, path string) {
		w := up(t, path)
		w.approve(domain.JobBootstrap)
		_, err := w.request("user:runner", domain.NewTask{Kind: domain.OperationJob, Purpose: domain.JobBootstrap, Job: job()})
		must(t, err)
		w.nexus.networks["net_app"] = nil
		w.nexus.vms = map[string]*dbVM{}
		seen := fmt.Sprintf("%v %+v", w.worker.Pass(t.Context()), w.database())
		s := domain.NewSecret([]byte("hunter2"))
		text, err := json.Marshal(obj{"s": s, "m": domain.ResolvedFile{Content: s}})
		must(t, err)
		seen += fmt.Sprintf("%v %+v %#v %s %q %x", s, domain.ResolvedFile{Content: s}, s, s, s, s) + string(text)
		if strings.Contains(seen, "127.0.0.1") {
			t.Error("an address is shown")
		}
		if !sqlstore.IsPostgres(path) {
			must(t, w.store.Close())
			file, err := os.ReadFile(path)
			must(t, err)
			wal, _ := os.ReadFile(path + "-wal") // closing may have removed it
			seen += string(file) + string(wal)
		}
		if strings.Contains(seen, "hunter2") {
			t.Error("a secret is shown")
		}
	})
}

// TestRestoreDrill does it all with a real server: a restored database has the
// data of the backup, and only takes the password that is valid now.
func TestRestoreDrill(t *testing.T) {
	t.Parallel()
	programs := findPostgres(t)
	w := newWorld(t, dbtest.File(t))
	w.nexus.postgres = programs
	w.ensure(spec())
	w.components()
	w.pass()
	query := func(role, password, q string) (string, error) {
		t.Helper()
		db, err := sql.Open("pgx", w.nexus.one("sp-db").server.url(role, password))
		must(t, err)
		defer db.Close() //nolint:errcheck // test cleanup
		var out sql.NullString
		err = db.QueryRowContext(t.Context(), q).Scan(&out)
		if errors.Is(err, sql.ErrNoRows) {
			err = nil
		}
		return out.String, err
	}
	ok := func(password, q, want string) {
		t.Helper()
		if got, err := query("app", password, q); err != nil || got != want {
			t.Fatalf("%s: %q, %v; want %q", q, got, err, want)
		}
	}
	refused := func(role, password string) {
		t.Helper()
		if _, err := query(role, password, "SELECT 1"); err == nil {
			t.Fatalf("%s gets in with %s", role, password)
		}
	}
	ok("hunter2-one", `SELECT rolsuper OR rolcreaterole OR rolcreatedb OR rolreplication FROM pg_roles WHERE rolname = current_user`, "false")
	refused("postgres", "hunter2-one")
	ok("hunter2-one", `CREATE TABLE notes (text TEXT)`, "")
	ok("hunter2-one", `INSERT INTO notes VALUES ('kept') RETURNING text`, "kept")
	backup := w.do(domain.NewTask{Kind: domain.OperationBackup})
	ok("hunter2-one", `INSERT INTO notes VALUES ('later') RETURNING text`, "later")

	w.do(domain.NewTask{Kind: domain.OperationRotate, Version: "ver_2"})
	ok("hunter2-two", `SELECT count(*) FROM notes`, "2")
	refused("app", "hunter2-one")

	live := w.database().Drive
	w.do(domain.NewTask{Kind: domain.OperationRestore, BackupID: backup.BackupID, Target: "drill"})
	ok("hunter2-two", `SELECT string_agg(text, ',') FROM notes`, "kept")
	refused("app", "hunter2-one") // which the backup has
	refused("postgres", "hunter2-one")
	if w.database().Drive == live {
		t.Error("it was restored onto the drive in use")
	}
	for _, d := range w.nexus.drives {
		log, err := os.ReadFile(d.dir + ".log")
		must(t, err)
		if bytes.Contains(log, []byte("hunter2")) {
			t.Error("the log of the server has a password")
		}
	}
}

// TestAnUninstallFreesTheImages but not the one of the database, which is kept.
func TestAnUninstallFreesTheImages(t *testing.T) {
	eachService(t, func(s *service) {
		s.deployed(release(web("a", "v1")))
		installations, err := s.store.SettledInstallations(s.Context(), "", 1)
		must(s.T, err)
		id := installations[0]
		must(s.T, s.store.ApplyOperator(s.Context(), domain.Operator{Grants: []domain.Grant{{Principal: "user:ann", ProjectID: "prj_a", Permission: domain.PermissionAdmin}}}))
		database := domain.Pin{InstallationID: id, Subject: domain.SubjectDatabase, Purpose: domain.PinDeployed, Image: domain.ImageRef{Repository: "cache", Digest: digest("c")}}
		must(s.T, s.store.SavePin(s.Context(), database))
		must(s.T, s.settle())
		c := domain.Change{Kind: domain.OperationUninstall, Caller: "user:ann", ProjectID: "prj_a", Installation: id, Expected: 1, Key: "gone"}
		first, err := app.NewService(s.store, s.store, s.store).Submit(s.Context(), c)
		must(s.T, err)
		s.restart()
		must(s.T, s.settle())
		must(s.T, s.store.FinishUninstall(s.Context(), id))
		must(s.T, s.settle())
		s.expectPins(nil)
		pins, err := s.store.Pins(s.Context(), id)
		if err != nil || len(pins) != 1 || pins[0] != database || len(s.nexus.vms) != 0 {
			s.Errorf("%+v, %v", pins, err)
		}
		path := "prj_a/installations/" + string(id)
		if i := s.api(200, "ann", "GET", path, nil); i["lifecycle_state"] != "INSTALLATION_LIFECYCLE_STATE_UNINSTALLED" || i["slug"] != "wiki" || i["uninstalled_at"] == nil {
			s.Errorf("%v", i)
		}
		if e := s.api(409, "ann", "POST", path+"/start", obj{"idempotency_key": "x", "expected_generation": 7}); e["code"] != "STARPORT_ERROR_CODE_INSTALLATION_UNINSTALLED" {
			s.Errorf("%v", e)
		}
		if again, err := app.NewService(s.store, s.store, s.store).Submit(s.Context(), c); err != nil || again.ID != first.ID {
			s.Errorf("the replay gave %+v, %v", again, err)
		}
	})
}

//go:embed testdata/database_vectors.json
var databaseVectors []byte

type wireImage struct {
	Repository string `json:"factory_repository_id"`
	Digest     string `json:"digest"`
}

type wireSecret struct {
	RefID   string `json:"ref_id"`
	Version string `json:"version"`
}

type wireMigration struct {
	Rollout  domain.OperationID `json:"rollout_operation_id"`
	Revision domain.RevisionID  `json:"target_revision_id"`
	Database domain.DatabaseID  `json:"database_id"`
}

// TestContractVectors runs the vectors of workfort.starport.v1 for jobs,
// migrations and credentials (Work-Fort/Proto, contract-tests/starport_app.json).
func TestContractVectors(t *testing.T) {
	t.Parallel()
	var vectors struct {
		Approved struct {
			Jobs []struct {
				Purpose string       `json:"purpose"`
				Image   wireImage    `json:"image"`
				Network string       `json:"network_ref"`
				Secrets []wireSecret `json:"secrets"`
			} `json:"jobs"`
		} `json:"approved"`
		Sequences []struct {
			Calls []struct {
				Grants  []string     `json:"grants"`
				Route   string       `json:"route"`
				Purpose string       `json:"purpose"`
				Image   wireImage    `json:"image"`
				Secrets []wireSecret `json:"secrets"`
				Status  int          `json:"status"`
				Field   string       `json:"field"`
			} `json:"calls"`
		} `json:"call_sequences"`
		Migrations []struct {
			ID       string        `json:"id"`
			Kind     string        `json:"kind"`
			Rollout  wireMigration `json:"rollout"`
			Approval string        `json:"approval"`
			Recorded *struct {
				Migration wireMigration `json:"migration"`
				State     string        `json:"state"`
			} `json:"recorded"`
			Action domain.MigrationAction `json:"action"`
			Error  string                 `json:"error"`
		} `json:"migrations"`
		Credentials struct {
			Database struct {
				Role    string   `json:"role_name"`
				Ref     string   `json:"credential_ref_id"`
				Version string   `json:"credential_version"`
				Retired []string `json:"retired_versions"`
			} `json:"database"`
			Cases []struct {
				ID      string `json:"id"`
				Base    string `json:"base"`
				Status  int    `json:"status"`
				Changes []struct {
					Value any `json:"value"`
				} `json:"changes"`
				Target *struct {
					Role    string       `json:"role_name"`
					Ref     string       `json:"credential_ref_id"`
					Version string       `json:"credential_version"`
					Files   []wireSecret `json:"secret_files"`
				} `json:"target"`
			} `json:"cases"`
		} `json:"credentials"`
	}
	must(t, json.Unmarshal(databaseVectors, &vectors))
	purposes := map[string]domain.JobPurpose{"ONE_SHOT_JOB_PURPOSE_PRE_SWITCH_MIGRATION": domain.JobMigration,
		"ONE_SHOT_JOB_PURPOSE_AD_HOC_BOOTSTRAP": domain.JobBootstrap, "ONE_SHOT_JOB_PURPOSE_AD_HOC_MAINTENANCE": domain.JobMaintenance}

	w := up(t, dbtest.File(t))
	refs := []string{"sec_db"}
	for _, a := range vectors.Approved.Jobs {
		approval := domain.JobApproval{Purpose: purposes[a.Purpose], Image: domain.ImageRef{Repository: a.Image.Repository, Digest: a.Image.Digest},
			Network: strings.Replace(a.Network, "net_1", "net_app", 1)}
		for _, s := range a.Secrets {
			approval.Secrets = append(approval.Secrets, domain.SecretVersion{Ref: s.RefID, Version: s.Version})
			refs = append(refs, s.RefID)
		}
		must(t, w.store.ApproveJob(t.Context(), w.id, approval))
	}
	i, err := w.store.Installation(t.Context(), w.id)
	must(t, err)
	e, err := w.store.Enrollment(t.Context(), i.EnrollmentID)
	must(t, err)
	slices.Sort(refs)
	e.Secrets = slices.Compact(refs)
	must(t, w.store.ApplyOperator(t.Context(), domain.Operator{Enrollments: []domain.Enrollment{e}}))
	calls := 0
	for _, s := range vectors.Sequences {
		for n, c := range s.Calls {
			if c.Route != "/jobs" {
				continue
			}
			calls++
			grants := []domain.Grant{}
			for _, g := range c.Grants {
				scope, permission, _ := strings.Cut(g, " ")
				grant := domain.Grant{Principal: "user:vector", ProjectID: "prj_1", Permission: domain.Permission(permission)}
				if project, ok := strings.CutPrefix(scope, "project:"); ok {
					grant.ProjectID = project
				} else {
					grant.Installation = w.id
				}
				grants = append(grants, grant)
			}
			must(t, w.store.ApplyOperator(t.Context(), domain.Operator{Grants: grants}))
			spec := job()
			spec.Image, spec.SecretFiles = domain.ImageRef{Repository: c.Image.Repository, Digest: c.Image.Digest}, nil
			for i, s := range c.Secrets {
				spec.SecretFiles = append(spec.SecretFiles, domain.SecretFile{Filename: fmt.Sprint("f", i), Ref: s.RefID, Version: s.Version})
			}
			_, err := w.request("user:vector", domain.NewTask{Kind: domain.OperationJob, Purpose: purposes[c.Purpose], Job: spec})
			var field *domain.FieldError
			switch {
			case c.Status == 202:
				must(t, err)
			case !errors.Is(err, domain.ErrPermissionDenied):
				t.Errorf("call %d: %v", n, err)
			case errors.As(err, &field) != (c.Field != "") || field != nil && field.Field != c.Field:
				t.Errorf("call %d: %v, want field %q", n, err, c.Field)
			}
		}
	}

	kinds := map[string]domain.OperationKind{"DEPLOY": domain.OperationDeploy, "ROLLOUT": domain.OperationRollout, "ROLLBACK": domain.OperationRollback,
		"START": domain.OperationStart, "DB_RESTORE": domain.OperationRestore, "DB_ROTATE_CREDENTIALS": domain.OperationRotate}
	states := map[string]domain.JobState{"PENDING": domain.JobPending, "RUNNING": domain.JobRunning, "SUCCEEDED": domain.JobSucceeded,
		"FAILED": domain.JobFailed, "OUTCOME_UNKNOWN": domain.JobUnknown}
	approvals := map[string]error{"approved": nil, "revoked": domain.ErrPermissionDenied, "unavailable": domain.ErrUnavailable}
	for _, v := range vectors.Migrations {
		var recorded *domain.JobRun
		if v.Recorded != nil && v.Recorded.Migration == v.Rollout {
			recorded = &domain.JobRun{State: states[strings.TrimPrefix(v.Recorded.State, "ONE_SHOT_JOB_STATE_")]}
		}
		action, err := domain.DecideMigration(kinds[strings.TrimPrefix(v.Kind, "OPERATION_KIND_")], recorded, approvals[v.Approval])
		code := ""
		if err != nil {
			code = "STARPORT_ERROR_CODE_" + strings.ToUpper(string(domain.FailureOf(err)))
		}
		if action != v.Action || code != v.Error {
			t.Errorf("%s: %s %s, want %s %s", v.ID, action, code, v.Action, v.Error)
		}
	}

	c := vectors.Credentials
	d := domain.Database{Spec: spec(), Retired: c.Database.Retired}
	d.Spec.Role, d.Spec.Credential = c.Database.Role, domain.SecretVersion{Ref: c.Database.Ref, Version: c.Database.Version}
	checked := 0
	for _, v := range c.Cases {
		var err error
		switch v.Base {
		case "rollback":
			var target *domain.DatabaseSpec
			var files []domain.SecretFile
			if v.Target.Role != "" {
				target = &domain.DatabaseSpec{Role: v.Target.Role, Credential: domain.SecretVersion{Ref: v.Target.Ref, Version: v.Target.Version}}
			}
			for _, f := range v.Target.Files {
				files = append(files, domain.SecretFile{Ref: f.RefID, Version: f.Version})
			}
			if err = d.CheckRollback(target, files); err != nil && !errors.Is(err, domain.ErrRollbackBlocked) {
				t.Errorf("%s: %v", v.ID, err)
			}
		case "rotate":
			version := "ver_2"
			if len(v.Changes) > 0 {
				version = v.Changes[0].Value.(string)
			}
			err = d.CheckRotation(version)
		default:
			continue
		}
		checked++
		if (err == nil) != (v.Status == 202) {
			t.Errorf("%s: %v, want %d", v.ID, err, v.Status)
		}
	}
	if calls < 7 || len(vectors.Migrations) < 16 || checked < 8 {
		t.Errorf("ran %d calls, %d migrations and %d credential cases", calls, len(vectors.Migrations), checked)
	}
}

// TestNoExecCalled goes through all that a database can live through. Starport never
// runs a command in a VM, so it needs no permission to.
func TestNoExecCalled(t *testing.T) {
	each(t, func(t *testing.T, path string) {
		w := up(t, path)
		backup := w.do(domain.NewTask{Kind: domain.OperationBackup})
		w.do(domain.NewTask{Kind: domain.OperationRotate, Version: "ver_2"})
		w.do(domain.NewTask{Kind: domain.OperationRestore, BackupID: backup.BackupID, Target: "drill"})
		for _, kind := range []domain.OperationKind{domain.OperationStop, domain.OperationStart, domain.OperationUninstall} {
			_, err := w.submit("user:admin", domain.Change{Kind: kind})
			must(t, err)
			w.components()
			w.pass()
			if running := w.nexus.one("sp-db") != nil; running != (kind == domain.OperationStart) {
				t.Fatalf("%s: the database runs: %v", kind, running)
			}
		}
		starts := 0
		for _, r := range w.nexus.requests {
			if strings.HasSuffix(r, "/exec") {
				t.Error(r)
			}
			if strings.HasSuffix(r, "/start") {
				starts++
			}
		}
		if starts != 5 { // deploy, rotation, check, restored, start
			t.Errorf("%d starts in %q", starts, w.nexus.requests)
		}
	})
}

// TestADatabaseIsOnlyObserved: a Nexus that may restart the VM by itself gets no
// password and starts nothing.
func TestADatabaseIsOnlyObserved(t *testing.T) {
	t.Parallel()
	for name, keeps := range map[string]func(vm obj){
		"observe_only is unknown": func(vm obj) {
			check := maps.Clone(vm["health_check"].(obj))
			delete(check, "observe_only")
			vm["health_check"] = check
		},
		"observe_only is false": func(vm obj) {
			check := maps.Clone(vm["health_check"].(obj))
			check["observe_only"] = false
			vm["health_check"] = check
		},
		"no health check":      func(vm obj) { delete(vm, "health_check") },
		"always restarted":     func(vm obj) { vm["restart_policy"] = "always" },
		"an unknown restarter": func(vm obj) { delete(vm, "restart_policy") },
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, path string) {
				w := newWorld(t, path)
				w.ensure(spec())
				w.components()
				w.nexus.keeps = keeps
				fails(t, w.worker.Pass(t.Context()), domain.ErrInvalid)
				w.pass()
				w.pass()
				for _, r := range w.nexus.requests {
					if strings.HasSuffix(r, "/start") {
						t.Fatal("it was started")
					}
				}
				if d := w.database(); d.State == domain.DatabaseRunning || len(w.nexus.drives) != 1 {
					t.Errorf("%+v", d)
				}
				w.nexus.keeps = nil // Nexus was upgraded
				w.pass()
				w.pass()
				vm := w.nexus.one("sp-db")
				if d := w.database(); d.State != domain.DatabaseRunning || vm == nil || vm.started != 1 {
					t.Fatalf("%+v", d)
				}
				check := vm.body["health_check"].(obj)
				if check["observe_only"] != true || check["max_restarts"] != nil || vm.body["restart_policy"] != "none" || vm.body["secret_files_on_restart"] != "drop" {
					t.Errorf("%v", vm.body)
				}
			})
		})
	}
}

// TestReadinessNamesTheInstance: the path changes with the epoch and the password,
// and the port is never that of PostgreSQL.
func TestReadinessNamesTheInstance(t *testing.T) {
	t.Parallel()
	w := newWorld(t, dbtest.File(t))
	taken := spec()
	taken.Port = 15432
	w.ensure(taken)
	w.components()
	w.pass()
	seen := func(version string) string {
		t.Helper()
		env := w.nexus.one("sp-db").body["env"].(obj)
		http := w.nexus.one("sp-db").body["health_check"].(obj)["http"].(obj)
		if env["PGPORT"] != "15432" || env["STARPORT_DB_READY_PORT"] != "15433" || http["port"] != 15433.0 {
			t.Errorf("%v, %v", env, http)
		}
		if env["STARPORT_DB_CREDENTIAL_VERSION"] != version || env["STARPORT_DB_EPOCH"] != fmt.Sprint(w.database().Epoch) || env["STARPORT_DB_READY_PATH"] != http["path"] {
			t.Errorf("%v, %v", env, http)
		}
		return http["path"].(string)
	}
	first := seen("ver_1")
	w.do(domain.NewTask{Kind: domain.OperationRotate, Version: "ver_2"})
	if second := seen("ver_2"); second == first || !strings.HasPrefix(second, "/readyz/") {
		t.Errorf("%s after %s", second, first)
	}
	if port := spec().ReadyPort(); port != 15432 {
		t.Errorf("port %d", port)
	}
}

// TestACrashedDatabaseIsReplaced at once, by an instance that gets the password again.
func TestACrashedDatabaseIsReplaced(t *testing.T) {
	each(t, func(t *testing.T, path string) {
		w := up(t, path)
		first, epoch := w.nexus.one("sp-db"), w.database().Epoch
		w.nexus.end(first, ending(1))
		began := time.Now()
		w.pass()
		w.pass()
		vm := w.nexus.one("sp-db")
		if d := w.database(); d.Ready != epoch+1 || vm.id == first.id || len(vm.secrets) != 1 || first.started != 1 || w.nexus.conflicts != 0 {
			t.Errorf("%+v", d)
		}

		// One that ends as soon as it starts isn't waited for either.
		w.nexus.end(vm, ending(1))
		w.nexus.fail = func(string) bool { return true }
		for range 4 {
			w.pass()
		}
		if took := time.Since(began); took > time.Minute {
			t.Errorf("it took %s", took)
		}
	})
}

// TestARefusalIsNotWaitedFor has Nexus refuse to show a VM that was started.
func TestARefusalIsNotWaitedFor(t *testing.T) {
	each(t, func(t *testing.T, path string) {
		w := newWorld(t, path)
		w.ensure(spec())
		w.components()
		started := false
		w.nexus.denies = func(r *http.Request) bool {
			refused := started && r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/vms/")
			started = started || strings.HasSuffix(r.URL.Path, "/start")
			return refused
		}
		began := time.Now()
		fails(t, w.worker.Pass(t.Context()), domain.ErrPermissionDenied)
		if took := time.Since(began); !started || took > time.Minute {
			t.Errorf("started %v, took %s", started, took)
		}
	})
}

// TestOnlyANormalEndVerifies a restored drive.
func TestOnlyANormalEndVerifies(t *testing.T) {
	t.Parallel()
	for name, verified := range map[string]obj{
		"no exit code":    {"exit_reason": "exited"},
		"no reason":       {"last_exit_code": 0},
		"another code":    {"exit_reason": "exited", "last_exit_code": 3},
		"crashed":         {"exit_reason": "crashed", "last_exit_code": 0},
		"stopped":         {"exit_reason": "stopped", "last_exit_code": 0},
		"out of memory":   {"exit_reason": "oom_killed", "last_exit_code": 0},
		"lost":            {"exit_reason": "runtime_lost", "last_exit_code": 0},
		"nothing is said": {},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, path string) {
				w := up(t, path)
				backup := w.do(domain.NewTask{Kind: domain.OperationBackup})
				live := w.database().Drive
				w.nexus.verified = verified
				task, err := w.request("user:admin", domain.NewTask{Kind: domain.OperationRestore, BackupID: backup.BackupID, Target: "drill"})
				must(t, err)
				if task = w.finish(task.ID); task.State != domain.TaskFailed || task.Prepared || w.database().Drive != live {
					t.Fatalf("%+v", task)
				}
				if d := w.nexus.drive(task.Drive); d == nil || d.vm != "" || len(w.nexus.vms) != 1 {
					t.Error("the check isn't fenced")
				}
			})
		})
	}
}
