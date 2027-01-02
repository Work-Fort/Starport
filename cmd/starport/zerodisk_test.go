// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Work-Fort/Starport/internal/infra/sqlstore"
)

// largeLayer doesn't fit into what an import has in memory.
var largeLayer = strings.Repeat("0123456789abcdef", 9<<20/16)

// TestCloudModeZeroHostDisk runs the real daemon where it can't write a file: PostgreSQL is
// all that may keep anything on a host. On SQLite, only the directory of the database is
// writable. It signs callers in, reads advisories, and imports and deploys an app.
func TestCloudModeZeroHostDisk(t *testing.T) {
	eachImport(t, func(w *importWorld) {
		t := w.T // what it cleans up comes before the directory goes
		i := newImage("linux/amd64", "small layer", largeLayer)
		w.deliver("linux/amd64", i)
		w.advise(advisory("CVE-1", "wiki", obj{"affected_entry_digests": []string{digest("e")}}))
		public := httptest.NewTLSServer(http.HandlerFunc(w.servePublic))
		defer public.Close()
		w.edit(func() { w.sources = map[string]string{"cat_1": public.URL + "/catalog.json"} })
		roots := filepath.Join(w.dir, "roots.pem")
		must(t, os.WriteFile(roots, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: public.Certificate().Raw}), 0o600))

		// Everything that the daemon is told of is there, and read-only.
		env := []string{"STARPORT_TEST_MAIN=1", "SSL_CERT_FILE=" + roots}
		for _, name := range []string{"TMPDIR", "HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_RUNTIME_DIR"} {
			dir := filepath.Join(w.dir, strings.ToLower(name))
			must(t, os.Mkdir(dir, 0o700))
			env = append(env, name+"="+dir)
		}
		before := tree(t, w.dir)
		for name := range before {
			if info, err := os.Stat(name); err == nil && info.IsDir() {
				must(t, os.Chmod(name, 0o555))
				t.Cleanup(func() { _ = os.Chmod(name, 0o700) }) // else it can't be removed
			}
		}

		limit := ":"
		if sqlstore.IsPostgres(w.db) {
			// The mode of a directory doesn't stop root, and names only the places that
			// we know of. With this, writing even one byte to any file fails.
			limit = "ulimit -f 0"
		}
		url, token := issuer(t, "ann")
		extraURL, extraToken := issuer(t, "ann")
		extra, err := json.Marshal([]obj{{"issuer": extraURL, "jwks_url": extraURL, "audiences": []string{"starport"}, "namespace": "testers"}})
		must(t, err)
		host, port := freeAddr(t)
		self, err := os.Executable()
		must(t, err)
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", limit+` && exec "$0" "$@"`, self, "daemon", "--bind", host, "--port", port,
			"--db", w.db, "--secrets-dir", w.dir, "--oidc-issuer", url, "--oidc-jwks-url", url, "--oidc-audience", "starport", "--oidc-extra-issuers", string(extra))
		cmd.Env, cmd.Dir, cmd.Stderr = append(os.Environ(), env...), w.dir, t.Output()
		must(t, w.store.Close()) // only the daemon has it
		must(t, cmd.Start())
		ended := make(chan error, 1)
		go func() { ended <- cmd.Wait() }()

		api := func(want int, token, method, path string, body any) (out obj) {
			t.Helper()
			raw, err := json.Marshal(body)
			must(t, err)
			r, err := http.NewRequestWithContext(ctx, method, "http://"+net.JoinHostPort(host, port)+path, bytes.NewReader(raw))
			must(t, err)
			r.Header.Set("Authorization", "Bearer "+token)
			res, err := http.DefaultClient.Do(r)
			must(t, err)
			defer res.Body.Close() //nolint:errcheck // only read
			must(t, json.NewDecoder(res.Body).Decode(&out))
			if res.StatusCode != want {
				t.Fatalf("%s %s: got %d %v, want %d", method, path, res.StatusCode, out, want)
			}
			return out
		}
		until := func(what string, done func() bool) {
			t.Helper()
			for !done() {
				select {
				case err := <-ended:
					t.Fatalf("the daemon ended before %s: %v", what, err)
				case <-ctx.Done():
					t.Fatalf("no %s", what)
				case <-time.After(50 * time.Millisecond):
				}
			}
		}
		until("health", func() bool { return status("http://"+net.JoinHostPort(host, port)+"/v1/health") == 200 })

		const projects, installations = "/api/v1/projects", "/api/v1/projects/prj_a/installations"
		for _, token := range []string{token, extraToken} {
			until("sign-in", func() bool { // it gets the keys of the issuer meanwhile
				r, err := http.NewRequestWithContext(ctx, "GET", "http://"+net.JoinHostPort(host, port)+projects, nil)
				must(t, err)
				r.Header.Set("Authorization", "Bearer "+token)
				res, err := http.DefaultClient.Do(r)
				must(t, err)
				return res.Body.Close() == nil && res.StatusCode == 200
			})
		}
		if out := api(200, extraToken, "GET", projects, nil); out["principal"] != "oidc:testers:ann" || strings.Contains(fmt.Sprint(out), "prj_a") {
			t.Errorf("the projects of the extra issuer's caller are %v", out)
		}
		api(401, token+"x", "GET", projects, nil)
		if out := api(200, token, "GET", projects, nil); !strings.Contains(fmt.Sprint(out), "prj_a") {
			t.Errorf("the projects are %v", out)
		}
		body := createBody("k", releaseOf(i))
		body["artifact_imports"] = []obj{intent("web", i)}
		op := api(202, token, "POST", installations, body)
		at := installations + "/" + op["installation_id"].(string)
		until("deployment", func() bool {
			out := api(200, token, "GET", at+"/operations/"+op["operation_id"].(string), nil)
			if out["state"] == "OPERATION_STATE_FAILED" {
				t.Fatalf("it failed: %v", out)
			}
			return out["state"] == "OPERATION_STATE_SUCCEEDED"
		})
		until("advisories", func() bool {
			return strings.Contains(fmt.Sprint(api(200, token, "GET", at+"/advisories", nil)["advisories"]), "CVE-1")
		})
		if out := api(200, token, "GET", installations, nil); !strings.Contains(fmt.Sprint(out), op["installation_id"].(string)) {
			t.Errorf("the installations are %v", out)
		}
		w.edit(func() {
			if w.blobs["web@"+digestOf(largeLayer)] != largeLayer || w.blobs["web@"+i.digest()] != i.manifest {
				t.Error("Factory doesn't have the image")
			}
		})
		if len(w.nexus.running(t)) != 1 {
			t.Error("the app doesn't run")
		}

		must(t, cmd.Process.Signal(syscall.SIGTERM))
		select {
		case err := <-ended:
			must(t, err)
		case <-time.After(15 * time.Second):
			t.Fatal("the daemon doesn't stop")
		}
		if after := tree(t, w.dir); fmt.Sprint(after) != fmt.Sprint(before) {
			t.Errorf("the files were\n%v\nand are\n%v", before, after)
		}
		w.open()
	})
}

