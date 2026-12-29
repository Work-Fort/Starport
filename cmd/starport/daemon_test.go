// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/Work-Fort/Starport/internal/infra/dbtest"
	webui "github.com/Work-Fort/Starport/web"
)

// TestMain lets the test binary stand in for the daemon.
func TestMain(m *testing.M) {
	if os.Getenv("STARPORT_TEST_MAIN") != "" {
		main()
		return
	}
	os.Exit(m.Run())
}

func freeAddr(t *testing.T) (host, port string) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	defer l.Close() //nolint:errcheck // test cleanup
	host, port, err = net.SplitHostPort(l.Addr().String())
	must(t, err)
	return host, port
}

func command(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, os.Args[0], args...)
	cmd.Env = append(os.Environ(), "STARPORT_TEST_MAIN=1", "XDG_CONFIG_HOME="+t.TempDir())
	cmd.Stderr = t.Output()
	return cmd
}

func status(url string) int {
	client := http.Client{Timeout: 5 * time.Second}
	res, err := client.Get(url)
	if err != nil {
		return 0
	}
	defer res.Body.Close() //nolint:errcheck // only read
	return res.StatusCode
}

// TestDaemon starts the real process twice on the same database, and ends it
// with the signal that service managers send.
func TestDaemon(t *testing.T) {
	t.Parallel()
	dbtest.Each(t, func(t *testing.T, db string) {
		for range 2 {
			host, port := freeAddr(t)
			cmd := command(t, "daemon", "--bind", host, "--port", port, "--db", db)
			must(t, cmd.Start())
			ended := make(chan error, 1)
			go func() { ended <- cmd.Wait() }()
			url := "http://" + net.JoinHostPort(host, port)
			for deadline := time.Now().Add(20 * time.Second); status(url+"/v1/health") != 200; time.Sleep(20 * time.Millisecond) {
				select {
				case err := <-ended:
					t.Fatalf("the daemon did not start: %v", err)
				default:
				}
				if time.Now().After(deadline) {
					t.Fatal("the daemon doesn't answer")
				}
			}
			want := 267
			if webui.Files() != nil {
				want = 200
			}
			if code := status(url + "/ui/health"); code != want {
				t.Errorf("/ui/health: got %d, want %d", code, want)
			}
			must(t, cmd.Process.Signal(syscall.SIGTERM))
			select {
			case err := <-ended:
				must(t, err)
			case <-time.After(15 * time.Second):
				t.Fatal("the daemon doesn't stop")
			}
		}
	})
}

func TestDaemonFailsOnATakenPort(t *testing.T) {
	t.Parallel()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	defer l.Close() //nolint:errcheck // test cleanup
	host, port, err := net.SplitHostPort(l.Addr().String())
	must(t, err)
	err = command(t, "daemon", "--bind", host, "--port", port, "--db", filepath.Join(t.TempDir(), "s.db")).Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Errorf("got %v, want exit status 1", err)
	}
}

// TestShutdown lets a request finish that is under way, and cuts one that
// takes longer than the timeout.
func TestShutdown(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		timeout time.Duration
		finish  bool
	}{"finish": {10 * time.Second, true}, "cut": {50 * time.Millisecond, false}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			arrived, release := make(chan struct{}), make(chan struct{})
			server := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				close(arrived)
				<-release
				_, _ = io.WriteString(w, "done\n")
			})}
			l, err := net.Listen("tcp", "127.0.0.1:0")
			must(t, err)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ended := make(chan error, 1)
			go func() { ended <- serve(ctx, []*http.Server{server}, []net.Listener{l}, c.timeout) }()

			body := make(chan string, 1)
			go func() {
				res, err := http.Get("http://" + l.Addr().String())
				if err != nil {
					body <- ""
					return
				}
				defer res.Body.Close() //nolint:errcheck // only read
				line, _ := bufio.NewReader(res.Body).ReadString('\n')
				body <- line
			}()
			<-arrived
			cancel()
			if c.finish {
				// It must wait for the request.
				select {
				case err := <-ended:
					t.Fatalf("it ended during the request: %v", err)
				case <-time.After(100 * time.Millisecond):
				}
				close(release)
			} else {
				defer close(release)
			}
			must(t, <-ended)
			if got := <-body; (got == "done\n") != c.finish {
				t.Errorf("the client got %q", got)
			}
		})
	}
}
