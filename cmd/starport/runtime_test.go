// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Starport/internal/config"
	"github.com/Work-Fort/Starport/internal/domain"
	"github.com/Work-Fort/Starport/internal/infra/sqlstore"
)

func errorCode(o obj) string {
	e, _ := o["error"].(obj)
	code, _ := e["code"].(string)
	return strings.TrimPrefix(code, "STARPORT_ERROR_CODE_")
}

func (s *service) state(op obj, state, code string) {
	s.Helper()
	if o := s.operation(op); o["state"] != "OPERATION_STATE_"+state || errorCode(o) != code {
		s.Errorf("the operation is %v %v, want %s %s", o["state"], o["error"], state, code)
	}
}

func TestDeploy(t *testing.T) {
	eachService(t, func(s *service) {
		path := s.deployed(release(web("a", "v1"), backend("api", "a")))
		s.expectPins(map[string]string{"web/wiki.component.web.deployed": "a", "api/wiki.component.api.deployed": "a"})
		id := strings.TrimPrefix(path, "prj_a/installations/")
		vms := s.nexus.running(s.T)
		front, back := vms[id+"/web"], vms[id+"/api"]
		if front == nil || back == nil || len(vms) != 2 {
			s.Fatalf("got %v", vms)
		}
		if front.request["image"] != "registry.example/apps/web@"+digest("a") {
			s.Errorf("it runs %v", front.request["image"])
		}
		// Only what the front component publishes gets a port on the host.
		if e := front.request["endpoints"].([]any); len(e) != 1 || e[0].(obj)["name"] != "http" {
			s.Errorf("the front component publishes %v", e)
		}
		if back.request["endpoints"] != nil {
			s.Errorf("the backend publishes %v", back.request["endpoints"])
		}
		for _, vm := range vms {
			if !slices.Equal(vm.request["tags"].([]any), []any{"do-not-reap"}) {
				s.Errorf("the tags are %v", vm.request["tags"])
			}
			network := s.nexus.networks[strings.TrimPrefix(vm.request["network_id"].(string), "net_")]
			if network["isolation"] != "strict" || network["cidr"] != "10.90.1.0/24" || network["vpn_expose"] != nil || network["firewall_rules"] != nil {
				s.Errorf("the network is %v", network)
			}
			for _, field := range []string{"command", "args", "shares", "remote_devices", "runtime", "allow_root", "secret_files"} {
				if vm.request[field] != nil {
					s.Errorf("the VM was made with %s", field)
				}
			}
		}
		// 256 is 0400. The backend gets nothing.
		if front.files["tls.key"] != "256:"+secretValue || len(back.files) != 0 {
			s.Errorf("the secret files are %v and %v", front.files, back.files)
		}
		calls := len(s.nexus.calls) + len(s.factory.calls)
		must(s.T, s.settle())
		if n := len(s.nexus.calls) + len(s.factory.calls); n != calls {
			s.Errorf("%d changes were made without a reason", n-calls)
		}
	})
}

// TestRollout also checks the order of the pins, as the contract has it.
func TestRollout(t *testing.T) {
	eachService(t, func(s *service) {
		path := s.deployed(release(web("a", "v1"), backend("api", "a"), backend("cache", "c")))
		s.factory.history = nil
		op := s.rollout(path, "r", 1, release(web("b", "v2"), backend("api", "a")))
		must(s.T, s.settle())
		s.state(op, "SUCCEEDED", "")
		last := func(want string) int { return slices.Index(s.factory.history, want) }
		rollbacks := []int{last("wiki.component.web.rollback=" + digest("a")), last("wiki.component.cache.rollback=" + digest("c"))}
		moves := []int{last("wiki.component.web.deployed=" + digest("b")), last("wiki.component.cache.deployed=")}
		if slices.Min(rollbacks) < 0 || slices.Min(moves) < 0 || slices.Max(rollbacks) > slices.Min(moves) {
			s.Errorf("the pins changed in the order %v", s.factory.history)
		}
		pins := map[string]string{"web/wiki.component.web.rollback": "a", "web/wiki.component.web.deployed": "b",
			"api/wiki.component.api.deployed": "a", "cache/wiki.component.cache.rollback": "c"}
		s.expectPins(pins)
		if vms := s.nexus.running(s.T); len(vms) != 2 || len(s.nexus.vms) != 2 {
			s.Errorf("%d VMs run and %d are left, want 2", len(vms), len(s.nexus.vms))
		}
		// The image of the removed component stays until its window has ended.
		s.clock = s.clock.Add(6 * 24 * time.Hour)
		must(s.T, s.settle())
		s.expectPins(pins)
		s.clock = s.clock.Add(2 * 24 * time.Hour)
		must(s.T, s.settle())
		delete(pins, "cache/wiki.component.cache.rollback")
		s.expectPins(pins)
	})
}

