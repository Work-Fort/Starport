// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Work-Fort/Starport/internal/domain"
)

const (
	releaseFile = `{"components":[{"name":"web","role":"COMPONENT_ROLE_WORKER","image":{"factory_repository_id":"web","digest":"sha256:DIGEST"},"resources":{"cores":1,"memory_mib":64}}]}`
	jobFile     = `{"name":"bootstrap","image":{"factory_repository_id":"repo_migrate","digest":"sha256:DIGEST"},"resources":{"cores":1,"memory_mib":512},"max_duration_sec":600,
		"secret_files":[{"filename":"db-password","ref_id":"sec_db","version":"ver_1","uid":1000}]}`
)

func releaseJSON(d string) string {
	return strings.Replace(releaseFile, "DIGEST", strings.Repeat(d, 64), 1)
}
func jobJSON() string { return strings.Replace(jobFile, "DIGEST", strings.Repeat("d", 64), 1) }

// writers are people and agents that may each do one thing on prj_1 and prj_3, and have
// the secret of the releases. All but the blind may read.
func (s *served) writers() {
	s.Helper()
	secrets := []domain.SecretGrant{{Principal: "user:admin", Ref: "sec_db"}}
	for name, p := range map[string]domain.Permission{"writer": domain.PermissionWrite, "boss": domain.PermissionAdmin, "jobber": domain.PermissionRunJob, "blind": domain.PermissionRunJob} {
		secrets = append(secrets, domain.SecretGrant{Principal: domain.Principal("user:" + name), Ref: "sec_db"}, domain.SecretGrant{Principal: domain.Principal("mtls:" + name), Ref: "sec_db"})
		for _, project := range []string{"prj_1", "prj_3"} {
			s.allow(domain.Grant{Principal: domain.Principal("user:" + name), ProjectID: project, Permission: p},
				domain.Grant{Principal: domain.Principal("mtls:" + name), ProjectID: project, Permission: p})
		}
	}
	s.allow(domain.Grant{Principal: "user:jobber", ProjectID: "prj_1", Permission: domain.PermissionRead},
		domain.Grant{Principal: "mtls:jobber", ProjectID: "prj_1", Permission: domain.PermissionRead})
	must(s.T, s.store.ApplyOperator(s.Context(), domain.Operator{SecretGrants: secrets}))
}

// settled has everything done that is under way.
func (s *served) settled() {
	s.Helper()
	for range 12 {
		tasks, err := s.store.OpenTasks(s.Context(), 9)
		must(s.T, err)
		ops, err := s.store.OpenOperations(s.Context(), 9)
		must(s.T, err)
		if len(tasks)+len(ops) == 0 {
			s.pass() // ends an uninstall
			s.components()
			return
		}
		s.pass()
		for name, vm := range s.nexus.vms {
			if strings.HasPrefix(name, "sp-job") && vm.state == "running" {
				s.nexus.end(vm, obj{"exit_reason": "exited", "last_exit_code": 0})
			}
		}
		s.components()
	}
	s.Fatal("it doesn't end")
}

func (s *served) operations() int {
	s.Helper()
	var out obj
	must(s.T, json.Unmarshal([]byte(s.wire("/prj_1/installations/"+string(s.id)+"/operations?page_size=200")), &out))
	return len(out["operations"].([]any))
}

// mutation is a command that changes the installation of a served.
type mutation struct {
	command string
	flags   []string
	kind    string // of the operation
	needs   domain.Permission
}

// mutations are all commands that change something but create, in an order that works.
func (s *served) mutations() []mutation {
	s.Helper()
	one := "/prj_1/installations/" + string(s.id)
	// Nothing deploys components here, which would pin the image that a rollback needs.
	must(s.T, s.store.SavePin(s.Context(), domain.Pin{InstallationID: s.id, Subject: domain.SubjectComponent, Name: "web", Purpose: domain.PinDeployed,
		Image: domain.ImageRef{Repository: "web", Digest: digest("a")}, Revision: 1}))
	revision, backup := s.first(one+"/revisions", "revisions", "revision_id"), s.first(one+"/database/backups", "backups", "backup_id")
	return []mutation{
		{"installations stop", nil, "stop", domain.PermissionWrite},
		{"installations start", nil, "start", domain.PermissionWrite},
		{"revisions rollout", []string{"--file", file(s.T, releaseJSON("a"))}, "rollout", domain.PermissionWrite},
		{"revisions rollback", []string{"--revision", revision}, "rollback", domain.PermissionWrite},
		{"database backup", nil, "db backup", domain.PermissionWrite},
		{"jobs run", []string{"--purpose", "ad_hoc_bootstrap", "--file", file(s.T, jobJSON())}, "run one shot job", domain.PermissionRunJob},
		{"database restore", []string{"--backup", backup, "--target-name", "again", "--target-storage-gib", "20"}, "db restore", domain.PermissionAdmin},
		{"database rotate-credentials", []string{"--credential-version", "ver_2"}, "db rotate credentials", domain.PermissionAdmin},
		{"installations uninstall", []string{"--confirm", "web"}, "uninstall", domain.PermissionAdmin},
	}
}

