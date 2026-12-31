// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Work-Fort/Starport/internal/infra/enginetest"
)

// fort is a Starport and a Pylon as the command line reaches them, and a public catalog.
type fort struct {
	*importWorld
	flags   []string // the address of Starport comes first
	catalog string   // address
}

func (f *fort) as(who string) shell {
	f.Helper()
	return shell{f.T, append(slices.Clone(f.flags), "--token-file", file(f.T, who))}
}

// reader is for the commands that only read catalogs, and don't call Starport.
func (f *fort) reader() shell {
	f.Helper()
	return shell{f.T, append(slices.Clone(f.flags[2:]), "--token-file", file(f.T, "ann"))}
}

// eachFort runs test on an Embedded Fort, which has a container engine and plain HTTP on
// the same host, and on a Connected Fort, which has Nexus and one HTTPS address with a
// certificate of its own authority.
func eachFort(t *testing.T, test func(f *fort)) {
	with := func(w *importWorld, connect func(f *fort, pylon http.Handler) []string) {
		f := &fort{importWorld: w}
		public := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/catalog.json" || r.Header.Get("Authorization") != "" {
				w.Errorf("the command asked the catalog for %s, with the headers %v", r.URL, r.Header)
			}
			w.mu.Lock()
			defer w.mu.Unlock()
			_, _ = io.WriteString(rw, w.public[f.catalog])
		}))
		defer public.Close()
		f.catalog = public.URL + "/catalog.json"
		w.sources = map[string]string{"cat_1": f.catalog}
		f.flags = connect(f, http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
				rw.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.servePylon(rw, r)
		}))
		test(f)
	}
	starport := func(w *importWorld) http.Handler {
		return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) { w.handler.ServeHTTP(rw, r) })
	}
	t.Run("embedded", func(t *testing.T) {
		t.Parallel()
		eachEngine(t, func(s *service, _ *enginetest.Engine) {
			importing(s, func(w *importWorld) {
				with(w, func(_ *fort, pylon http.Handler) []string {
					a, b := httptest.NewServer(starport(w)), httptest.NewServer(pylon)
					w.Cleanup(a.Close)
					w.Cleanup(b.Close)
					return []string{"--url", a.URL, "--pylon-url", b.URL}
				})
			})
		})
	})
	t.Run("connected", func(t *testing.T) {
		eachImport(t, func(w *importWorld) {
			with(w, func(_ *fort, pylon http.Handler) []string {
				mux := http.NewServeMux()
				mux.Handle("/starport/", http.StripPrefix("/starport", starport(w)))
				mux.Handle("/", pylon)
				a := httptest.NewTLSServer(mux)
				w.Cleanup(a.Close)
				ca := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: a.Certificate().Raw}))
				return []string{"--url", a.URL + "/starport", "--pylon-url", a.URL, "--ca-cert", file(w.T, ca)}
			})
		})
	})
}

// wikiApp is an entry with a variable of each kind that can be installed.
func wikiApp(more obj) obj {
	app := obj{"id": "org-wiki", "name": "wiki", "label": "Wiki", "version": "1.2.0", "tagline": "Pages for teams", "description": "Write together.",
		"category": "productivity", "author": obj{"name": "Org"}, "license": "Apache-2.0", "tags": []string{"notes"}, "entry_digest": digest("e"),
		"container": obj{"image": "registry.example/org/wiki:1.2.0", "platforms": []string{"linux/amd64", "linux/arm64"}, "port": 8080, "health_path": "/ready",
			"env": []obj{{"name": "TITLE", "default": "Our wiki"}, {"name": "ISSUER", "required": true, "default": "${WORKFORT_OIDC_ISSUER}"},
				{"name": "SIGNING_KEY", "required": true, "secret": true, "generate": "random32"}}}}
	for k, v := range more {
		app[k] = v
	}
	return app
}

// publish has the catalog deliver the app with an image for each of two platforms.
func (f *fort) publish(app obj, amd64, arm64 image) {
	f.deliver("linux/amd64", amd64)
	f.edit(func() {
		var platforms []obj
		for platform, i := range map[string]image{"linux/amd64": amd64, "linux/arm64": arm64} {
			platforms = append(platforms, obj{"platform": platform, "platform_manifest_digest": i.digest(), "manifest_size_bytes": len(i.manifest),
				"manifest_media_type": "application/vnd.oci.image.manifest.v1+json", "config_digest": digestOf(i.config), "config_size_bytes": len(i.config)})
		}
		app["release_artifacts"] = obj{"release_id": "rel_1", "artifact_base_url": objectsURL, "source_index_digest": digest("9"), "platforms": platforms}
		raw, err := json.Marshal(obj{"schema_version": 1, "apps": []obj{{"id": "other", "name": "other", "label": "Other", "tagline": "Something else"}, app}})
		must(f.T, err)
		f.public[f.catalog] = string(raw)
	})
}