func TestStopAndStart(t *testing.T) {
	eachService(t, func(s *service) {
		path := s.deployed(release(web("a", "v1")))
		s.api(202, "ann", "POST", path+"/stop", obj{"idempotency_key": "s", "expected_generation": 1})
		must(s.T, s.settle())
		if i := s.api(200, "ann", "GET", path, nil); i["lifecycle_state"] != "INSTALLATION_LIFECYCLE_STATE_STOPPED" || len(s.nexus.vms) != 0 {
			s.Errorf("%v, %d VMs are left", i["lifecycle_state"], len(s.nexus.vms))
		}
		s.expectPins(map[string]string{"web/wiki.component.web.deployed": "a"})
		s.api(202, "ann", "POST", path+"/start", obj{"idempotency_key": "t", "expected_generation": 2})
		must(s.T, s.settle())
		if len(s.nexus.running(s.T)) != 1 {
			s.Error("it wasn't started")
		}
	})
}

// TestNoPinNoRollout: without registry:pin nothing starts, and nothing is tried
// with another credential.
func TestNoPinNoRollout(t *testing.T) {
	for name, c := range map[string]struct {
		spoil       func(s *service)
		state, code string
	}{
		"only registry:read":     {func(s *service) { s.factory.grants["pin-a-token"] = "read" }, "FAILED", "PERMISSION_DENIED"},
		"another prefix":         {func(s *service) { s.factory.grants["pin-a-token"] = "blog." }, "FAILED", "PERMISSION_DENIED"},
		"no grant":               {func(s *service) { delete(s.factory.grants, "pin-a-token") }, "FAILED", "INVALID_ARGUMENT"},
		"Factory is down":        {func(s *service) { s.factory.set(true) }, "BLOCKED", "UNAVAILABLE"},
		"the credential is lost": {func(s *service) { must(s.T, os.Remove(filepath.Join(s.dir, "credentials/pin-a"))) }, "BLOCKED", "UNAVAILABLE"},
	} {
		t.Run(name, func(t *testing.T) {
			eachService(t, func(s *service) {
				path := s.deployed(release(web("a", "v1")))
				made := s.nexus.made
				c.spoil(s)
				op := s.rollout(path, "r", 1, release(web("b", "v1")))
				if s.Pass(s.Context()) == nil {
					s.Error("no error")
				}
				s.state(op, c.state, c.code)
				if s.nexus.made != made {
					s.Error("a VM was made")
				}
				// What ran goes on.
				if len(s.nexus.running(s.T)) != 1 {
					s.Error("the old revision doesn't run")
				}
				for call := range slices.Values(s.factory.calls) {
					if strings.Contains(call, "grants") {
						s.Errorf("it asked for more access: %s", call)
					}
				}
			})
		})
	}
}

// TestStarportRestarts cuts Starport off after each change it asks for, and loses
// the answer. Nothing may be made twice or left over.
func TestStarportRestarts(t *testing.T) {
	eachService(t, func(s *service) {
		path := s.deployed(release(web("a", "v1"), backend("cache", "c")))
		op := s.rollout(path, "r", 1, release(web("b", "v2"), backend("api", "a")))
		cuts := 0
		seen := map[string]bool{}
		lose := func(call string) bool {
			if seen[call] || strings.HasPrefix(call, "GET") {
				return false
			}
			seen[call] = true
			cuts++
			return true
		}
		s.nexus.lose, s.factory.lose = lose, lose
		for range 40 {
			_ = s.Pass(s.Context())
			_ = s.Maintain(s.Context())
			s.nexus.tick()
			s.restart()
		}
		if cuts < 8 {
			s.Errorf("it was only cut off %d times", cuts)
		}
		s.state(op, "SUCCEEDED", "")
		vms := s.nexus.running(s.T)
		if len(vms) != 2 || len(s.nexus.vms) != 2 || s.nexus.made != 4 {
			s.Errorf("%d VMs run, %d are left, %d were made", len(vms), len(s.nexus.vms), s.nexus.made)
		}
		s.expectPins(map[string]string{"web/wiki.component.web.rollback": "a", "web/wiki.component.web.deployed": "b",
			"api/wiki.component.api.deployed": "a", "cache/wiki.component.cache.rollback": "c"})
	})
}