func (m mutation) args(id string, more ...string) []string {
	return slices.Concat(strings.Fields(m.command), []string{"--project", "prj_1", id}, m.flags, more)
}

func (s *served) at() []string {
	return []string{"--expected-generation", strconv.FormatInt(s.generation(), 10)}
}

// TestCLIWritesNeedTheirPermission runs every change as everyone, over both listeners,
// and has those that are allowed done.
func TestCLIWritesNeedTheirPermission(t *testing.T) {
	each(t, func(t *testing.T, path string) {
		s := serveWorld(t, path)
		s.writers()
		s.settled()
		id := string(s.id)
		who := map[domain.Permission][]shell{
			domain.PermissionRead:   {s.bearer("ann"), s.certificate("builder.agents.example")},
			domain.PermissionWrite:  {s.bearer("writer"), s.certificate("writer.agents.example")},
			domain.PermissionAdmin:  {s.bearer("boss"), s.certificate("boss.agents.example")},
			domain.PermissionRunJob: {s.bearer("jobber"), s.certificate("jobber.agents.example")},
		}
		for n, m := range s.mutations() {
			before := s.operations()
			for has, callers := range who {
				if has.Includes(m.needs) {
					continue
				}
				for _, caller := range callers {
					caller.refused(m.args(id, s.at()...), "PERMISSION_DENIED", "HTTP 403", "grant")
					caller.refused(m.args(id), "PERMISSION_DENIED", "HTTP 403", "grant")
				}
			}
			s.bearer("blind").refused(m.args(id, s.at()...), "NOT_FOUND", "HTTP 404")
			s.bearer("stranger").refused(m.args(id), "NOT_FOUND")
			s.bearer("forged").refused(m.args(id), "UNAUTHENTICATED")
			if after := s.operations(); after != before {
				t.Fatalf("%s: refusals made %d operations", m.command, after-before)
			}
			// The least that is allowed is enough. Each listener gets its turn.
			out, notes := who[m.needs][n%2].ok(m.args(id, s.at()...)...)
			if !regexp.MustCompile(`Operation: +`+m.kind+"\n").MatchString(out) || !strings.Contains(notes, "starport operations get --project prj_1 "+id+" spo_") {
				t.Errorf("%s printed\n%s\n%s", m.command, out, notes)
			}
			if after := s.operations(); after != before+1 {
				t.Errorf("%s made %d operations", m.command, after-before)
			}
			s.settled()
		}
		if out, _ := s.bearer("ann").ok("installations", "list", "--project", "prj_1", "--include-uninstalled"); !strings.Contains(out, "uninstalled") {
			t.Errorf("it is still there:\n%s", out)
		}
	})
}

// TestCLIWritesFindTheGeneration leaves the flags out, and reads the JSON.
func TestCLIWritesFindTheGeneration(t *testing.T) {
	each(t, func(t *testing.T, path string) {
		s := serveWorld(t, path)
		s.writers()
		s.settled()
		id := string(s.id)
		for _, m := range s.mutations() {
			caller := s.bearer("boss")
			if m.needs == domain.PermissionRunJob {
				caller = s.bearer("jobber")
			}
			before := s.generation()
			out, notes := caller.ok(m.args(id, "--json")...)
			var o obj
			must(t, json.Unmarshal([]byte(out), &o))
			kind := "OPERATION_KIND_" + strings.ToUpper(strings.ReplaceAll(m.kind, " ", "_"))
			if o["kind"] != kind || o["installation_id"] != id || notes != "" {
				t.Errorf("%s printed %s, %s", m.command, out, notes)
			}
			if want := s.wire("/prj_1/installations/" + id + "/operations/" + o["operation_id"].(string)); want+"\n" != out {
				t.Errorf("%s printed %s, not %s", m.command, out, want)
			}
			if now := s.generation(); now < before || o["generation"] != strconv.FormatInt(now, 10) {
				t.Errorf("%s went from %d to %d: %s", m.command, before, now, out)
			}
			s.settled()
		}
	})
}

