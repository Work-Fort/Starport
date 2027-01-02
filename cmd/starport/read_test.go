// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Starport/internal/app"
	"github.com/Work-Fort/Starport/internal/domain"
	"github.com/Work-Fort/Starport/internal/infra/httpapi"
	"github.com/Work-Fort/Starport/internal/infra/mtls"
)

// shell runs the commands against one Starport.
type shell struct {
	*testing.T
	flags []string // how to connect
}

// run returns what a command prints, without starting a process.
func (s shell) run(args ...string) (out, notes string, err error) {
	s.Helper()
	var stdout, stderr bytes.Buffer
	root := rootCommand()
	root.SetArgs(append(slices.Clone(args), s.flags...))
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	err = root.ExecuteContext(s.Context())
	return stdout.String(), stderr.String(), err
}

func (s shell) ok(args ...string) (out, notes string) {
	s.Helper()
	out, notes, err := s.run(args...)
	if err != nil {
		s.Fatalf("%v: %v", args, err)
	}
	return out, notes
}

// refused expects an error that says all of these.
func (s shell) refused(args []string, want ...string) {
	s.Helper()
	out, _, err := s.run(args...)
	if err == nil {
		s.Errorf("%v worked: %s", args, out)
		return
	}
	if out != "" {
		s.Errorf("%v printed %q besides the error", args, out)
	}
	for _, w := range want {
		if !strings.Contains(err.Error(), w) {
			s.Errorf("%v: got %q, want %q in it", args, err, w)
		}
	}
}

func (s shell) as(flags ...string) shell { return shell{s.T, flags} }

func file(t *testing.T, content string) string {
	t.Helper()
	name := filepath.Join(t.TempDir(), "file")
	must(t, os.WriteFile(name, []byte(content), 0o600))
	return name
}

// pemFiles writes a client certificate and its key.
func pemFiles(t *testing.T, c *tls.Certificate) (cert, key string) {
	t.Helper()
	raw, err := x509.MarshalPKCS8PrivateKey(c.PrivateKey)
	must(t, err)
	return file(t, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Certificate[0]}))),
		file(t, string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: raw})))
}

// served is a Starport with an installation that has two of everything, behind both of
// its listeners.
type served struct {
	*world
	plain, secure string // URLs
	ca            *testCA
	caFile        string
}

func serveWorld(t *testing.T, path string) *served {
	t.Helper()
	w := up(t, path)
	w.allow(domain.Grant{Principal: "user:ann", ProjectID: "prj_1", Permission: domain.PermissionRead},
		domain.Grant{Principal: "mtls:builder", ProjectID: "prj_1", Permission: domain.PermissionRead},
		domain.Grant{Principal: "user:runner", ProjectID: "prj_1", Permission: domain.PermissionRunJob})
	w.do(domain.NewTask{Kind: domain.OperationBackup})
	w.do(domain.NewTask{Kind: domain.OperationBackup})
	w.approve(domain.JobBootstrap)
	// The first job succeeds, and the second is stopped for taking too long.
	for _, want := range []domain.TaskState{domain.TaskSucceeded, domain.TaskFailed} {
		task, err := w.request("user:runner", domain.NewTask{Kind: domain.OperationJob, Purpose: domain.JobBootstrap, Job: job()})
		must(t, err)
		w.pass()
		if want == domain.TaskFailed {
			w.clock += 11 * time.Minute
		} else {
			w.nexus.end(w.nexus.one("sp-job"), obj{"exit_reason": "exited", "last_exit_code": 0})
		}
		if task = w.finish(task.ID); task.State != want {
			t.Fatalf("%+v, want %s", task, want)
		}
	}
	_, err := w.submit("user:admin", domain.Change{Kind: domain.OperationRollout})
	must(t, err)
	w.components()

	api := &httpapi.API{Health: app.NewHealth(w.store), Service: w.service, Tasks: w.tasks, Tokens: tokens{}}
	plain := httptest.NewServer(api.Server("").Handler)
	t.Cleanup(plain.Close)
	out := &served{world: w, plain: plain.URL, ca: newCA(t)}
	files := out.ca.files()
	out.caFile = files.clientCA
	server := api.CertificateServer("", mtls.Identify("agents.example"))
	server.TLSConfig, err = mtls.ServerConfig(mtls.Files{Cert: files.cert, Key: files.key, ClientCA: files.clientCA})
	must(t, err)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	go func() { _ = server.ServeTLS(listener, "", "") }()
	t.Cleanup(func() { _ = server.Close() })
	out.secure = "https://" + listener.Addr().String()
	return out
}

func (s *served) bearer(who string) shell {
	s.Helper()
	return shell{s.T, []string{"--url", s.plain, "--token-file", file(s.T, who+"\n")}}
}