func TestFailedRolloutLeavesTheOldRevision(t *testing.T) {
	eachService(t, func(s *service) {
		path := s.deployed(release(web("a", "v1")))
		s.nexus.sick = true
		op := s.rollout(path, "r", 1, release(web("b", "v1"), component("cache", "WORKER", "c", nil)))
		for range 3 {
			must(s.T, s.Pass(s.Context()))
		}
		s.state(op, "RUNNING", "")
		s.clock = s.clock.Add(3 * time.Minute)
		_ = s.Pass(s.Context())
		s.state(op, "FAILED", "COMPONENT_NOT_READY")
		must(s.T, s.settle())
		vms := s.nexus.running(s.T)
		if len(vms) != 1 || len(s.nexus.vms) != 1 {
			s.Fatalf("%d VMs run, %d are left, want the old one", len(vms), len(s.nexus.vms))
		}
		for _, vm := range vms {
			if !strings.HasSuffix(vm.request["image"].(string), digest("a")) {
				s.Errorf("it runs %v", vm.request["image"])
			}
		}
		s.expectPins(map[string]string{"web/wiki.component.web.rollback": "a", "web/wiki.component.web.deployed": "a"})
		s.nexus.sick = false
		s.rollout(path, "again", 2, release(web("b", "v1")))
		must(s.T, s.settle())
		s.expectPins(map[string]string{"web/wiki.component.web.rollback": "a", "web/wiki.component.web.deployed": "b"})
	})
}

func TestStopEndsABlockedRollout(t *testing.T) {
	eachService(t, func(s *service) {
		path := s.deployed(release(web("a", "v1")))
		op := s.rollout(path, "r", 1, release(web("b", "v9"))) // there is no v9
		if err := s.Pass(s.Context()); !errors.Is(err, domain.ErrSecretsMissing) {
			s.Fatalf("got %v", err)
		}
		s.state(op, "BLOCKED", "SECRETS_MISSING")
		if e := s.api(409, "ann", "POST", path+"/start", obj{"idempotency_key": "t", "expected_generation": 2}); e["operation_id"] != op["operation_id"] {
			s.Errorf("got %v", e)
		}
		s.api(202, "ann", "POST", path+"/stop", obj{"idempotency_key": "s", "expected_generation": 2})
		s.state(op, "FAILED", "STALE_GENERATION")
		must(s.T, s.settle())
		if len(s.nexus.vms) != 0 {
			s.Errorf("%d VMs are left", len(s.nexus.vms))
		}
	})
}

// TestStopDuringAChange has the installation stopped right before Nexus gets a
// call of a rollout. The rollout must not start anything after that.
func TestStopDuringAChange(t *testing.T) {
	eachService(t, func(s *service) {
		path := s.deployed(release(web("a", "v1")))
		s.rollout(path, "r", 1, release(web("b", "v1")))
		s.nexus.received = func(call string) {
			if call == "POST /v1/keyed/vms" {
				s.nexus.received = nil
				_, err := s.store.Submit(context.Background(), domain.Change{Kind: domain.OperationStop, Caller: "user:ann", ProjectID: "prj_a",
					Installation: domain.InstallationID(strings.TrimPrefix(path, "prj_a/installations/")), Expected: 2, Key: "s"})
				must(s.T, err)
			}
		}
		starts := s.nexus.count("/start")
		must(s.T, s.settle())
		if n := s.nexus.count("/start"); n != starts || len(s.nexus.vms) != 0 {
			s.Errorf("%d starts after the stop, %d VMs are left", n-starts, len(s.nexus.vms))
		}
	})
}

