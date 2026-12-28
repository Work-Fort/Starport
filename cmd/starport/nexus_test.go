// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/Work-Fort/Starport/internal/infra/pgentry"
)

type dbVM struct {
	id, ip    string
	body      obj // as it was asked for
	env       obj // for the next start
	told      obj // what the run got
	labels    map[string]any
	endpoints []obj // that nobody asked for
	state     string
	started   int
	exit      obj // what is said of its end
	secrets   []any
	server    *server // with real PostgreSQL
}

type fakeDrive struct {
	id, name string
	vm       string // that may write to it
	dir      string // with real PostgreSQL
}

type fakeSnapshot struct{ id, name, drive, dir string }

// dbNexus also has drives and snapshots, and runs no commands in a VM. It answers like Nexus and outlives the service. It never lets two VMs
// write to a drive, and reports whoever tries.
type dbNexus struct {
	t         *testing.T
	mu        sync.Mutex
	n         int
	vms       map[string]*dbVM // by name
	drives    map[string]*fakeDrive
	snapshots map[string]*fakeSnapshot
	keys      map[string]string // idempotency key to the name of a VM or drive
	networks  map[string]obj
	foreign   []obj               // VMs that others made
	network   func(id string) obj // finds those that aren't in networks
	publishes bool                // gives each VM a port on the host
	changes   int
	loseAt    int // the answer to this change is lost
	down      bool
	conflicts int      // how often a second writer was refused
	requests  []string // what was asked for, without bodies
	// fail has the entrypoint of a database fail in this mode, serve or verify.
	fail func(mode string) bool
	// verified is what is said of the end of a verify that succeeded; nil: the truth.
	verified obj
	// keeps changes what this Nexus says of a VM, as another version of it may.
	keeps func(vm obj)
	// denies refuses a request.
	denies   func(r *http.Request) bool
	postgres *binaries // nil: databases only pretend
}

func startNexus(t *testing.T) (*dbNexus, string) {
	n := &dbNexus{t: t, vms: map[string]*dbVM{}, drives: map[string]*fakeDrive{}, snapshots: map[string]*fakeSnapshot{},
		keys: map[string]string{}, networks: map[string]obj{}, network: func(string) obj { return nil }}
	s := httptest.NewServer(n)
	t.Cleanup(func() {
		s.Close()
		for _, vm := range n.vms {
			vm.server.stop()
		}
	})
	return n, s.URL
}

func (n *dbNexus) id(prefix string) string { n.n++; return prefix + strconv.Itoa(n.n) }

func (n *dbNexus) vm(ref string) *dbVM {
	for name, vm := range n.vms {
		if name == ref || vm.id == ref {
			return vm
		}
	}
	return nil
}

func (n *dbNexus) drive(ref string) *fakeDrive {
	for name, d := range n.drives {
		if name == ref || d.id == ref {
			return d
		}
	}
	return nil
}

func (n *dbNexus) json(v *dbVM) obj {
	if code, ended := v.server.ended(); ended && v.state == "running" {
		v.state, v.exit = "stopped", ending(code)
	}
	out := obj{"restart_policy": v.body["restart_policy"], "id": v.id, "name": v.body["name"], "state": v.state, "labels": v.labels, "ip": v.ip, "env": v.env, "network_id": v.body["network_id"], "endpoints": v.endpoints, "project_id": v.body["project_id"]}
	if v.started > 0 {
		out["started_at"] = "2026-01-01T00:00:00Z"
	}
	if check, ok := v.body["health_check"].(obj); ok {
		out["health_check"] = check
		if v.state == "running" {
			health := "healthy"
			if v.server != nil && !v.server.ready(check) {
				health = "starting"
			}
			out["health"] = obj{"state": health}
		}
	}
	maps.Copy(out, v.exit)
	if n.keeps != nil {
		n.keeps(out)
	}
	return out
}

// ending is what Nexus says of a VM that ended by itself.
func ending(code int) obj {
	if code == 0 {
		return obj{"exit_reason": "exited", "last_exit_code": 0}
	}
	return obj{"exit_reason": "crashed", "last_exit_code": code}
}

func (d *fakeDrive) json() obj {
	out := obj{"id": d.id, "name": d.name, "size_bytes": 20 << 30, "attachments": []any{}}
	if d.vm != "" {
		out["attachments"] = []any{obj{"vm_id": d.vm, "read_only": false}}
	}
	return out
}