func (s *served) certificate(name string) shell {
	s.Helper()
	cert, key := pemFiles(s.T, s.ca.client(name))
	return shell{s.T, []string{"--url", s.secure, "--ca-cert", s.caFile, "--client-cert", cert, "--client-key", key}}
}

// wire returns the answer of the API itself.
func (s *served) wire(path string) string {
	s.Helper()
	r, err := http.NewRequestWithContext(s.Context(), "GET", s.plain+"/api/v1/projects"+path, nil)
	must(s.T, err)
	r.Header.Set("Authorization", "Bearer ann")
	res, err := http.DefaultClient.Do(r)
	must(s.T, err)
	defer res.Body.Close() //nolint:errcheck // only read
	body, err := io.ReadAll(res.Body)
	must(s.T, err)
	if res.StatusCode != 200 {
		s.Fatalf("%s: got %d %s", path, res.StatusCode, body)
	}
	return string(body)
}

// first returns a field of the first entry of a list.
func (s *served) first(path, list, field string) string {
	s.Helper()
	var out obj
	must(s.T, json.Unmarshal([]byte(s.wire(path)), &out))
	entries, _ := out[list].([]any)
	if len(entries) < 2 {
		s.Fatalf("%s has %d entries, want 2 or more", path, len(entries))
	}
	return entries[0].(obj)[field].(string)
}

// TestCLIReadsEverythingTheUIShows runs each command with a token and with a client
// certificate, as a table and as JSON.
func TestCLIReadsEverythingTheUIShows(t *testing.T) {
	each(t, func(t *testing.T, path string) {
		s := serveWorld(t, path)
		id := string(s.id)
		one := "/prj_1/installations/" + id
		revision := s.first(one+"/revisions", "revisions", "revision_id")
		operation := s.first(one+"/operations", "operations", "operation_id")
		backup := s.first(one+"/database/backups", "backups", "backup_id")
		run := s.first(one+"/jobs", "job_runs", "job_run_id")
		ann, builder := s.bearer("ann"), s.certificate("builder.agents.example")
		for _, c := range []struct {
			command string
			path    string
			want    []string // in the table
		}{
			{"projects list", "", []string{"PROJECT", "PERMISSIONS", "prj_1", "starport:read"}},
			{"installations list --project prj_1", "/prj_1/installations", []string{"SLUG", "STATE", "DATABASE", id, "web", "Web", "running"}},
			{"installations get --project prj_1 " + id, one, []string{"Slug:", "Desired state:", "Active revision:", revision, "admin", "Database", "20 GiB"}},
			{"installations status --project prj_1 " + id, one + "/status", []string{"Observed generation:", "running", "Database", "RETAINED DRIVES", "ver_1"}},
			{"revisions list --project prj_1 " + id, one + "/revisions", []string{"REVISION", "COMPONENTS", revision, "web"}},
			{"revisions get --project prj_1 " + id + " " + revision, one + "/revisions/" + revision, []string{revision, "Components", "worker", "web@" + digest("a"), "64 MiB"}},
			{"operations list --project prj_1 " + id, one + "/operations", []string{"OPERATION", operation, "rollout", "deploy", "db backup", "run one shot job", "succeeded"}},
			{"operations get --project prj_1 " + id + " " + operation, one + "/operations/" + operation, []string{"Operation:", "rollout", "Target revision:", revision}},
			{"database backups --project prj_1 " + id, one + "/database/backups", []string{"SIZE", backup, "completed", "17"}},
			{"jobs list --project prj_1 " + id, one + "/jobs", []string{"EXIT CODE", run, "bootstrap", "succeeded", "failed"}},
			{"jobs get --project prj_1 " + id + " " + run, one + "/jobs/" + run, []string{"Purpose:", "ad hoc bootstrap", "Exit code:", "failed", "Error:", "repo_migrate@" + digest("d")}},
		} {
			args := strings.Fields(c.command)
			for name, who := range map[string]shell{"token": ann, "certificate": builder} {
				text, _ := who.ok(args...)
				for _, w := range c.want {
					if !strings.Contains(text, w) {
						t.Errorf("%s by %s: want %q in\n%s", c.command, name, w, text)
					}
				}
				if strings.Contains(text, "hunter2") || strings.HasPrefix(text, "{") {
					t.Errorf("%s by %s printed\n%s", c.command, name, text)
				}
				raw, notes := who.ok(append(args, "--json")...)
				want := s.wire(c.path) + "\n"
				if c.path == "" && name == "certificate" {
					want = strings.Replace(want, "user:ann", "mtls:builder", 1)
				}
				if raw != want || notes != "" {
					t.Errorf("%s --json by %s: got %q and %q, want %q", c.command, name, raw, notes, want)
				}
			}
		}
		if _, notes := builder.ok("projects", "list"); !strings.Contains(notes, "mtls:builder") {
			t.Errorf("it doesn't say who asks: %q", notes)
		}
	})
}