func TestSecretsMissing(t *testing.T) {
	eachService(t, func(s *service) {
		path := s.deployed(release(web("a", "v1"), backend("api", "a")))
		front := s.nexus.running(s.T)[strings.TrimPrefix(path, "prj_a/installations/")+"/web"]
		allow := func(refs ...string) {
			o := operator(s.factory, s.nexus)
			o.Enrollments[0].Secrets = refs
			must(s.T, s.store.ApplyOperator(s.Context(), domain.Operator{Enrollments: o.Enrollments[:1]}))
		}
		s.nexus.restart()

		allow()
		if err := s.settle(); !errors.Is(err, domain.ErrPermissionDenied) {
			s.Errorf("without access: got %v", err)
		}
		allow("sec_tls")
		file := filepath.Join(s.dir, "secrets/sec_tls/v1")
		must(s.T, os.Rename(file, file+".away"))
		if err := s.settle(); !errors.Is(err, domain.ErrSecretsMissing) {
			s.Errorf("without the version: got %v", err)
		}
		// Another version doesn't take its place, and nothing was touched so far.
		if front.starts != 1 || s.nexus.count("/stop") != 0 {
			s.Errorf("%d starts, %d stops", front.starts, s.nexus.count("/stop"))
		}
		c := s.api(200, "ann", "GET", path+"/status", nil)["components"].([]any)
		if !slices.ContainsFunc(c, func(c any) bool { return c.(obj)["secrets_missing"] == true }) {
			s.Errorf("the status is %v", c)
		}

		must(s.T, os.Rename(file+".away", file))
		s.restart()
		must(s.T, s.settle())
		if front.files["tls.key"] != "256:"+secretValue || front.starts != 2 || s.nexus.made != 2 {
			s.Errorf("the files are %v after %d starts", front.files, front.starts)
		}
	})
}

// TestSecretsMissingButNotWanted: what is stopped or replaced gets no secrets.
func TestSecretsMissingButNotWanted(t *testing.T) {
	eachService(t, func(s *service) {
		path := s.deployed(release(web("a", "v1")))
		s.nexus.restart()
		starts := s.nexus.count("/start")
		// The stop is accepted right before the lost secrets would be given back.
		s.nexus.received = func(call string) {
			if strings.HasSuffix(call, "/stop") {
				s.nexus.received = nil
				s.api(202, "ann", "POST", path+"/stop", obj{"idempotency_key": "s", "expected_generation": 1})
			}
		}
		must(s.T, s.settle())
		if n := s.nexus.count("/start"); n != starts || len(s.nexus.vms) != 0 {
			s.Errorf("%d starts of a stopped installation, %d VMs", n-starts, len(s.nexus.vms))
		}
		s.nexus.restart()
		must(s.T, s.settle())
		if s.nexus.count("/start") != starts {
			s.Error("a stopped installation was started")
		}
	})
}

// TestTenants: what one project may do gives nothing in another one.
func TestTenants(t *testing.T) {
	eachService(t, func(s *service) {
		path := s.deployed(release(web("a", "v1")))
		body := obj{"idempotency_key": "b", "slug": "blog", "display_name": "Blog", "release": release(web("a", "v1"))}
		// Bob may use the secret, but his installation may not.
		if e := s.api(403, "bob", "POST", "prj_b/installations", body); e["field"] != "release.components[0].secret_files[0].ref_id" {
			s.Errorf("got %v", e)
		}
		body["release"] = release(backend("web", "b"))
		s.api(202, "bob", "POST", "prj_b/installations", body)
		must(s.T, s.settle())
		s.expectPins(map[string]string{"web/wiki.component.web.deployed": "a", "web/blog.component.web.deployed": "b"})
		if len(s.nexus.networks) != 2 {
			s.Errorf("there are %d networks", len(s.nexus.networks))
		}
		// Taking the other's prefix is refused by Starport, and by Factory.
		o := operator(s.factory, s.nexus)
		for _, spoil := range []func(e *domain.Enrollment){
			func(e *domain.Enrollment) { e.PinPrefix = "wiki.x." },
			func(e *domain.Enrollment) { e.PinCredential = "pin-a" },
			func(e *domain.Enrollment) { e.PinCredential = "pull" },
			func(e *domain.Enrollment) { e.NetworkCIDR = "10.90.0.0/16" },
		} {
			e := o.Enrollments[1]
			e.ID, e.Slug, e.PinPrefix, e.PinCredential, e.NetworkCIDR = "enr_c", "new", "new.", "pin-c", "10.90.3.0/24"
			spoil(&e)
			if err := s.store.ApplyOperator(s.Context(), domain.Operator{Enrollments: []domain.Enrollment{e}}); !errors.Is(err, domain.ErrInvalid) {
				s.Errorf("%+v: got %v", e, err)
			}
		}
		other := strings.Replace(path, "prj_a", "prj_b", 1)
		for _, p := range []string{path, other, "prj_b/installations/spi_none"} {
			for _, action := range []string{"", "/status"} {
				if e := s.api(404, "bob", "GET", p+action, nil); errorCode(obj{"error": e}) != "NOT_FOUND" {
					s.Errorf("got %v", e)
				}
			}
			s.api(404, "bob", "POST", p+"/stop", obj{"idempotency_key": "x", "expected_generation": 1})
		}
	})
}