func (n *dbNexus) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.down {
		http.Error(w, "down", http.StatusBadGateway)
		return
	}
	var in obj
	_ = json.NewDecoder(r.Body).Decode(&in) // not every request has a body
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/"), "/")
	n.requests = append(n.requests, r.Method+" "+r.URL.Path)
	if parts[len(parts)-1] == "exec" {
		n.t.Errorf("a command is run in a VM: %s", r.URL.Path)
	}
	status, out := refuse(403, "")
	if n.denies == nil || !n.denies(r) {
		status, out = n.answer(r, parts, in)
	}
	if r.Method != http.MethodGet && status < 300 {
		if n.changes++; n.changes == n.loseAt {
			panic(http.ErrAbortHandler) // it was done, and nobody hears of it
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if out != nil {
		_ = json.NewEncoder(w).Encode(out)
	}
}

func refuse(status int, code string) (int, any) {
	return status, obj{"code": "PROVISIONING_ERROR_CODE_" + code, "message": "quotes hunter2"}
}

func (n *dbNexus) answer(r *http.Request, parts []string, in obj) (int, any) {
	route := r.Method + " " + parts[0]
	if len(parts) > 2 {
		route += "/" + parts[2]
	}
	if parts[0] == "keyed" {
		route = "keyed " + parts[1]
	}
	switch route {
	case "keyed drives", "keyed vms", "POST drive-snapshots", "POST drive-snapshots/restore":
		if name, _ := in["name"].(string); !nexusName.MatchString(name) {
			n.t.Errorf("Nexus doesn't take the name %q", name)
			return refuse(400, "")
		}
	}
	if route == "keyed vms" {
		if !takesUser(in) {
			n.t.Errorf("Nexus doesn't take the user %q", in["user"])
			return refuse(400, "")
		}
		// The image of a database may name its user, which Nexus doesn't take.
		if strings.HasPrefix(in["name"].(string), "sp-db") && (in["user"] != "0:0" || in["allow_root"] != true || in["allow_root_reason"] == nil) {
			n.t.Errorf("a database asks for the user %v, root: %v (%v)", in["user"], in["allow_root"], in["allow_root_reason"])
		}
	}
	switch route {
	case "GET networks":
		if net := n.networks[parts[1]]; net != nil {
			return 200, net
		}
	case "keyed drives", "keyed vms":
		key, name := in["idempotency_key"].(string), in["name"].(string)
		if made := n.keys[key]; made != "" {
			if n.vms[made] == nil && n.drives[made] == nil {
				return refuse(409, "RESOURCE_CHANGED")
			}
		} else if n.vms[name] != nil || n.drives[name] != nil {
			return refuse(409, "RESOURCE_NAME_TAKEN")
		} else if route == "keyed vms" {
			for _, field := range []string{"endpoints", "shares", "remote_devices", "command"} {
				if in[field] != nil {
					n.t.Errorf("a VM asks for %s", field)
				}
			}
			on := n.networks[in["network_id"].(string)]
			if on == nil {
				on = n.network(in["network_id"].(string))
			}
			vm := &dbVM{id: n.id("vm_"), body: in, labels: in["labels"].(obj), state: "created", env: patched(in["env"], nil), ip: address(on, n.n)}
			if n.publishes {
				vm.endpoints = []obj{{"name": "pg", "port": 5432, "protocol": "tcp"}}
			}
			n.vms[name] = vm
			n.keys[key] = name
		} else {
			n.drives[name] = &fakeDrive{id: n.id("drv_"), name: name, dir: n.dir()}
			n.keys[key] = name
		}
		if route == "keyed vms" {
			return 201, obj{"vm": n.json(n.vms[name]), "revision": "1"}
		}
		return 201, obj{"drive": n.drives[name].json(), "revision": "1"}
	case "GET vms", "DELETE vms", "PATCH vms/env", "POST vms/start", "POST vms/stop":
		if len(parts) == 1 {
			return 200, n.list()
		}
		if vm := n.vm(parts[1]); vm != nil {
			return n.answerVM(route, vm, in)
		}
	case "GET drives", "POST drives/attach", "POST drives/detach":
		d := n.drive(parts[1])
		if d == nil {
			break
		}
		switch route {
		case "POST drives/attach":
			if d.vm != "" {
				n.conflicts++
				return refuse(409, "")
			}
			if n.vm(in["vm_id"].(string)).state == "running" {
				return refuse(409, "")
			}
			d.vm = in["vm_id"].(string)
		case "POST drives/detach":
			if vm := n.vm(d.vm); vm != nil && vm.state == "running" {
				return refuse(409, "")
			}
			d.vm = ""
		}
		return 200, d.json()
	case "GET drive-snapshots":
		if len(parts) == 2 {
			if s := n.snapshots[parts[1]]; s != nil {
				return 200, s.json()
			}
			break
		}
		list := []any{}
		for _, id := range slices.Sorted(maps.Keys(n.snapshots)) {
			if n.snapshots[id].drive == r.URL.Query().Get("drive") {
				list = append(list, n.snapshots[id].json())
			}
		}
		return 200, list
	case "POST drive-snapshots":
		d := n.drive(in["drive"].(string))
		if vm := n.vm(d.vm); vm != nil && vm.server != nil {
			// Copying files isn't atomic, so nothing should change meanwhile.
			vm.server.run(n.t, "psql", "-h", vm.server.config.Socket, "-p", strconv.Itoa(vm.server.config.Port), "-U", "postgres", "-c", "CHECKPOINT")
		}
		s := &fakeSnapshot{id: n.id("snap_"), name: in["name"].(string), drive: d.id, dir: n.dir()}
		n.copy(d.dir, s.dir)
		n.snapshots[s.id] = s
		return 201, s.json()
	case "POST drive-snapshots/restore":
		s, name := n.snapshots[parts[1]], in["name"].(string)
		if n.drives[name] != nil {
			return refuse(409, "")
		}
		d := &fakeDrive{id: n.id("drv_"), name: name, dir: n.dir()}
		n.copy(s.dir, d.dir)
		n.drives[name] = d
		return 201, d.json()
	}
	return refuse(404, "")
}

func (n *dbNexus) list() []obj {
	list := append([]obj{}, n.foreign...)
	for _, vm := range n.vms {
		list = append(list, n.json(vm))
	}
	return list
}

func (s *fakeSnapshot) json() obj {
	return obj{"id": s.id, "name": s.name, "drive_id": s.drive, "size_bytes": 20 << 30}
}

func (n *dbNexus) driveOf(vm *dbVM) *fakeDrive {
	for _, d := range n.drives {
		if d.vm == vm.id {
			return d
		}
	}
	return nil
}

func (n *dbNexus) answerVM(route string, vm *dbVM, in obj) (int, any) {
	switch route {
	case "DELETE vms":
		if d := n.driveOf(vm); d != nil {
			n.t.Errorf("VM %s is removed with drive %s", vm.id, d.id)
		}
		delete(n.vms, vm.body["name"].(string))
		return 204, nil
	case "PATCH vms/env":
		vm.env = patched(vm.env, in)
	case "POST vms/start":
		if vm.state == "running" {
			return refuse(409, "")
		}
		vm.state, vm.exit = "running", nil
		vm.started++
		vm.told = vm.env
		vm.secrets, _ = in["secret_files"].([]any)
		mode, _ := vm.env["STARPORT_DB_MODE"].(string)
		d := n.driveOf(vm)
		switch {
		case mode == "":
		case d == nil:
			n.t.Errorf("VM %s starts without a drive", vm.id)
		case len(vm.secrets) != 1:
			n.t.Errorf("VM %s starts with %d secret files", vm.id, len(vm.secrets))
		case n.fail != nil && n.fail(mode):
			vm.state, vm.exit = "stopped", ending(1)
		case mode == "verify" && n.verified != nil:
			vm.state, vm.exit = "stopped", n.verified
		case n.postgres != nil:
			vm.server = n.postgres.start(n.t, d.dir, vm)
		case mode == "verify":
			vm.state, vm.exit = "stopped", ending(0)
		}
		return 204, nil
	case "POST vms/stop":
		if vm.state == "running" {
			vm.state, vm.exit = "stopped", obj{"exit_reason": "stopped", "last_exit_code": 0}
			vm.server.stop()
			vm.server = nil
		}
	}
	return 200, n.json(vm)
}

// end has a VM end by itself.
func (n *dbNexus) end(vm *dbVM, exit obj) {
	n.mu.Lock()
	defer n.mu.Unlock()
	vm.state, vm.exit = "stopped", exit
}

// one returns the only VM whose name starts with prefix.
func (n *dbNexus) one(prefix string) *dbVM {
	n.t.Helper()
	n.mu.Lock()
	defer n.mu.Unlock()
	var found *dbVM
	for name, vm := range n.vms {
		if strings.HasPrefix(name, prefix) {
			if found != nil {
				n.t.Fatalf("more than one %s", prefix)
			}
			found = vm
		}
	}
	return found
}

func (n *dbNexus) dir() string {
	if n.postgres == nil {
		return ""
	}
	return filepath.Join(n.t.TempDir(), "drive")
}

func (n *dbNexus) copy(from, to string) {
	if n.postgres != nil {
		// Without the lock file it is what a snapshot of a running server has.
		if err := os.CopyFS(to, os.DirFS(from)); err != nil {
			n.t.Error(err)
		}
		if err := os.Chmod(filepath.Join(to, "17/data"), 0o700); err != nil { // the server insists on it
			n.t.Error(err)
		}
		if err := os.Remove(filepath.Join(to, "17/data/postmaster.pid")); err != nil && !os.IsNotExist(err) {
			n.t.Error(err)
		}
	}
}

// binaries is a PostgreSQL installation.
type binaries struct{ dir string }

// findPostgres skips the test if there is none, or if it runs as root.
func findPostgres(t *testing.T) *binaries {
	t.Helper()
	found, _ := filepath.Glob("/usr/lib/postgresql/*/bin/initdb")
	if path, err := exec.LookPath("initdb"); err == nil {
		found = append(found, path)
	}
	if len(found) == 0 || os.Getuid() == 0 {
		t.Skip("needs the programs of a PostgreSQL server, and a user that isn't root")
	}
	return &binaries{filepath.Dir(found[len(found)-1])}
}

// server runs what is in the PostgreSQL image, in this process instead of a VM.
type server struct {
	bin    string
	config pgentry.Config
	cancel context.CancelFunc
	done   chan struct{} // closed when it has ended, with err
	err    error
}

// ports returns ports of this host that are free now.
func ports(t *testing.T, n int) (free []int) {
	for range n {
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Error(err)
			return make([]int, n)
		}
		defer l.Close() //nolint:errcheck // it was only to find the port
		free = append(free, l.Addr().(*net.TCPAddr).Port)
	}
	return free
}

