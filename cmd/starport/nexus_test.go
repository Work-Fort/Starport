// SPDX-License-Identifier: Apache-2.0

package main

import (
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
	"time"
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

// dbNexus also has drives, snapshots and commands. It answers like Nexus and outlives the service. It never lets two VMs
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
	execs     []string // commands that were run
	fail      func(cmd []string) bool
	postgres  *binaries // nil: commands only pretend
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

func (v *dbVM) json() obj {
	out := obj{"id": v.id, "name": v.body["name"], "state": v.state, "labels": v.labels, "ip": v.ip, "env": v.env, "network_id": v.body["network_id"], "endpoints": v.endpoints, "project_id": v.body["project_id"]}
	if v.started > 0 {
		out["started_at"] = "2026-01-01T00:00:00Z"
	}
	maps.Copy(out, v.exit)
	return out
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
	status, out := n.answer(r, parts, in)
	if r.Method != http.MethodGet && parts[len(parts)-1] != "exec" && status < 300 {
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
			return 201, obj{"vm": n.vms[name].json(), "revision": "1"}
		}
		return 201, obj{"drive": n.drives[name].json(), "revision": "1"}
	case "GET vms", "DELETE vms", "PATCH vms/env", "POST vms/start", "POST vms/stop", "POST vms/exec":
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
			vm.server.run(n.t, "psql", "-h", vm.server.socket, "-p", strconv.Itoa(vm.server.port), "-U", "postgres", "-c", "CHECKPOINT")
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
		list = append(list, vm.json())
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
		if d := n.driveOf(vm); d != nil && n.postgres != nil {
			vm.server = n.postgres.start(n.t, d.dir, vm)
		}
		return 204, nil
	case "POST vms/stop":
		if vm.state == "running" {
			vm.state, vm.exit = "stopped", obj{"exit_reason": "stopped", "last_exit_code": 0}
			vm.server.stop()
			vm.server = nil
		}
	case "POST vms/exec":
		var cmd []string
		for _, arg := range in["cmd"].([]any) {
			cmd = append(cmd, arg.(string))
		}
		n.execs = append(n.execs, strings.Join(cmd, " "))
		if vm.state != "running" {
			return refuse(409, "")
		}
		code := 0
		if n.fail != nil && n.fail(cmd) {
			code = 1
		} else if n.postgres != nil {
			code = vm.server.exec(n.t, cmd)
		}
		return 200, obj{"exit_code": code, "stdout": "", "stderr": ""}
	}
	return 200, vm.json()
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
	return filepath.Join(n.t.TempDir(), "data")
}

func (n *dbNexus) copy(from, to string) {
	if n.postgres != nil {
		// Without the lock file it is what a snapshot of a running server has.
		if err := os.CopyFS(to, os.DirFS(from)); err != nil {
			n.t.Error(err)
		}
		if err := os.Chmod(to, 0o700); err != nil { // the server insists on it
			n.t.Error(err)
		}
		if err := os.Remove(filepath.Join(to, "postmaster.pid")); err != nil && !os.IsNotExist(err) {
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

// server is what the PostgreSQL image does with a drive and a password file.
type server struct {
	bin, data, socket, secrets string
	port                       int
	cmd                        *exec.Cmd
}

func (b *binaries) start(t *testing.T, data string, vm *dbVM) *server {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Error(err)
		return nil
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	dir, err := os.MkdirTemp("", "sp") // a socket's path has to be short
	if err != nil {
		t.Error(err)
		return nil
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	s := &server{bin: b.dir, data: data, socket: dir, secrets: dir + "/", port: port}
	for _, f := range vm.secrets {
		file := f.(obj)
		if err := os.WriteFile(s.secrets+file["name"].(string), decode64(t, file["content_b64"].(string)), 0o600); err != nil {
			t.Error(err)
		}
	}
	env := vm.body["env"].(obj)
	if _, err := os.Stat(data); os.IsNotExist(err) {
		file := s.secrets + strings.TrimPrefix(env["POSTGRES_PASSWORD_FILE"].(string), "/run/nexus/secrets/")
		s.run(t, "initdb", "-D", data, "-U", "postgres", "--auth-local=trust", "--auth-host=scram-sha-256", "--pwfile="+file, "--no-sync")
		s.launch(t)
		s.run(t, "createdb", "-h", s.socket, "-p", strconv.Itoa(port), "-U", "postgres", env["POSTGRES_DB"].(string))
		return s
	}
	s.launch(t)
	return s
}

func (s *server) run(t *testing.T, name string, args ...string) {
	if out, err := exec.Command(filepath.Join(s.bin, name), args...).CombinedOutput(); err != nil {
		t.Errorf("%s: %v\n%s", name, err, out)
	}
}

func (s *server) launch(t *testing.T) {
	s.cmd = exec.Command(filepath.Join(s.bin, "postgres"), "-D", s.data, "-k", s.socket, "-p", strconv.Itoa(s.port), "-c", "listen_addresses=127.0.0.1", "-c", "log_min_messages=info", "-c", "log_statement=all", "-c", "autovacuum=off")
	log, err := os.OpenFile(s.log(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Error(err)
		return
	}
	defer log.Close() //nolint:errcheck // the server has its own handle
	s.cmd.Stdout, s.cmd.Stderr = log, log
	if err := s.cmd.Start(); err != nil {
		t.Error(err)
		return
	}
	for range 100 {
		if exec.Command(filepath.Join(s.bin, "pg_isready"), "-q", "-h", s.socket, "-p", strconv.Itoa(s.port)).Run() == nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	text, _ := os.ReadFile(s.log())
	t.Errorf("PostgreSQL doesn't start:\n%s", text)
}

func (s *server) log() string { return s.data + ".log" }

// exec runs a command as if the server had its usual paths and port.
func (s *server) exec(t *testing.T, cmd []string) int {
	args := slices.Clone(cmd[1:])
	for i := range args {
		args[i] = strings.ReplaceAll(args[i], "/run/nexus/secrets/", s.secrets)
		args[i] = strings.ReplaceAll(args[i], "/var/run/postgresql", s.socket)
		if i > 0 && args[i-1] == "-p" {
			args[i] = strconv.Itoa(s.port)
		}
	}
	out, err := exec.Command(filepath.Join(s.bin, cmd[0]), args...).CombinedOutput()
	if err != nil {
		t.Logf("%s: %v\n%s", cmd[0], err, out)
		return 1
	}
	return 0
}

func (s *server) stop() {
	if s == nil || s.cmd == nil || s.cmd.Process == nil {
		return
	}
	_ = s.cmd.Process.Signal(os.Interrupt)
	done := make(chan struct{})
	go func() { _ = s.cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		_ = s.cmd.Process.Kill()
		<-done
	}
	s.cmd = nil
}

// url signs role in over TCP, as an app does.
func (s *server) url(role, password string) string {
	return fmt.Sprintf("postgres://%s:%s@127.0.0.1:%d/%s?sslmode=disable", role, password, s.port, role)
}
