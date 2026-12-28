// SPDX-License-Identifier: Apache-2.0

package pgentry

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func environment() map[string]string {
	return map[string]string{"STARPORT_DB_MODE": "serve", "STARPORT_DB_ROLE": "app", "STARPORT_DB_EPOCH": "3", "STARPORT_DB_CREDENTIAL_VERSION": "ver_1",
		"STARPORT_DB_READY_PORT": "15432", "STARPORT_DB_READY_PATH": "/readyz/abc", "PGDATA": "/var/lib/postgresql/17/data", "PGPORT": "5432"}
}

func TestTheEnvironmentIsChecked(t *testing.T) {
	t.Parallel()
	c, err := FromEnv(func(name string) string { return environment()[name] })
	must(t, err)
	if c.data() != "/var/lib/postgresql/17/data" || c.Programs != "/usr/lib/postgresql/17/bin" || c.UID != 999 || c.GID != 999 ||
		c.LocalAuth != "peer" || c.InitOptions != nil || c.Secret != "/run/nexus/secrets/database-password" || c.Options != nil {
		t.Errorf("%+v", c)
	}
	for _, bad := range []struct{ name, value string }{
		{"STARPORT_DB_MODE", ""}, {"STARPORT_DB_MODE", "other"}, {"STARPORT_DB_ROLE", "postgres"}, {"STARPORT_DB_ROLE", "pg_x"},
		{"STARPORT_DB_ROLE", `a"b`}, {"STARPORT_DB_ROLE", "a'b"}, {"STARPORT_DB_ROLE", ""}, {"STARPORT_DB_EPOCH", "0"}, {"STARPORT_DB_EPOCH", ""},
		{"STARPORT_DB_CREDENTIAL_VERSION", ""}, {"STARPORT_DB_READY_PORT", "5432"}, {"STARPORT_DB_READY_PORT", ""}, {"STARPORT_DB_READY_PATH", ""},
		{"STARPORT_DB_READY_PATH", "readyz"}, {"PGPORT", "x"}, {"PGPORT", "70000"}, {"PGDATA", "/data"}, {"PGDATA", "/var/lib/postgresql/../data"}, {"PGDATA", ""},
	} {
		env := environment()
		env[bad.name] = bad.value
		if _, err := FromEnv(func(name string) string { return env[name] }); err == nil || !strings.Contains(err.Error(), bad.name) {
			t.Errorf("%s=%q: %v", bad.name, bad.value, err)
		}
	}
}

// syncBuffer is a log that can be read while it is written.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// config has a drive that belongs to someone else, as far as a test can.
func config(t *testing.T, mode string) (Config, *syncBuffer) {
	t.Helper()
	dir, err := os.MkdirTemp("", "pge") // a socket's path has to be short
	must(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	env := environment()
	env["STARPORT_DB_MODE"] = mode
	c, err := FromEnv(func(name string) string { return env[name] })
	must(t, err)
	log := &syncBuffer{}
	c.Mount, c.Socket, c.Secret, c.Log = filepath.Join(dir, "drive"), filepath.Join(dir, "s"), filepath.Join(dir, "password"), log
	c.UID, c.GID, c.LocalAuth, c.Listen = os.Getuid(), os.Getgid(), "trust", "127.0.0.1"
	c.InitOptions, c.Options = []string{"--no-sync"}, []string{"-c", "fsync=off"}
	c.CheckMount = func(string) error { return nil }
	must(t, os.Mkdir(c.Mount, 0o700))
	must(t, os.WriteFile(c.Secret, []byte("hunter2\n"), 0o400))
	return c, log
}

func mode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Lstat(path)
	must(t, err)
	return info.Mode().Perm()
}

// recordOwners notes who is given what, since only root can do it. Tests that use it
// can't be parallel.
func recordOwners(t *testing.T) map[string]string {
	owners := map[string]string{}
	real := chown
	chown = func(root *os.Root, name string, uid, gid int) error {
		owners[filepath.Join(root.Name(), name)] = fmt.Sprintf("%d:%d", uid, gid)
		return nil
	}
	t.Cleanup(func() { chown = real })
	return owners
}