// TestCLIRefusesAStaleGeneration sends the generation before the present one, and nothing
// happens.
func TestCLIRefusesAStaleGeneration(t *testing.T) {
	each(t, func(t *testing.T, path string) {
		s := serveWorld(t, path)
		s.writers()
		s.settled()
		id, now, before := string(s.id), s.generation(), s.operations()
		for _, m := range s.mutations() {
			caller := s.bearer("boss")
			if m.needs == domain.PermissionRunJob {
				caller = s.bearer("jobber")
			}
			for _, args := range [][]string{m.args(id), m.args(id, "--json")} {
				caller.refused(append(args, "--expected-generation", strconv.FormatInt(now-1, 10)), "STALE_GENERATION", "HTTP 409", "at generation "+strconv.FormatInt(now, 10))
			}
			caller.refused(m.args(id, "--expected-generation", "0"), "INVALID_ARGUMENT", "expected_generation")
		}
		if s.operations() != before || s.generation() != now {
			t.Error("something happened")
		}
	})
}

// TestCLIUninstallNeedsTheSlug: a wrong one never reaches the API.
func TestCLIUninstallNeedsTheSlug(t *testing.T) {
	each(t, func(t *testing.T, path string) {
		s := serveWorld(t, path)
		s.writers()
		s.settled()
		id, before := string(s.id), s.operations()
		boss := s.bearer("boss")
		args := []string{"installations", "uninstall", "--project", "prj_1", id}
		boss.refused(args, `"confirm" not set`)
		for _, wrong := range []string{"", "Web", "web ", id} {
			boss.refused(append(args, "--confirm", wrong), "--confirm", `"web"`, "Nothing was changed")
			boss.refused(slices.Concat(args, []string{"--confirm", wrong}, s.at()), "--confirm", `"web"`)
		}
		if s.operations() != before {
			t.Fatal("something happened")
		}
		boss.ok(append(args, "--confirm", "web")...)
		s.settled()
		boss.refused([]string{"installations", "start", "--project", "prj_1", id}, "INSTALLATION_UNINSTALLED", "HTTP 409")
	})
}

// TestCLICreatesFromAFile has a release alone and a whole request, from a file and from
// standard input.
func TestCLICreatesFromAFile(t *testing.T) {
	whole := `{"slug":"web","display_name":"Three","release":` + releaseJSON("a") + `}`
	for name, c := range map[string]struct {
		file  string
		flags []string
		stdin bool
		want  string
	}{
		"request":         {whole, nil, false, "Three"},
		"release":         {releaseJSON("a"), []string{"--slug", "web", "--name", "Four"}, true, "Four"},
		"flags are first": {strings.Replace(whole, `"web"`, `"wrong"`, 1), []string{"--slug", "web"}, true, "Three"},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, path string) {
				s := serveWorld(t, path)
				s.writers()
				s.enroll(3, "prj_3")
				args := append([]string{"installations", "create", "--project", "prj_3"}, c.flags...)
				content := file(t, c.file)
				s.bearer("jobber").refused(append(args, "--file", content), "NOT_FOUND")
				s.allow(domain.Grant{Principal: "user:ann", ProjectID: "prj_3", Permission: domain.PermissionRead})
				s.bearer("ann").refused(append(args, "--file", content), "PERMISSION_DENIED")
				writer := s.bearer("writer")
				var out string
				if c.stdin {
					var stdout bytes.Buffer
					root := rootCommand()
					root.SetArgs(slices.Concat(args, []string{"--file", "-"}, writer.flags))
					root.SetIn(strings.NewReader(c.file))
					root.SetOut(&stdout)
					root.SetErr(io.Discard)
					must(t, root.ExecuteContext(t.Context()))
					out = stdout.String()
				} else {
					out, _ = writer.ok(append(args, "--file", content)...)
				}
				if !strings.Contains(out, "deploy") {
					t.Errorf("it printed\n%s", out)
				}
				if list, _ := writer.ok("installations", "list", "--project", "prj_3"); !strings.Contains(list, "web") || !strings.Contains(list, c.want) {
					t.Errorf("there is\n%s", list)
				}
				writer.refused(append(args, "--file", content), "ALREADY_EXISTS", "HTTP 409")
			})
		})
	}
}