// TestCLIPagesThroughLists follows the tokens that the tables name.
func TestCLIPagesThroughLists(t *testing.T) {
	each(t, func(t *testing.T, path string) {
		s := serveWorld(t, path)
		ann, id := s.bearer("ann"), string(s.id)
		for _, list := range []string{"revisions list", "operations list", "database backups", "jobs list"} {
			args := append(strings.Fields(list), "--project", "prj_1", id)
			all, notes := ann.ok(args...)
			if strings.Contains(notes, "--page-token") {
				t.Errorf("%s: there is more than one page: %s", list, notes)
			}
			var got []string
			for next := []string(nil); ; {
				out, notes := ann.ok(slices.Concat(args, []string{"--page-size", "1"}, next)...)
				lines := strings.Split(strings.TrimSpace(out), "\n")
				if len(lines) != 2 {
					t.Fatalf("%s: a page of 1 is\n%s", list, out)
				}
				got = append(got, strings.Join(strings.Fields(lines[1]), " "))
				_, token, more := strings.Cut(strings.TrimSpace(notes), "--page-token ")
				if !more {
					break
				}
				if len(got) > 20 {
					t.Fatalf("%s doesn't end", list)
				}
				next = []string{"--page-token", token}
			}
			var want []string
			for _, line := range strings.Split(strings.TrimSpace(all), "\n")[1:] {
				want = append(want, strings.Join(strings.Fields(line), " "))
			}
			if len(want) < 2 || !reflect.DeepEqual(got, want) {
				t.Errorf("%s: the pages have\n%q, want\n%q", list, got, want)
			}
		}
		installations := []string{"installations", "list", "--project", "prj_1"}
		ann.refused(append(installations, "--page-size", "-1"), "INVALID_ARGUMENT", "HTTP 400", "page_size")
		ann.refused(append(installations, "--page-token", "nonsense"), "INVALID_ARGUMENT", "page_token")

		// One that was uninstalled is only shown on request, and is then a page of its own.
		_, err := s.submit("user:admin", domain.Change{Kind: domain.OperationUninstall})
		must(t, err)
		s.components()
		s.pass()
		s.components()
		if out, notes := ann.ok(installations...); out != "" || !strings.Contains(notes, "No installations.") {
			t.Errorf("got %q, %q", out, notes)
		}
		s.enroll(2, "prj_1")
		_, err = s.submit("user:admin", domain.Change{Kind: domain.OperationDeploy, ProjectID: "prj_1"})
		must(t, err)
		first, notes := ann.ok(append(installations, "--include-uninstalled", "--page-size", "1")...)
		_, token, _ := strings.Cut(strings.TrimSpace(notes), "--page-token ")
		second, notes := ann.ok(append(installations, "--include-uninstalled", "--page-size", "1", "--page-token", token)...)
		if strings.Contains(first, id) == strings.Contains(second, id) || strings.Contains(notes, "--page-token") {
			t.Errorf("the pages are\n%s\n%s\n%s", first, second, notes)
		}
	})
}