// tree returns the size of every file below dir, and -1 for directories.
func tree(t *testing.T, dir string) map[string]int64 {
	t.Helper()
	out := map[string]int64{}
	must(t, filepath.WalkDir(dir, func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if out[name] = -1; err == nil && !d.IsDir() {
			out[name] = info.Size()
		}
		return err
	}))
	return out
}

// servePublic has one server for the hosts of the catalog and the objects.
func (w *importWorld) servePublic(rw http.ResponseWriter, r *http.Request) {
	host := "https://apps.example"
	if strings.HasPrefix(r.URL.Path, "/v1/") {
		host = strings.TrimSuffix(objectsURL, "/v1")
	}
	to, err := http.NewRequestWithContext(r.Context(), r.Method, host+r.URL.Path, nil)
	if err != nil {
		w.Error(err)
		return
	}
	to.Header = r.Header
	res, err := w.RoundTrip(to)
	if err != nil {
		return
	}
	raw, _ := io.ReadAll(res.Body)
	rw.Header().Set("ETag", res.Header.Get("ETag"))
	rw.WriteHeader(res.StatusCode)
	_, _ = rw.Write(bytes.ReplaceAll(raw, []byte(objectsURL), []byte("https://"+r.Host+"/v1")))
}

// TestLargeLayersAreStreamed: what doesn't fit into memory is only checked on its way, so
// other blobs may be in Factory by then, but nothing that is wrong and no manifest.
func TestLargeLayersAreStreamed(t *testing.T) {
	t.Parallel()
	first, second := newImage("linux/amd64", "good"), newImage("linux/amd64", "one", largeLayer)
	large := objectURL(objectsURL, "blobs", digestOf(largeLayer))
	for name, c := range map[string]struct {
		content string // instead of the large layer
		broken  bool
	}{
		"whole":       {content: largeLayer},
		"other bytes": {content: largeLayer[:len(largeLayer)-1] + "!"},
		"too long":    {content: largeLayer + "!"},
		"too short":   {content: largeLayer[1:]},
		"unavailable": {content: largeLayer, broken: true},
	} {
		t.Run(name, func(t *testing.T) {
			eachImport(t, func(w *importWorld) {
				t := w.T
				w.deliver("linux/amd64", first, second)
				w.edit(func() {
					w.public[large] = c.content
					if c.broken {
						w.broken = large
					}
				})
				r := releaseOf(first)
				api := backend("api", "a")
				api["image"].(obj)["digest"] = second.digest()
				r["components"] = append(r["components"].([]obj), api)
				body := createBody("k", r)
				body["artifact_imports"] = []obj{intent("web", first), intent("api", second)}
				op := w.api(202, "ann", "POST", "prj_a/installations", body)
				w.made()
				_ = w.Pass(t.Context())
				w.imports.Wait()
				if c.content != largeLayer || c.broken {
					_ = w.settle()
					if c.broken {
						w.expectState(op, "BLOCKED", "STARPORT_ERROR_CODE_UNAVAILABLE", "")
					} else {
						w.expectState(op, "FAILED", invalidArgument, "artifact_imports[1].platform_manifest_digest")
					}
					calls := w.made()
					if slices.ContainsFunc(calls, func(c string) bool {
						return strings.HasPrefix(c, "upload manifest") || strings.HasPrefix(c, "pin") || c == "upload blob api "+digestOf(largeLayer)
					}) {
						t.Errorf("it did %v", calls)
					}
					if running := w.nexus.running(t); len(running) > 0 {
						t.Errorf("%v runs", running)
					}
					if !c.broken {
						return
					}
					w.edit(func() { w.broken = "" })
				}
				must(t, w.settle())
				w.expectState(op, "SUCCEEDED", "", "")
				var moves []string
				for _, call := range w.made() {
					if strings.HasPrefix(call, "upload") || call == "GET "+large {
						moves = append(moves, call)
					}
				}
				want := []string{"GET " + large, "upload blob api " + digestOf(largeLayer), "upload manifest web " + first.digest(), "upload manifest api " + second.digest()}
				if !c.broken { // else Factory has the small ones from before
					want = append([]string{"upload blob web " + digestOf(first.config), "upload blob web " + digestOf("good"),
						"upload blob api " + digestOf(second.config), "upload blob api " + digestOf("one")}, want...)
				}
				if !slices.Equal(moves, want) {
					t.Errorf("it did\n%s\nwant\n%s", strings.Join(moves, "\n"), strings.Join(want, "\n"))
				}
			})
		})
	}
}