// TestSecretsStayOut looks for the content of the secret everywhere.
func TestSecretsStayOut(t *testing.T) {
	out := logs(t) // not parallel: the logger is everyone's
	dir := t.TempDir()
	db := filepath.Join(dir, "starport.db")
	s := &service{T: t, db: db, dir: filepath.Join(dir, "secrets"), factory: newFactory(t), nexus: newNexus(t), clock: time.Now()}
	for name, content := range map[string]string{"credentials/nexus": "nexus-token", "credentials/pull": "pull-token", "credentials/pin-a": "pin-a-token",
		"secrets/sec_tls/v1": secretValue} {
		must(t, os.MkdirAll(filepath.Dir(filepath.Join(s.dir, name)), 0o700))
		must(t, os.WriteFile(filepath.Join(s.dir, name), []byte(content), 0o600))
	}
	s.factory.grants = map[string]string{"pull-token": "read", "pin-a-token": "wiki."}
	s.factory.images["web@"+digest("a")] = true
	s.open()
	must(t, s.store.ApplyOperator(t.Context(), operator(s.factory, s.nexus)))
	path := s.create(release(web("a", "v1")))
	// Nexus refuses the start, and repeats what it was sent.
	var errs []string
	s.nexus.received = func(call string) {
		if strings.HasSuffix(call, "/start") {
			s.nexus.received = nil
			s.nexus.mu.Lock()
			for _, v := range s.nexus.vms {
				v.state = "running"
			}
			s.nexus.mu.Unlock()
		}
	}
	for range 3 {
		if err := errors.Join(s.Pass(t.Context()), s.Maintain(t.Context())); err != nil {
			errs = append(errs, err.Error())
		}
	}
	s.nexus.restart()
	must(t, s.settle())
	s.api(200, "ann", "GET", path+"/status", nil)
	s.api(400, "ann", "POST", path+"/rollouts", obj{"idempotency_key": "x", "content_b64": secretValue})
	if len(errs) == 0 || !strings.Contains(strings.Join(errs, " "), "409") {
		t.Errorf("Nexus didn't refuse: %v", errs)
	}
	raw, err := sql.Open("sqlite", db)
	must(t, err)
	_, err = raw.ExecContext(t.Context(), `PRAGMA wal_checkpoint(TRUNCATE)`)
	must(t, errors.Join(err, raw.Close()))
	stored, err := os.ReadFile(db)
	must(t, err)
	must(t, s.store.Close())
	for _, secret := range []string{"hunter2", "nexus-token", "pin-a-token", "pull-token", "aHVudGVyMi"} {
		for where, text := range map[string][]byte{"the database": stored, "the log": out.Bytes(), "an error": []byte(strings.Join(errs, " "))} {
			if bytes.Contains(text, []byte(secret)) {
				t.Errorf("%s has %q", where, secret)
			}
		}
	}
	if !bytes.Contains(stored, []byte("sec_tls")) {
		t.Error("the search doesn't find what is there")
	}
}

func TestOperatorDocument(t *testing.T) {
	t.Parallel()
	db := filepath.Join(t.TempDir(), "s.db")
	apply := func(document string) error {
		return applyOperator(t.Context(), &config.Config{DB: db}, strings.NewReader(document))
	}
	must(t, apply(`{"settings": {"factory_url": "https://factory.example", "registry_host": "factory.example", "nexus_url": "https://nexus.example", "nexus_credential": "nexus"}}`))
	for _, bad := range []string{
		`{"setings": {}}`, `{} {}`, `{"grants": [{"principal": "user:x", "project_id": "p", "permission": "starport:root"}]}`,
		`{"settings": {"factory_url": "http://factory.example", "registry_host": "f", "nexus_url": "https://nexus.example", "nexus_credential": "n"}}`,
	} {
		if apply(bad) == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	readme, err := os.ReadFile("../../README.md")
	must(t, err)
	_, example, _ := strings.Cut(string(readme), "```json\n")
	example, _, _ = strings.Cut(example, "```")
	must(t, apply(strings.ReplaceAll(example, "<digest>", strings.Repeat("a", 64))))
	s, err := sqlstore.Open(t.Context(), db)
	must(t, err)
	defer func() { must(t, s.Close()) }()
	if got, err := s.Settings(t.Context()); err != nil || got.PylonURL != "https://pylon.example" || got.FactoryURL != "https://factory.example" {
		t.Errorf("got %+v, %v", got, err)
	}
}