// TestCLIExplainsRefusals has the errors of the API, and what never reaches it.
func TestCLIExplainsRefusals(t *testing.T) {
	each(t, func(t *testing.T, path string) {
		s := serveWorld(t, path)
		id := string(s.id)
		get := []string{"installations", "get", "--project", "prj_1", id}
		unauthenticated := []string{"UNAUTHENTICATED", "HTTP 401", "--token-file", "--client-cert"}
		notFound := []string{"NOT_FOUND", "HTTP 404", "starport projects list"}
		s.bearer("forged").refused(get, unauthenticated...)
		s.bearer("ann").as("--url", s.plain).refused(get, unauthenticated...)
		s.certificate("builder.people.example").refused(get, unauthenticated...)
		s.bearer("stranger").refused(get, notFound...)
		s.certificate("stranger.agents.example").refused(get, notFound...)
		ann := s.bearer("ann")
		for _, args := range [][]string{{"installations", "get", "spi_none"}, {"installations", "status", "spi_none"}, {"revisions", "list", "spi_none"},
			{"revisions", "get", id, "none"}, {"operations", "get", id, "none"}, {"jobs", "get", id, "none"}, {"database", "backups", "spi_none"}} {
			ann.refused(append(args, "--project", "prj_1"), notFound...)
			ann.refused(append(args, "--project", "prj_1", "--json"), notFound...)
		}
		s.authority.down = true
		ann.refused(get, "UNAVAILABLE", "HTTP 503")
		s.authority.down = false

		// These would name something else, or nothing.
		ann.refused([]string{"installations", "get", "--project", "prj_1", ".."}, "is not an ID")
		ann.refused([]string{"installations", "get", "--project", "", id}, "is not an ID")
		ann.refused([]string{"installations", "get", "--project", "prj_1", "../../x?y"}, notFound...)
		ann.refused([]string{"installations", "get", id}, `"project" not set`)
		ann.refused([]string{"installations", "get", "--project", "prj_1"}, "accepts 1 arg")
		ann.refused([]string{"installations", "purge"}, "unknown command")

		cert, key := pemFiles(t, s.ca.client("builder.agents.example"))
		for want, flags := range map[string][]string{
			"needed together":     {"--url", s.secure, "--client-cert", cert},
			"needs an https://":   {"--url", s.plain, "--client-cert", cert, "--client-key", key},
			"no PEM certificate":  {"--url", s.secure, "--ca-cert", file(t, "x")},
			"--token-file":        {"--url", s.plain, "--token-file", file(t, "\n")},
			"--url: want http://": {"--url", "starport.example"},
			"no answer from":      {"--url", s.secure, "--ca-cert", s.caFile},                        // no certificate
			"unknown authority":   {"--url", s.secure, "--client-cert", cert, "--client-key", key},   // not one of the system's
			"HTTP 404":            {"--url", s.plain + "/elsewhere", "--token-file", file(t, "ann")}, // not Starport's API
		} {
			ann.as(flags...).refused(get, want)
		}
	})
}

// TestCLIErrorsOfOthers are answers that Starport didn't give, or gives for a 403. No
// read of Starport answers 403 so far: it doesn't tell what the caller may not read.
func TestCLIErrorsOfOthers(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		status int
		body   string
		want   []string
	}{
		"forbidden":   {403, `{"code":"STARPORT_ERROR_CODE_PERMISSION_DENIED","message":"You or the installation may not do this."}`, []string{"PERMISSION_DENIED (HTTP 403): You or the installation may not do this.", "grant"}},
		"with field":  {400, `{"code":"STARPORT_ERROR_CODE_INVALID_ARGUMENT","message":"no","field":"page_size","new":1}`, []string{"page_size: no"}},
		"proxy":       {502, `<html>`, []string{"(HTTP 502): Bad Gateway"}},
		"redirect":    {302, ``, []string{"(HTTP 302)"}},
		"no JSON":     {200, `<html>`, []string{"isn't JSON"}},
		"other JSON":  {200, `{"installations":3}`, []string{"--json"}},
		"no messages": {200, `[]`, []string{"--json"}},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/stolen" {
				t.Errorf("%s: it followed a redirect", name)
			}
			w.Header().Set("Location", "/stolen")
			w.WriteHeader(c.status)
			_, _ = w.Write([]byte(c.body))
		}))
		shell{t, []string{"--url", server.URL, "--token-file", file(t, "ann")}}.refused([]string{"installations", "list", "--project", "p"}, c.want...)
		server.Close()
	}
}

// TestCLIReadsItsEnvironment runs the real process, which has an exit code. Flags win.
func TestCLIReadsItsEnvironment(t *testing.T) {
	each(t, func(t *testing.T, path string) {
		s := serveWorld(t, path)
		cert, key := pemFiles(t, s.ca.client("builder.agents.example"))
		byToken := []string{"STARPORT_URL=" + s.plain, "STARPORT_TOKEN_FILE=" + file(t, "ann")}
		byCertificate := []string{"STARPORT_URL=" + s.secure, "STARPORT_CA_CERT=" + s.caFile, "STARPORT_CLIENT_CERT=" + cert, "STARPORT_CLIENT_KEY=" + key}
		for _, c := range []struct {
			env, flags []string
			ok         bool
			want       string
		}{
			{byToken, nil, true, `"principal":"user:ann"`},
			{byCertificate, nil, true, `"principal":"mtls:builder"`},
			{byToken, []string{"--token-file", file(t, "bob")}, true, `"principal":"user:bob"`},
			{byToken, []string{"--token-file", file(t, "forged")}, false, "starport: UNAUTHENTICATED (HTTP 401)"},
		} {
			cmd := command(t, append([]string{"projects", "list", "--json"}, c.flags...)...)
			cmd.Env = append(cmd.Env, c.env...)
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err := cmd.Run()
			got := stdout.String()
			if !c.ok {
				got = stderr.String()
			}
			if (err == nil) != c.ok || !strings.Contains(got, c.want) || !c.ok && cmd.ProcessState.ExitCode() != 1 {
				t.Errorf("%v: %v, %q, %q", c, err, &stdout, &stderr)
			}
		}
	})
}
