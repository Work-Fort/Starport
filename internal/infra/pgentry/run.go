// SPDX-License-Identifier: Apache-2.0

package pgentry

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	poll = 100 * time.Millisecond
	// asked is how long an answer of pg_isready is good for, so that many requests
	// don't start many processes.
	asked = time.Second
	// quit is how long a program has to end after it was told to.
	quit = 30 * time.Second
)

var errNoDatabase = errors.New("the drive has no database")

// Run runs c until the server ends or ctx does. With ModeVerify it returns once the
// database was read. Any error means that the database isn't as it should be.
func Run(ctx context.Context, c Config) error {
	if err := c.prepare(); err != nil {
		return fmt.Errorf("prepare the drive: %w", err)
	}
	if err := c.drop(); err != nil {
		return err
	}
	if err := c.checkSecret(); err != nil {
		return err
	}
	if err := c.ensure(ctx); err != nil {
		return err
	}
	if err := c.writeHBA(); err != nil {
		return fmt.Errorf("write pg_hba.conf: %w", err)
	}
	if err := c.bootstrap(ctx); err != nil {
		return err
	}
	if c.Mode == ModeVerify {
		return nil
	}
	return c.serve(ctx)
}

// checkSecret fails if there is no password. PostgreSQL reads it by itself, so it is
// in no argument and no variable.
func (c Config) checkSecret() error {
	password, err := os.ReadFile(c.Secret)
	defer clear(password)
	if err != nil {
		return fmt.Errorf("the password can't be read: %w", err)
	}
	if len(bytes.TrimRight(password, "\r\n")) == 0 {
		return errors.New("the password is empty")
	}
	return nil
}

// ensure makes sure that there is a database. Only ModeServe may make one.
func (c Config) ensure(ctx context.Context) error {
	version, err := os.ReadFile(filepath.Join(c.data(), "PG_VERSION"))
	switch {
	case err == nil && len(bytes.TrimSpace(version)) > 0:
		return nil
	case err == nil:
		return fmt.Errorf("%w: PG_VERSION is empty", errNoDatabase)
	case !errors.Is(err, fs.ErrNotExist):
		return err
	case c.Mode != ModeServe:
		return errNoDatabase
	}
	args := []string{"--username=postgres", "--auth-local=" + c.LocalAuth, "--auth-host=reject", "--encoding=UTF8", "-D", c.data()}
	if err := c.command(ctx, "initdb", append(args, c.InitOptions...)...).Run(); err != nil {
		return fmt.Errorf("initdb: %w", err)
	}
	return nil
}

// hba lets the superuser in over the socket only, and the role of the app over the
// network only. A quoted name is never a keyword, such as all.
func (c Config) hba() string {
	return fmt.Sprintf("local all postgres %s\nhost \"%s\" \"%s\" 0.0.0.0/0 scram-sha-256\n", c.LocalAuth, c.Role, c.Role)
}

// writeHBA replaces whatever a restored database had.
func (c Config) writeHBA() error {
	file := c.hbaFile()
	fresh := file + ".starport"
	if err := os.Remove(fresh); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.WriteFile(fresh, []byte(c.hba()), 0o600); err != nil {
		return err
	}
	return os.Rename(fresh, file)
}

func (c Config) hbaFile() string { return filepath.Join(c.data(), "pg_hba.conf") }

// command returns a PostgreSQL program that is told to end when ctx does. It gets no
// setting from the environment.
func (c Config) command(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, filepath.Join(c.Programs, name), args...)
	cmd.Env = []string{"PATH=" + c.Programs + ":/usr/local/bin:/usr/bin:/bin"}
	for _, keep := range []string{"LANG", "LC_ALL", "TZ"} {
		if v, ok := os.LookupEnv(keep); ok {
			cmd.Env = append(cmd.Env, keep+"="+v)
		}
	}
	cmd.Dir = "/"
	cmd.Stderr = c.Log
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = quit
	return cmd
}

// server is a running PostgreSQL.
type server struct {
	cmd  *exec.Cmd
	done chan struct{} // closed when it has ended, with err
	err  error
}

// start runs PostgreSQL on the socket, and on the addresses of listen if there are any.
// It isn't bound to a context: only stop ends it.
func (c Config) start(listen string) (*server, error) {
	args := []string{"-D", c.data(), "-c", "listen_addresses=" + listen, "-c", "port=" + strconv.Itoa(c.Port), "-k", c.Socket, "-c", "hba_file=" + c.hbaFile(),
		"-c", "logging_collector=off", "-c", "log_destination=stderr"} // to the log of the VM, not onto the drive
	s := &server{cmd: c.command(context.Background(), "postgres", append(args, c.Options...)...), done: make(chan struct{})}
	s.cmd.Stdout = c.Log
	if err := s.cmd.Start(); err != nil {
		return nil, fmt.Errorf("start PostgreSQL: %w", err)
	}
	go func() {
		s.err = s.cmd.Wait()
		close(s.done)
	}()
	return s, nil
}