func (b *binaries) start(t *testing.T, drive string, vm *dbVM) *server {
	c, err := pgentry.FromEnv(func(name string) string { v, _ := vm.env[name].(string); return v })
	if err != nil {
		t.Error(err)
		return nil
	}
	dir, err := os.MkdirTemp("", "sp") // a socket's path has to be short
	if err != nil {
		t.Error(err)
		return nil
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	file := vm.secrets[0].(obj)
	c.Secret = filepath.Join(dir, file["name"].(string))
	if err := os.WriteFile(c.Secret, decode64(t, file["content_b64"].(string)), 0o600); err != nil {
		t.Error(err)
	}
	if err := os.MkdirAll(drive, 0o700); err != nil {
		t.Error(err)
	}
	log, err := os.OpenFile(drive+".log", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Error(err)
		return nil
	}
	free := ports(t, 2)
	c.Port, c.ReadyPort = free[0], free[1]
	c.Mount, c.Socket, c.Programs, c.Log = drive, filepath.Join(dir, "s"), b.dir, log
	c.UID, c.GID, c.LocalAuth, c.Listen = os.Getuid(), os.Getgid(), "trust", "127.0.0.1"
	c.CheckMount = func(string) error { return nil }
	c.InitOptions = []string{"--no-sync"}
	c.Options = []string{"-c", "fsync=off", "-c", "log_min_messages=info", "-c", "log_statement=all", "-c", "autovacuum=off"}
	ctx, cancel := context.WithCancel(context.Background())
	s := &server{bin: b.dir, config: c, cancel: cancel, done: make(chan struct{})}
	go func() {
		defer log.Close() //nolint:errcheck // a test
		if s.err = pgentry.Run(ctx, c); s.err != nil {
			_, _ = fmt.Fprintln(log, s.err)
		}
		close(s.done)
	}()
	return s
}

// ended returns the exit code if it has ended.
func (s *server) ended() (code int, ended bool) {
	if s == nil {
		return 0, false
	}
	select {
	case <-s.done:
		if s.err != nil {
			code = 1
		}
		return code, true
	default:
		return 0, false
	}
}

// ready asks as Nexus does.
func (s *server) ready(check obj) bool {
	path := check["http"].(obj)["path"].(string)
	res, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d%s", s.config.ReadyPort, path))
	if err != nil {
		return false
	}
	defer res.Body.Close() //nolint:errcheck // only read from
	return res.StatusCode == http.StatusOK
}

func (s *server) run(t *testing.T, name string, args ...string) {
	if out, err := exec.Command(filepath.Join(s.bin, name), args...).CombinedOutput(); err != nil {
		t.Errorf("%s: %v\n%s", name, err, out)
	}
}

func (s *server) stop() {
	if s != nil {
		s.cancel()
		<-s.done
	}
}

// url signs role in over TCP, as an app does.
func (s *server) url(role, password string) string {
	return fmt.Sprintf("postgres://%s:%s@127.0.0.1:%d/%s?sslmode=disable", role, password, s.config.Port, s.config.Role)
}