// installWiki is a command that has all that wikiApp needs.
func installWiki(more ...string) []string {
	return append([]string{"install", "org-wiki", "--project", "prj_a", "--image-repo", "web", "--platform", "linux/amd64", "--env", "ISSUER=https://id.example",
		"--secret-file", "filename=key,ref_id=sec_tls,version=v1,uid=1000,mode=0440,for=SIGNING_KEY"}, more...)
}

func (f *fort) installations() []any {
	f.Helper()
	list, _ := f.api(200, "ann", "GET", "prj_a/installations", nil)["installations"].([]any)
	return list
}

func (f *fort) operations(id string) []any {
	f.Helper()
	list, _ := f.api(200, "ann", "GET", "prj_a/installations/"+id+"/operations", nil)["operations"].([]any)
	return list
}

// nothing expects that no request changed anything, and that no image was touched.
func (f *fort) nothing(when string) {
	f.Helper()
	if list, calls := f.installations(), f.made(); len(list) > 0 || len(calls) > 0 {
		f.Errorf("%s: there are %v, and it did %v", when, list, calls)
	}
}

// meanwhile runs a command while Starport does its work.
func (f *fort) meanwhile(sh shell, args ...string) (out, notes string, err error) {
	f.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		out, notes, err = sh.run(args...)
	}()
	for {
		select {
		case <-done:
			return out, notes, err
		default:
			_ = f.settle()
		}
	}
}

func TestCLICatalogSearchAndShow(t *testing.T) {
	t.Parallel()
	eachFort(t, func(f *fort) {
		amd64, arm64 := newImage("linux/amd64", "a"), newImage("linux/arm64", "b")
		f.publish(wikiApp(nil), amd64, arm64)
		ann := f.reader()
		for query, want := range map[string]bool{"wiki": true, "TEAMS pages": true, "notes": true, "wiki nothing": false, "": true} {
			out, notes := ann.ok("catalog", "search", query)
			if strings.Contains(out, "org-wiki") != want || strings.Contains(notes, "No apps") == want {
				f.Errorf("%q finds\n%s%s", query, out, notes)
			}
		}
		out, _ := ann.ok("catalog", "search", "wiki", "--json")
		var found struct {
			Apps []struct {
				Catalog string `json:"catalog_id"`
				App     obj    `json:"app"`
			} `json:"apps"`
		}
		must(f.T, json.Unmarshal([]byte(out), &found))
		if len(found.Apps) != 1 || found.Apps[0].Catalog != "cat_1" || found.Apps[0].App["entry_digest"] != digest("e") {
			f.Errorf("the JSON is %s", out)
		}
		out, _ = ann.ok("catalog", "search", "nothing", "--json")
		if strings.TrimSpace(out) != `{"apps":[]}` {
			f.Errorf("without a result the JSON is %s", out)
		}
		out, _ = ann.ok("catalog", "show", "org-wiki")
		for _, want := range []string{"1.2.0", "rel_1", digest("e"), amd64.digest(), arm64.digest(), "SIGNING_KEY", "${WORKFORT_OIDC_ISSUER}"} {
			if !strings.Contains(out, want) {
				f.Errorf("%s isn't in\n%s", want, out)
			}
		}
		ann.refused([]string{"catalog", "show", "gone"}, "gone", "catalog search")
		f.nothing("reading")
	})
}