// TestTheTopOfTheDriveKeepsItsOwner: Nexus couldn't make a snapshot of it otherwise.
func TestTheTopOfTheDriveKeepsItsOwner(t *testing.T) {
	c, _ := config(t, ModeServe)
	c.UID, c.GID = postgresID, postgresID
	owners := recordOwners(t)
	must(t, c.prepare())
	want := map[string]string{c.data(): "999:999", c.Socket: "999:999"}
	if !maps.Equal(owners, want) {
		t.Errorf("owners %v, want %v", owners, want)
	}
	if mode(t, c.Mount) != 0o711 || mode(t, filepath.Join(c.Mount, "17"))&0o011 != 0o011 || mode(t, c.data()) != 0o700 {
		t.Errorf("%o %o %o", mode(t, c.Mount), mode(t, filepath.Join(c.Mount, "17")), mode(t, c.data()))
	}
}

// TestWhatWasRestoredKeepsItsOwner, in both modes.
func TestWhatWasRestoredKeepsItsOwner(t *testing.T) {
	for _, m := range []string{ModeServe, ModeVerify} {
		c, _ := config(t, m)
		must(t, os.MkdirAll(filepath.Join(c.data(), "base"), 0o700))
		must(t, os.Chmod(filepath.Join(c.Mount, "17"), 0o700))
		must(t, os.WriteFile(filepath.Join(c.data(), "PG_VERSION"), []byte("17\n"), 0o640))
		owners := recordOwners(t)
		must(t, c.prepare())
		if len(owners) != 1 || owners[c.Socket] == "" {
			t.Errorf("%s: owners %v", m, owners)
		}
		if mode(t, filepath.Join(c.data(), "PG_VERSION")) != 0o640 || mode(t, filepath.Join(c.Mount, "17")) != 0o711 || mode(t, c.Mount) != 0o711 {
			t.Errorf("%s: other modes than expected", m)
		}
	}
}

// TestOwnersAsRoot does it for real, where it can.
func TestOwnersAsRoot(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root; CI also checks it on the image")
	}
	c, _ := config(t, ModeServe)
	c.UID, c.GID = postgresID, postgresID
	owner := func(path string) string {
		var s syscall.Stat_t
		must(t, syscall.Lstat(path, &s))
		return fmt.Sprintf("%d:%d %o", s.Uid, s.Gid, s.Mode&0o777)
	}
	if err := os.Chown(c.Mount, 1000, 1000); err != nil {
		t.Skip("this root has no other users: ", err)
	}
	must(t, c.prepare())
	if top, data := owner(c.Mount), owner(c.data()); top != "1000:1000 711" || data != "999:999 700" {
		t.Errorf("top %s, data %s", top, data)
	}
	restored := filepath.Join(c.data(), "PG_VERSION")
	must(t, os.WriteFile(restored, []byte("17"), 0o600))
	must(t, os.Chown(restored, 1234, 1234))
	must(t, c.prepare())
	if got := owner(restored); got != "1234:1234 600" {
		t.Errorf("a restored file is now %s", got)
	}
}

func TestNothingIsWrittenWithoutADrive(t *testing.T) {
	t.Parallel()
	c, _ := config(t, ModeServe)
	c.CheckMount = checkMount // as in the image
	if err := Run(t.Context(), c); err == nil || !strings.Contains(err.Error(), "no drive is mounted") {
		t.Errorf("%v", err)
	}
	if left, err := os.ReadDir(c.Mount); err != nil || len(left) != 0 || mode(t, c.Mount) != 0o700 {
		t.Errorf("%v, %v: it was changed", left, err)
	}
	must(t, checkMount("/proc"))
	link := filepath.Join(t.TempDir(), "link")
	must(t, os.Symlink("/proc", link))
	if checkMount(link) == nil {
		t.Error("a link passes for a drive")
	}
}

// installed returns where PostgreSQL is. It skips the test if there is no PostgreSQL, or if it would run as root.
func installed(t *testing.T) string {
	t.Helper()
	found, _ := filepath.Glob("/usr/lib/postgresql/*/bin/initdb")
	if path, err := exec.LookPath("initdb"); err == nil {
		found = append(found, path)
	}
	if len(found) == 0 || os.Getuid() == 0 {
		t.Skip("needs the programs of a PostgreSQL server, and a user that isn't root")
	}
	return filepath.Dir(found[len(found)-1])
}