// stop ends all sessions and waits until everything is on the drive.
func (s *server) stop() error {
	_ = s.cmd.Process.Signal(syscall.SIGINT) // it may have ended
	<-s.done
	if s.err != nil {
		return fmt.Errorf("PostgreSQL didn't stop cleanly: %w", s.err)
	}
	return nil
}

func (s *server) ended() error {
	if s.err != nil {
		return fmt.Errorf("PostgreSQL ended by itself: %w", s.err)
	}
	return errors.New("PostgreSQL ended by itself")
}

func (c Config) answers(ctx context.Context, host string) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return c.command(ctx, "pg_isready", "-q", "-h", host, "-p", strconv.Itoa(c.Port)).Run() == nil
}

// await returns once s answers on host. Recovery takes as long as it takes: whoever
// waits for this instance decides when to give up.
func (c Config) await(ctx context.Context, s *server, host string) error {
	for !c.answers(ctx, host) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.done:
			return s.ended()
		case <-time.After(poll):
		}
	}
	return nil
}

// bootstrap sets the password while nothing can connect but over the socket.
func (c Config) bootstrap(ctx context.Context) error {
	s, err := c.start("")
	if err != nil {
		return err
	}
	err = c.await(ctx, s, c.Socket)
	if err == nil {
		err = c.setCredential(ctx)
	}
	if err == nil && c.Mode == ModeVerify {
		// A dump reads every row there is.
		if err = c.command(ctx, "pg_dump", "-h", c.Socket, "-p", strconv.Itoa(c.Port), "-U", "postgres", "-d", c.Role, "-f", "/dev/null").Run(); err != nil {
			err = fmt.Errorf("pg_dump: %w", err)
		}
	}
	return errors.Join(err, s.stop())
}

func (c Config) setCredential(ctx context.Context) error {
	cmd := c.command(ctx, "psql", "-X", "-q", "-v", "ON_ERROR_STOP=1", "-h", c.Socket, "-p", strconv.Itoa(c.Port), "-U", "postgres", "-d", "postgres")
	cmd.Stdin = strings.NewReader(c.credentialSQL())
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("set the password: %w", err)
	}
	return nil
}

// credentialSQL has the server read the password from its file, so that it is in no
// command, no log and no error. It can be repeated.
func (c Config) credentialSQL() string {
	return strings.NewReplacer("{role}", c.Role, "{file}", strings.ReplaceAll(c.Secret, "'", "''")).Replace(`
DO $starport$
DECLARE password text := rtrim(pg_read_file('{file}'), E'\r\n');
BEGIN
	IF password = '' THEN
		RAISE EXCEPTION 'the password is empty';
	END IF;
	PERFORM set_config('password_encryption', 'scram-sha-256', true);
	IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = '{role}') THEN
		CREATE ROLE "{role}";
	END IF;
	BEGIN
		EXECUTE format('ALTER ROLE "{role}" LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS PASSWORD %L', password);
	EXCEPTION WHEN OTHERS THEN
		RAISE EXCEPTION 'the password was not accepted';
	END;
	ALTER ROLE postgres PASSWORD NULL;
END
$starport$;
SELECT 'CREATE DATABASE "{role}" OWNER "{role}"' WHERE NOT EXISTS (SELECT FROM pg_database WHERE datname = '{role}') \gexec
ALTER DATABASE "{role}" OWNER TO "{role}";
DO $starport$ BEGIN PERFORM pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = '{role}'; END $starport$;
`)
}

// serve lets apps in, and says so to Nexus, until ctx or the server ends.
func (c Config) serve(ctx context.Context) error {
	s, err := c.start(c.Listen)
	if err != nil {
		return err
	}
	if err := c.await(ctx, s, "127.0.0.1"); err != nil {
		stopped := s.stop()
		if ctx.Err() != nil {
			return stopped // it was asked to
		}
		return errors.Join(err, stopped)
	}
	host := c.Listen
	if host == "*" {
		host = ""
	}
	l, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(c.ReadyPort)))
	if err != nil {
		return errors.Join(fmt.Errorf("readiness: %w", err), s.stop())
	}
	ready := &http.Server{Handler: c.readiness(func() bool { return c.answers(ctx, "127.0.0.1") }),
		ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: time.Minute, MaxHeaderBytes: 8 << 10}
	failed := make(chan error, 1)
	go func() { failed <- ready.Serve(l) }()
	defer ready.Close() //nolint:errcheck // nothing is left to say
	_, _ = fmt.Fprintf(c.Log, "starport-pg: instance %d serves\n", c.Epoch)
	select {
	case <-ctx.Done():
		_ = ready.Close()
		return s.stop()
	case <-s.done:
		return s.ended()
	case err := <-failed:
		return errors.Join(fmt.Errorf("readiness: %w", err), s.stop())
	}
}

// readiness answers on the path of this instance alone. It exists only after the
// password was set.
func (c Config) readiness(answers func() bool) http.Handler {
	var mu sync.Mutex
	var last time.Time
	var up bool
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != c.ReadyPath {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		mu.Lock()
		if time.Since(last) > asked {
			up = answers()
			last = time.Now()
		}
		now := up
		mu.Unlock()
		if !now {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, "ok")
	})
}