func TestCLIInstallsFromACatalog(t *testing.T) {
	t.Parallel()
	eachFort(t, func(f *fort) {
		i := newImage("linux/amd64", "layer")
		f.publish(wikiApp(nil), i, newImage("linux/arm64", "b"))
		out, notes, err := f.meanwhile(f.as("ann"), installWiki("--display-name", "Our pages", "--wait", "--json")...)
		must(f.T, err)
		var got struct {
			Operation obj `json:"operation"`
			Status    obj `json:"status"`
		}
		must(f.T, json.Unmarshal([]byte(out), &got))
		id, _ := got.Status["installation_id"].(string)
		if got.Operation["state"] != "OPERATION_STATE_SUCCEEDED" || got.Status["lifecycle_state"] != "INSTALLATION_LIFECYCLE_STATE_RUNNING" {
			f.Errorf("it printed %s", out)
		}
		if want := "Accepted as operation " + got.Operation["operation_id"].(string) + " of installation " + id; !strings.Contains(notes, want) {
			f.Errorf("%q isn't in %q", want, notes)
		}
		// Starport copied the image, and the command only said which one.
		if calls := f.made(); !slices.Contains(calls, "upload manifest web "+i.digest()) {
			f.Errorf("it did %v", calls)
		}
		if name := f.installations()[0].(obj)["display_name"]; name != "Our pages" {
			f.Errorf("it is called %v", name)
		}
		revision := f.api(200, "ann", "GET", "prj_a/installations/"+id+"/revisions", nil)["revisions"].([]any)[0].(obj)
		c := revision["components"].([]any)[0].(obj)
		if env := c["env"].(obj); len(env) != 3 || env["TITLE"] != "Our wiki" || env["ISSUER"] != "https://id.example" || env["SIGNING_KEY_FILE"] != "/run/nexus/secrets/key" {
			f.Errorf("the variables are %v", env)
		}
		secret := c["secret_files"].([]any)[0].(obj)
		if secret["ref_id"] != "sec_tls" || secret["version"] != "v1" || secret["uid"] != 1000.0 || secret["mode"] != 288.0 {
			f.Errorf("the secret is %v", secret)
		}
		if c["image"].(obj)["digest"] != i.digest() || c["readiness"].(obj)["path"] != "/ready" || revision["catalog_source"].(obj)["entry_digest"] != digest("e") {
			f.Errorf("the revision is %v", revision)
		}
	})
}

// TestCLIInstallDoesNotClaimTooMuch: that Starport accepted it isn't that the app runs.
func TestCLIInstallDoesNotClaimTooMuch(t *testing.T) {
	t.Parallel()
	eachFort(t, func(f *fort) {
		f.publish(wikiApp(nil), newImage("linux/amd64", "a"), newImage("linux/arm64", "b"))
		ann := f.as("ann")
		out, notes := ann.ok(installWiki("--idempotency-key", "k")...)
		if all := strings.ToLower(out + notes); !strings.Contains(out, "spo_") || !strings.Contains(notes, "Accepted. To see how it goes: starport operations get") ||
			!strings.Contains(out, "pending") || strings.Contains(all, "ready") || strings.Contains(all, "installed") {
			f.Errorf("it printed\n%s%s", out, notes)
		}
		// Nothing works on it.
		ann.refused(installWiki("--idempotency-key", "k", "--wait", "--wait-timeout", "50ms"), "isn't ready", "pending", "goes on", "starport operations get --project prj_a spi_")
		if n := len(f.operations(path.Base(f.installations()[0].(obj)["installation_id"].(string)))); n != 1 {
			f.Errorf("there are %d operations", n)
		}
	})
}

func TestCLIInstallNeedsRightsAndAnEnrollment(t *testing.T) {
	t.Parallel()
	eachFort(t, func(f *fort) {
		f.publish(wikiApp(nil), newImage("linux/amd64", "a"), newImage("linux/arm64", "b"))
		f.as("rea").refused(installWiki(), "HTTP 403", "starport:write")
		f.as("bob").refused(installWiki(), "HTTP 404")
		ann := f.as("ann")
		ann.refused(installWiki("--slug", "second"), "HTTP 403", "no free enrollment for the slug second", "starport operator apply")
		ann.refused(installWiki("--image-repo", "locked"), "HTTP 403", "target_image_repo_id", "Ask an operator")
		ann.refused(installWiki("--secret-file", "filename=x,ref_id=sec_none,version=v1"), "HTTP 403", "ref_id")
		f.nothing("refusals")
		ann.ok(installWiki()...) // the enrollment is still free
	})
}