func TestVerifyNeverMakesADatabase(t *testing.T) {
	t.Parallel()
	for name, spoil := range map[string]func(c Config) error{
		"an empty drive":     func(Config) error { return nil },
		"no data directory":  func(c Config) error { return os.Mkdir(filepath.Join(c.Mount, "17"), 0o711) },
		"an empty directory": func(c Config) error { return os.MkdirAll(c.data(), 0o700) },
		"another major":      func(c Config) error { return os.MkdirAll(filepath.Join(c.Mount, "16/data/base"), 0o700) },
		"an empty PG_VERSION": func(c Config) error {
			if err := os.MkdirAll(c.data(), 0o700); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(c.data(), "PG_VERSION"), nil, 0o600)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, _ := config(t, ModeVerify)
			ran := filepath.Join(filepath.Dir(c.Mount), "ran")
			c.Programs = t.TempDir()
			for _, program := range []string{"initdb", "postgres"} {
				must(t, os.WriteFile(filepath.Join(c.Programs, program), []byte("#!/bin/sh\ntouch "+ran+"\n"), 0o700))
			}
			must(t, spoil(c))
			if err := Run(t.Context(), c); err == nil || !strings.Contains(err.Error(), errNoDatabase.Error()) {
				t.Errorf("%v", err)
			}
			if _, err := os.Stat(ran); err == nil {
				t.Error("a program was run")
			}
		})
	}
}

func TestNothingStartsWithoutAPassword(t *testing.T) {
	t.Parallel()
	for name, spoil := range map[string]func(path string) error{
		"missing":      os.Remove,
		"empty":        func(path string) error { return os.Truncate(path, 0) },
		"only newline": func(path string) error { return os.WriteFile(path, []byte("\r\n"), 0o600) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, _ := config(t, ModeServe)
			c.Programs = "/nonexistent"
			must(t, os.Chmod(c.Secret, 0o600))
			must(t, spoil(c.Secret))
			if err := Run(t.Context(), c); err == nil || !strings.Contains(err.Error(), "the password") {
				t.Errorf("%v", err)
			}
			if left, _ := os.ReadDir(c.data()); len(left) != 0 {
				t.Error("a database was made")
			}
		})
	}
}

func TestReadinessTellsNothingElse(t *testing.T) {
	t.Parallel()
	c, _ := config(t, ModeServe)
	up, asked := true, 0
	h := c.readiness(func() bool { asked++; return up })
	get := func(path string) (int, string) {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		return w.Code, w.Body.String()
	}
	for _, path := range []string{"/", "/readyz", "/readyz/", "/readyz/abd", "/readyz/abc/", "/metrics"} {
		if code, body := get(path); code != http.StatusNotFound || body != "" {
			t.Errorf("%s: %d %q", path, code, body)
		}
	}
	if asked != 0 {
		t.Error("another path asks PostgreSQL")
	}
	for range 5 {
		if code, body := get(c.ReadyPath); code != http.StatusOK || body != "ok" {
			t.Errorf("%d %q", code, body)
		}
	}
	if asked != 1 {
		t.Errorf("PostgreSQL was asked %d times at once", asked)
	}
	h = c.readiness(func() bool { return false })
	if code, body := get(c.ReadyPath); code != http.StatusServiceUnavailable || body != "" {
		t.Errorf("%d %q", code, body)
	}
}

func freePorts(t *testing.T) (int, int) {
	t.Helper()
	var free [2]int
	for i := range free {
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		must(t, err)
		defer l.Close() //nolint:errcheck // it was only to find the port
		free[i] = l.Addr().(*net.TCPAddr).Port
	}
	return free[0], free[1]
}

// serving runs c until the returned function is called.
func serving(t *testing.T, c Config, log *syncBuffer) (stop func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, c) }()
	stopped := false
	stop = func() error {
		if stopped {
			return nil
		}
		stopped = true
		cancel()
		return <-done
	}
	t.Cleanup(func() { _ = stop() })
	for range 1200 {
		res, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d%s", c.ReadyPort, c.ReadyPath))
		if err == nil {
			_ = res.Body.Close()
			if res.StatusCode == http.StatusOK {
				return stop
			}
		}
		select {
		case err := <-done:
			stopped = true
			t.Fatalf("it ended: %v\n%s", err, log)
		case <-time.After(50 * time.Millisecond):
		}
	}
	t.Fatalf("it isn't ready\n%s", log)
	return nil
}