// TestCLIRefusesFilesItCannotRead: a typo must not be left out silently.
func TestCLIRefusesFilesItCannotRead(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { t.Errorf("it sent %s %s", r.Method, r.URL) }))
	defer server.Close()
	sh := shell{t, []string{"--url", server.URL, "--project", "p"}}
	for content, want := range map[string]string{"": "JSON", "[]": "JSON", "{": "JSON", `{"component":[]}`: "component", `{"release":{},"slugg":"x"}`: "slugg"} {
		sh.refused([]string{"installations", "create", "--file", file(t, content)}, "--file", want)
		sh.refused([]string{"revisions", "rollout", "i", "--file", file(t, content)}, "--file", want)
	}
	sh.refused([]string{"jobs", "run", "i", "--file", file(t, `{"job":{"nam":"x"}}`)}, "--file", "nam")
	sh.refused([]string{"jobs", "run", "i", "--file", file(t, jobJSON()), "--purpose", "fun"}, "--purpose", "ad_hoc_bootstrap")
	sh.refused([]string{"jobs", "run", "i", "--file", "/does/not/exist"}, "--file")
	sh.refused([]string{"installations", "stop", ".."}, "is not an ID")
	for _, c := range []struct{ command, flag string }{{"installations create", "file"}, {"revisions rollout i", "file"}, {"revisions rollback i", "revision"},
		{"database restore i --target-name x", "backup"}, {"database restore i --backup x", "target-name"}, {"database rotate-credentials i", "credential-version"}, {"jobs run i", "file"}} {
		sh.refused(strings.Fields(c.command), `"`+c.flag+`" not set`)
	}
}

// TestCLIWritesHappenOnce loses the answer of a change that Starport accepted. The error
// says how to repeat it, and that gives the same operation.
func TestCLIWritesHappenOnce(t *testing.T) {
	each(t, func(t *testing.T, path string) {
		s := serveWorld(t, path)
		s.writers()
		s.settled()
		to, err := url.Parse(s.plain)
		must(t, err)
		proxy := httputil.NewSingleHostReverseProxy(to)
		var keys []string
		lossy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				proxy.ServeHTTP(w, r)
				return
			}
			body, _ := io.ReadAll(r.Body)
			var in obj
			_ = json.Unmarshal(body, &in)
			key, _ := in["idempotency_key"].(string)
			keys = append(keys, key)
			r.Body = io.NopCloser(bytes.NewReader(body))
			proxy.ServeHTTP(httptest.NewRecorder(), r)
			w.WriteHeader(http.StatusBadGateway)
		}))
		defer lossy.Close()
		writer, before := s.bearer("writer"), s.operations()
		stop := []string{"installations", "stop", "--project", "prj_1", string(s.id)}
		_, _, err = s.shellAt(lossy.URL, "writer").run(stop...)
		if err == nil || s.operations() != before+1 {
			t.Fatalf("%v, and %d operations", err, s.operations()-before)
		}
		_, flags, _ := strings.Cut(err.Error(), "add ")
		if !strings.Contains(err.Error(), "may have been accepted") || len(strings.Fields(flags)) != 4 {
			t.Fatalf("it doesn't say how to repeat it: %v", err)
		}
		first, _ := writer.ok(append(stop, strings.Fields(flags)...)...)
		s.settled()
		second, _ := writer.ok(append(stop, strings.Fields(flags)...)...)
		id := regexp.MustCompile(`spo_\S+`)
		if s.operations() != before+1 || id.FindString(first) == "" || id.FindString(first) != id.FindString(second) {
			t.Errorf("it was repeated:\n%s\n%s", first, second)
		}
		// The key alone is another request, since the generation has moved on.
		writer.refused(append(stop, "--idempotency-key", keys[0]), "IDEMPOTENCY_CONFLICT", "--expected-generation")
		writer.refused(append(stop, "--idempotency-key", ""), "INVALID_ARGUMENT", "idempotency_key")

		_, _, _ = s.shellAt(lossy.URL, "writer").run("installations", "start", "--project", "prj_1", string(s.id))
		v4 := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
		if len(keys) != 2 || keys[0] == keys[1] || !v4.MatchString(keys[0]) || !v4.MatchString(keys[1]) {
			t.Errorf("the keys are %q", keys)
		}
		writer.refused([]string{"database", "backup", "--project", "prj_1", string(s.id)}, "OPERATION_IN_PROGRESS", "HTTP 409", "Wait for operation spo_")
	})
}

func (s *served) shellAt(url, who string) shell {
	s.Helper()
	return shell{s.T, []string{"--url", url, "--token-file", file(s.T, who)}}
}