func TestCLIInstallOnlyFromApprovedCatalogs(t *testing.T) {
	t.Parallel()
	eachFort(t, func(f *fort) {
		f.publish(wikiApp(nil), newImage("linux/amd64", "a"), newImage("linux/arm64", "b"))
		ann := f.as("ann")
		f.edit(func() { f.sources = map[string]string{"cat_1": f.catalog, "cat_2": f.catalog} })
		ann.refused(installWiki(), "several catalogs", "cat_1", "cat_2", "--catalog-id")
		ann.refused(installWiki("--catalog-id", "cat_3"), "approves no catalog")
		f.edit(func() { f.sources = map[string]string{"cat_2": "https://elsewhere.example/catalog.json"} })
		f.reader().ok("catalog", "show", "org-wiki", "--catalog-url", f.catalog) // to look at
		ann.refused(installWiki("--catalog-url", f.catalog), "doesn't approve")
		f.edit(func() { f.sources = nil })
		ann.refused(installWiki(), "approves no catalog")
		f.edit(func() { f.pylon = 403 })
		ann.refused(installWiki(), "HTTP 403", "--pylon-url")
		f.edit(func() { f.pylon = 0 })
		// Starport checks it too, whatever the command is told.
		ann.flags = slices.Delete(ann.flags, 2, 4) // --pylon-url
		ann.refused(installWiki("--catalog-url", f.catalog), "--catalog-id")
		ann.refused(installWiki("--catalog-url", f.catalog, "--catalog-id", "cat_1"), "HTTP 403", "catalog_id")
		ann.refused(installWiki(), "which catalog?")
		f.nothing("refusals")
	})
}

func TestCLICatalogAllowsSelfHostedHttpWithWarningAndRejectsBadURLs(t *testing.T) {
	t.Parallel()
	var catalogCalls, pylonCalls atomic.Int32
	catalog := http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		catalogCalls.Add(1)
		_, _ = io.WriteString(rw, `{"schema_version": 1, "apps": [{"id": "org-wiki", "name": "wiki", "label": "Wiki"}]}`)
	})
	plain, encrypted := httptest.NewServer(catalog), httptest.NewTLSServer(catalog)
	defer plain.Close()
	defer encrypted.Close()
	var listed string // the address that Pylon has
	pylon := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		pylonCalls.Add(1)
		_ = json.NewEncoder(rw).Encode(obj{"catalog_sources": []obj{{"id": "cat_1", "name": "Ours", "url": listed}}})
	}))
	defer pylon.Close()
	sh, address := shell{t, nil}, plain.URL+"/catalog.json"
	warning := "Warning: reading catalog " + address + " without encryption. Use an https:// address if there is one.\n"
	reads := [][]string{{"catalog", "search", "wiki"}, {"catalog", "show", "org-wiki"}}
	install := []string{"install", "org-wiki", "--project", "prj_a"}

	listed = address
	for _, from := range [][]string{{"--catalog-url", address}, {"--pylon-url", pylon.URL}} {
		for _, read := range reads {
			out, notes := sh.ok(slices.Concat(read, from, []string{"--json"})...)
			if notes != warning || !strings.Contains(out, "org-wiki") || strings.Contains(out, "Warning") {
				t.Errorf("%v %v: got %q, and on stderr %q", read, from, out, notes)
			}
		}
		// This one lacks inputs, but it has read the catalog by then.
		if _, notes, err := sh.run(slices.Concat(install, from)...); err == nil || notes != warning {
			t.Errorf("install %v: got %v, and on stderr %q", from, err, notes)
		}
	}
	// The certificate isn't trusted, so this fails, but not for want of encryption.
	if _, notes, err := sh.run("catalog", "search", "--catalog-url", encrypted.URL+"/catalog.json"); err == nil || notes != "" {
		t.Errorf("HTTPS: got %v, and on stderr %q", err, notes)
	}

	host := strings.TrimPrefix(address, "http://")
	for _, bad := range []string{"ftp://" + host, "file:///catalog.json", host, "/catalog.json", "http://user:hunter2@" + host, "https://user:hunter2@" + host} {
		for _, command := range append(slices.Clone(reads), install) {
			catalogCalls.Store(0)
			pylonCalls.Store(0)
			refused := func(from []string, want string) {
				out, notes, err := sh.run(slices.Concat(command, from)...)
				if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "want http:// or https://") {
					t.Errorf("%v %v: got %v", command, from, err)
				} else if strings.Contains(out+notes+err.Error(), "hunter2") {
					t.Errorf("%v %v shows the password: %q %q %v", command, from, out, notes, err)
				}
			}
			refused([]string{"--catalog-url", bad, "--pylon-url", pylon.URL}, "--catalog-url")
			if n := pylonCalls.Load(); n != 0 {
				t.Errorf("%v %s: Pylon got %d requests", command, bad, n)
			}
			listed = bad
			refused([]string{"--pylon-url", pylon.URL}, "cat_1 in Pylon")
			if n := catalogCalls.Load(); n != 0 {
				t.Errorf("%v %s: the catalog got %d requests", command, bad, n)
			}
		}
	}
}