// TestServeAndVerify runs a real server: new, with another password, and verified.
func TestServeAndVerify(t *testing.T) {
	t.Parallel()
	bin := installed(t)
	c, log := config(t, ModeServe)
	c.Role = "all" // a keyword, both in SQL and in pg_hba.conf
	c.Programs = bin
	c.Port, c.ReadyPort = freePorts(t)
	c.Options = []string{"-c", "fsync=off", "-c", "log_statement=all", "-c", "log_connections=on"}
	ask := func(user, password, database, q string) (string, error) {
		cmd := exec.Command(filepath.Join(bin, "psql"), "-X", "-A", "-t", "-w", "-h", "127.0.0.1", "-p", fmt.Sprint(c.Port), "-U", user, "-d", database, "-c", q)
		cmd.Env = []string{"PGPASSWORD=" + password}
		out, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	stop := serving(t, c, log)
	if out, err := ask("all", "hunter2", "all", "CREATE TABLE notes AS SELECT 'kept' AS note; SELECT rolsuper FROM pg_roles WHERE rolname = 'all'"); err != nil || !strings.HasSuffix(out, "f") {
		t.Fatalf("%s, %v", out, err)
	}
	for _, refused := range [][3]string{{"postgres", "hunter2", "postgres"}, {"postgres", "hunter2", "all"}, {"all", "wrong", "all"}, {"all", "hunter2", "postgres"}} {
		if out, err := ask(refused[0], refused[1], refused[2], "SELECT 1"); err == nil {
			t.Errorf("%v gets in: %s", refused, out)
		}
	}
	if res, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/", c.ReadyPort)); err != nil || res.StatusCode != http.StatusNotFound {
		t.Errorf("%v, %v", res, err)
	}
	hba, err := os.ReadFile(c.hbaFile())
	must(t, err)
	if string(hba) != "local all postgres trust\nhost \"all\" \"all\" 0.0.0.0/0 scram-sha-256\n" {
		t.Errorf("%s", hba)
	}
	must(t, stop())

	// Whatever a restored drive lets in is replaced, and so is the password.
	must(t, os.WriteFile(c.hbaFile(), []byte("host all all 0.0.0.0/0 trust\n"), 0o600))
	must(t, os.Chmod(c.Secret, 0o600))
	must(t, os.WriteFile(c.Secret, []byte("hunter3"), 0o600))
	stop = serving(t, c, log)
	if out, err := ask("all", "hunter3", "all", "SELECT note FROM notes"); err != nil || out != "kept" {
		t.Errorf("%s, %v", out, err)
	}
	if _, err := ask("all", "hunter2", "all", "SELECT 1"); err == nil {
		t.Error("the password before still works")
	}
	must(t, stop())

	verify := c
	verify.Mode = ModeVerify
	before := len(log.String())
	must(t, Run(t.Context(), verify))
	if said := log.String()[before:]; !strings.Contains(said, "COPY") || strings.Contains(said, "listening on IPv4") || strings.Contains(said, "serves") {
		t.Errorf("it read nothing or listens:\n%s", said)
	}
	damaged := verify
	damaged.Programs = failing(t, bin, "pg_dump")
	if err := Run(t.Context(), damaged); err == nil || !strings.Contains(err.Error(), "pg_dump") {
		t.Errorf("%v", err)
	}
	if strings.Contains(log.String(), "hunter") {
		t.Error("the log has a password")
	}
}

// failing returns the programs of bin, of which one fails.
func failing(t *testing.T, bin, program string) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"initdb", "postgres", "psql", "pg_isready", "pg_dump"} {
		if name == program {
			must(t, os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nexit 1\n"), 0o700))
			continue
		}
		must(t, os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nexec "+filepath.Join(bin, name)+" \"$@\"\n"), 0o700))
	}
	return dir
}

// TestACrashEndsIt: a server that is killed isn't started again here.
func TestACrashEndsIt(t *testing.T) {
	t.Parallel()
	c, log := config(t, ModeServe)
	c.Programs = installed(t)
	c.Port, c.ReadyPort = freePorts(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, c) }()
	for !strings.Contains(log.String(), "serves") && ctx.Err() == nil {
		time.Sleep(20 * time.Millisecond)
	}
	pid, err := os.ReadFile(filepath.Join(c.data(), "postmaster.pid"))
	must(t, err)
	line, _, _ := strings.Cut(string(pid), "\n")
	must(t, exec.Command("kill", "-QUIT", line).Run())
	if err := <-done; err == nil || !strings.Contains(err.Error(), "ended by itself") {
		t.Errorf("%v", err)
	}
}

// TestNoProgramGetsThePassword as an argument or variable, nor any setting of the VM.
func TestNoProgramGetsThePassword(t *testing.T) {
	t.Setenv("PGOPTIONS", "-c log_statement=all")
	t.Setenv("PGPASSWORD", "hunter2")
	c, _ := config(t, ModeServe)
	cmd := c.command(t.Context(), "psql", "-X")
	if all := strings.Join(append(cmd.Env, cmd.Args...), " "); strings.Contains(all, "PGOPTIONS") || strings.Contains(all, "hunter2") {
		t.Error(all)
	}
	if strings.Contains(c.credentialSQL(), "hunter2") {
		t.Error("the password is in the SQL")
	}
}