// TestCLIInstallPinsTheImage: another image under the same version is never run.
func TestCLIInstallPinsTheImage(t *testing.T) {
	t.Parallel()
	eachFort(t, func(f *fort) {
		seen, moved, arm64 := newImage("linux/amd64", "a"), newImage("linux/amd64", "moved"), newImage("linux/arm64", "b")
		f.publish(wikiApp(nil), seen, arm64)
		ann := f.as("ann")
		ann.refused(installWiki("--image-digest", arm64.digest()), "--image-digest", seen.digest())
		ann.refused(installWiki("--platform", "linux/riscv64"), "linux/amd64")
		f.nothing("refusals")

		ann.ok(installWiki("--image-digest", seen.digest(), "--idempotency-key", "k")...)
		f.publish(wikiApp(nil), moved, arm64) // before Starport gets to it
		ann.refused(installWiki("--image-digest", seen.digest()), "--image-digest", moved.digest())
		ann.refused(installWiki("--idempotency-key", "k"), "IDEMPOTENCY_CONFLICT")
		_ = f.settle()
		if calls := f.made(); changesFactory(calls) {
			f.Errorf("it did %v", calls)
		}
	})
}

// TestCLIInstallSaysWhyItFailed has the image changed while the command waits.
func TestCLIInstallSaysWhyItFailed(t *testing.T) {
	t.Parallel()
	eachFort(t, func(f *fort) {
		i := newImage("linux/amd64", "a")
		f.publish(wikiApp(nil), i, newImage("linux/arm64", "b"))
		f.edit(func() { f.public[objectURL(objectsURL, "blobs", digestOf("a"))] = "A" })
		out, _, err := f.meanwhile(f.as("ann"), installWiki("--wait")...)
		if err == nil || out != "" {
			f.Fatalf("it printed %q, %v", out, err)
		}
		for _, want := range []string{"operation spo_", "was accepted, but", "isn't ready", "INVALID_ARGUMENT", "platform_manifest_digest"} {
			if !strings.Contains(err.Error(), want) {
				f.Errorf("%q isn't in %v", want, err)
			}
		}
	})
}

func TestCLIInstallHappensOnce(t *testing.T) {
	t.Parallel()
	eachFort(t, func(f *fort) {
		f.publish(wikiApp(nil), newImage("linux/amd64", "a"), newImage("linux/arm64", "b"))
		ann := f.as("ann")
		id := func(out string) string {
			var o obj
			must(f.T, json.Unmarshal([]byte(out), &o))
			return o["operation_id"].(string)
		}
		first, _ := ann.ok(installWiki("--idempotency-key", "k", "--json")...)
		second, _ := ann.ok(installWiki("--idempotency-key", "k", "--json")...)
		must(f.T, f.settle())
		third, _ := ann.ok(installWiki("--idempotency-key", "k", "--json")...)
		if id(first) != id(second) || id(first) != id(third) {
			f.Errorf("the operations are %s, %s, %s", id(first), id(second), id(third))
		}
		ann.refused(installWiki("--idempotency-key", "k", "--memory-mib", "1024"), "IDEMPOTENCY_CONFLICT", "same flags")
		ann.refused(installWiki(), "ALREADY_EXISTS")
		if list := f.installations(); len(list) != 1 || len(f.operations(list[0].(obj)["installation_id"].(string))) != 1 {
			f.Errorf("there are %v", list)
		}
	})
}

// TestCLIInstallReadsTheEnvironment: a harness sets the addresses once for all commands.
func TestCLIInstallReadsTheEnvironment(t *testing.T) {
	catalog := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(rw, `{"schema_version":1,"apps":[{"id":"org-wiki","label":"Wiki"}]}`)
	}))
	defer catalog.Close()
	pylon := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer ann" {
			rw.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(rw).Encode(obj{"catalog_sources": []obj{{"id": "cat_1", "url": catalog.URL}}})
	}))
	defer pylon.Close()
	t.Setenv("STARPORT_PYLON_URL", pylon.URL)
	t.Setenv("STARPORT_TOKEN_FILE", file(t, "ann"))
	sh := shell{t, nil}
	if out, _ := sh.ok("catalog", "search"); !strings.Contains(out, "org-wiki") || !strings.Contains(out, "cat_1") {
		t.Errorf("it printed %s", out)
	}
	sh.refused([]string{"install", "org-wiki", "--project", "prj_1"}, "--image-repo is needed", "no image")
}
