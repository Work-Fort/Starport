// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Work-Fort/Starport/internal/domain"
)

const (
	catalogURL = "https://apps.example/catalog.json"
	objectsURL = "https://objects.example/v1"
)

func digestOf(raw string) string { return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(raw))) }

// importWorld is a service with a Pylon that approves catalogs, a Factory that takes
// pushes, and public storage. Nothing else can be reached for images: any other address,
// such as that of a publisher's registry, is an error.
type importWorld struct {
	*service
	mu       sync.Mutex
	sources  map[string]string // the URL of each approved catalog, by ID
	pylon    int               // status that Pylon answers with, if not 200
	asked    int               // how often Pylon was asked
	public   map[string]string // what is at each public URL
	blobs    map[string]string // "<repo>@<digest>", like factory.images
	writable map[string]bool   // by repository; those that aren't in here don't exist
	calls    []string          // everything that was downloaded, uploaded and pinned
	hold     chan struct{}     // blobs aren't delivered before it is closed
	requests []*http.Request   // as they reached the public
	broken   string            // the public URL that answers 503
}

func (w *importWorld) RoundTrip(r *http.Request) (*http.Response, error) {
	w.mu.Lock()
	address := r.URL.String()
	w.calls = append(w.calls, r.Method+" "+address)
	w.requests = append(w.requests, r)
	content, ok := w.public[address]
	hold, broken := w.hold, w.broken == address
	w.mu.Unlock()
	if r.Header.Get("Authorization") != "" {
		w.Errorf("%s gets a credential", address)
	}
	if hold != nil && strings.Contains(address, "/blobs/") {
		select {
		case <-hold:
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	}
	rec := httptest.NewRecorder()
	etag := `"` + digestOf(content) + `"`
	switch {
	case broken:
		rec.WriteHeader(http.StatusServiceUnavailable)
		return rec.Result(), nil
	case !ok:
		rec.WriteHeader(http.StatusNotFound)
	case r.Header.Get("If-None-Match") == etag:
		rec.WriteHeader(http.StatusNotModified)
		return rec.Result(), nil
	default:
		rec.Header().Set("ETag", etag)
	}
	_, _ = rec.WriteString(content)
	return rec.Result(), nil
}

func (w *importWorld) servePylon(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.asked++
	if r.Method+" "+r.URL.Path != "GET /api/catalog-sources" {
		w.Errorf("Starport called Pylon: %s %s", r.Method, r.URL.Path)
	}
	if w.pylon != 0 {
		rw.WriteHeader(w.pylon)
		return
	}
	list := []obj{}
	for id, at := range w.sources {
		list = append(list, obj{"id": id, "name": "Apps", "url": at})
	}
	_ = json.NewEncoder(rw).Encode(obj{"catalog_sources": list})
}

// serveFactory adds /v2/ to the fake Factory, as Factory v0.11.0 has it.
func (w *importWorld) serveFactory(rw http.ResponseWriter, r *http.Request) {
	who := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	raw, _ := io.ReadAll(r.Body)
	answer := func(status int, v any) {
		rw.WriteHeader(status)
		_ = json.NewEncoder(rw).Encode(v)
	}
	oci := func(status int, code string) {
		answer(status, obj{"errors": []obj{{"code": code, "message": "from factory"}}})
	}
	f := w.factory
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		rw.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	repo, control := strings.CutPrefix(r.URL.Path, "/api/v1/repositories/")
	path, registry := strings.CutPrefix(r.URL.Path, "/v2/")
	switch {
	case control && !strings.Contains(repo, "/"):
		if _, there := w.writable[repo]; !there || who != "push-a-token" {
			status, out := refused(404, "REPOSITORY_NOT_FOUND")
			answer(status, out)
			return
		}
		answer(200, obj{"image_repo_id": repo, "full_name": "apps/" + repo})
		return
	case path == "token":
		if who != "push-a-token" {
			answer(401, nil)
			return
		}
		answer(200, obj{"token": "for " + r.URL.Query().Get("scope")})
		return
	case !registry:
		var body obj
		_ = json.Unmarshal(raw, &body)
		status, out := f.handle(who, "", r, body)
		if status < 300 && r.Method != http.MethodGet && body["digest"] != nil {
			w.calls = append(w.calls, fmt.Sprintf("pin %s %s", strings.Split(repo, "/")[0], body["digest"]))
		}
		answer(status, out)
		return
	}
	parts := strings.Split(strings.TrimPrefix(path, "apps/"), "/")
	repo = parts[0]
	if who != "for repository:apps/"+repo+":pull,push" || !w.writable[repo] {
		oci(401, "UNAUTHORIZED")
		return
	}
	ref := parts[len(parts)-1]
	key := repo + "@" + ref
	switch what := r.Method + " " + strings.Join(parts[1:len(parts)-1], "/"); what {
	case "GET blobs/uploads":
		oci(404, "BLOB_UPLOAD_UNKNOWN")
	case "POST blobs/uploads":
		rw.Header().Set("Location", "/v2/apps/"+repo+"/blobs/uploads/up_1?state=x")
		rw.WriteHeader(202)
	case "PUT blobs/uploads":
		d := r.URL.Query().Get("digest")
		if d != digestOf(string(raw)) || r.URL.Query().Get("state") != "x" || ref != "up_1" {
			w.Errorf("a wrong upload: %s", r.URL)
			oci(400, "DIGEST_INVALID")
			return
		}
		w.calls = append(w.calls, "upload blob "+repo+" "+d)
		w.blobs[repo+"@"+d] = string(raw)
		rw.WriteHeader(201)
	case "HEAD blobs", "GET blobs", "GET manifests":
		content, ok := w.blobs[key]
		if !ok || what == "GET manifests" && !f.images[key] {
			oci(404, "BLOB_UNKNOWN")
			return
		}
		rw.Header().Set("Content-Length", fmt.Sprint(len(content)))
		_, _ = rw.Write([]byte(content))
	case "PUT manifests":
		var m ociManifest
		_ = json.Unmarshal(raw, &m)
		for _, d := range append(m.Layers, m.Config) {
			if _, ok := w.blobs[repo+"@"+d.Digest]; !ok {
				w.Errorf("the manifest was uploaded before %s", d.Digest)
				oci(404, "MANIFEST_BLOB_UNKNOWN")
				return
			}
		}
		if ref != digestOf(string(raw)) || r.Header.Get("Content-Type") != m.MediaType {
			w.Errorf("another manifest was uploaded: %s", raw)
		}
		w.calls = append(w.calls, "upload manifest "+repo+" "+ref)
		w.blobs[key], f.images[key] = string(raw), true
		rw.WriteHeader(201)
	default:
		w.Errorf("Starport called the registry: %s", what)
	}
}

type ociManifest struct {
	SchemaVersion int             `json:"schemaVersion"`
	MediaType     string          `json:"mediaType"`
	Config        ociDescriptor   `json:"config"`
	Layers        []ociDescriptor `json:"layers"`
}

type ociDescriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      int    `json:"size"`
}

func eachImport(t *testing.T, test func(w *importWorld)) {
	eachService(t, func(s *service) { importing(s, test) })
}

func importing(s *service, test func(w *importWorld)) {
	w := &importWorld{service: s, sources: map[string]string{"cat_1": catalogURL}, public: map[string]string{},
		blobs: map[string]string{}, writable: map[string]bool{"web": true, "api": true, "repo_web": true, "repo_api": true, "locked": false}}
	must(s.T, os.WriteFile(filepath.Join(s.dir, "credentials/push-a"), []byte("push-a-token"), 0o600))
	w.factory.grants["push-a-token"] = "none"
	pylon := httptest.NewServer(http.HandlerFunc(w.servePylon))
	factory := httptest.NewServer(http.HandlerFunc(w.serveFactory))
	defer pylon.Close()
	defer factory.Close()
	w.factory.url = factory.URL
	o := operator(w.factory, w.nexus)
	o.Settings.PylonURL = pylon.URL
	o.Enrollments[0].PushCredential = "push-a"
	must(s.T, s.store.ApplyOperator(s.Context(), o))
	s.catalogs = w
	w.restart()
	test(w)
	s.imports.Wait()
	if left, err := filepath.Glob(filepath.Join(s.dir, "starport-import-*")); err != nil || len(left) > 0 {
		w.Errorf("these are left: %v, %v", left, err)
	}
}

func (w *importWorld) edit(change func()) { w.mu.Lock(); defer w.mu.Unlock(); change() }

// made returns what was downloaded, uploaded and pinned since the last time.
func (w *importWorld) made() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := w.calls
	w.calls = nil
	return out
}

func changesFactory(calls []string) bool {
	return slices.ContainsFunc(calls, func(c string) bool { return strings.HasPrefix(c, "upload") || strings.HasPrefix(c, "pin") })
}

// image is one that the catalog delivers.
type image struct {
	manifest, config string
	layers           []string
}

func (i image) digest() string { return digestOf(i.manifest) }

func newImage(platform string, layers ...string) image {
	os, arch, _ := strings.Cut(platform, "/")
	i := image{config: fmt.Sprintf(`{"os":%q,"architecture":%q,"author":%q}`, os, arch, layers[0]), layers: layers}
	m := ociManifest{2, "application/vnd.oci.image.manifest.v1+json", ociDescriptor{"application/vnd.oci.image.config.v1+json", digestOf(i.config), len(i.config)}, nil}
	for _, l := range layers {
		m.Layers = append(m.Layers, ociDescriptor{"application/vnd.oci.image.layer.v1.tar", digestOf(l), len(l)})
	}
	raw, _ := json.MarshalIndent(m, "", "   ") // the bytes have to stay as they are
	i.manifest = string(raw)
	return i
}

func objectURL(base, kind, digest string) string {
	return base + "/" + kind + "/sha256/" + strings.TrimPrefix(digest, "sha256:")
}

func catalog(base, release, entryDigest string, platforms ...obj) string {
	raw, _ := json.Marshal(obj{"schema_version": 1, "updated_at": "2026-12-31T00:00:00Z", "apps": []obj{
		{"id": "other", "entry_digest": digest("0")},
		{"id": "wiki", "entry_digest": entryDigest, "release_artifacts": obj{"release_id": release, "artifact_base_url": base, "platforms": platforms}}}})
	return string(raw)
}

// deliver has the catalog publish the images, all for one platform.
func (w *importWorld) deliver(platform string, images ...image) {
	w.mu.Lock()
	defer w.mu.Unlock()
	var platforms []obj
	for _, i := range images {
		platforms = append(platforms, obj{"platform": platform, "platform_manifest_digest": i.digest(), "manifest_size_bytes": len(i.manifest),
			"manifest_media_type": "application/vnd.oci.image.manifest.v1+json", "config_digest": digestOf(i.config), "config_size_bytes": len(i.config)})
		w.public[objectURL(objectsURL, "manifests", i.digest())] = i.manifest
		for _, b := range append([]string{i.config}, i.layers...) {
			w.public[objectURL(objectsURL, "blobs", digestOf(b))] = b
		}
	}
	w.public[catalogURL] = catalog(objectsURL, "rel_1", digest("e"), platforms...)
}

func intent(repo string, i image) obj {
	return obj{"catalog_id": "cat_1", "entry_id": "wiki", "release_id": "rel_1", "entry_digest": digest("e"), "platform": "linux/amd64",
		"platform_manifest_digest": i.digest(), "target_image_repo_id": repo}
}

func releaseOf(i image) obj {
	c := web("a", "v1")
	c["image"].(obj)["digest"] = i.digest()
	return obj{"components": []obj{c}, "catalog_source": obj{"catalog_id": "cat_1", "entry_id": "wiki", "entry_version": "1", "entry_digest": digest("e")}}
}

// bothWays runs test for a create and for a rollout of a running installation. submit
// sends the request, with more or other members, and expects a status.
func bothWays(t *testing.T, test func(w *importWorld, submit func(status int, body obj) obj)) {
	t.Run("create", func(t *testing.T) {
		eachImport(t, func(w *importWorld) {
			test(w, func(status int, more obj) obj {
				body := createBody("k", nil)
				maps.Copy(body, more)
				return w.api(status, "ann", "POST", "prj_a/installations", body)
			})
		})
	})
	t.Run("rollout", func(t *testing.T) {
		eachImport(t, func(w *importWorld) {
			path := w.deployed(release(web("a", "v1")))
			w.made()
			test(w, func(status int, more obj) obj {
				body := obj{"idempotency_key": "k", "expected_generation": 1}
				maps.Copy(body, more)
				return w.api(status, "ann", "POST", path+"/rollouts", body)
			})
		})
	})
}

func (w *importWorld) expectState(op obj, state, code, field string) {
	w.Helper()
	got := w.operation(op)
	problem, _ := got["error"].(obj)
	if problem == nil {
		problem = obj{"code": "", "field": ""}
	}
	if f, _ := problem["field"].(string); got["state"] != "OPERATION_STATE_"+state || problem["code"] != code || f != field {
		w.Errorf("the operation is %v, want %s %s %s", got, state, code, field)
	}
}

const (
	invalidArgument = "STARPORT_ERROR_CODE_INVALID_ARGUMENT"
	notPermitted    = "STARPORT_ERROR_CODE_PERMISSION_DENIED"
)

// looks is what an accepted request for the app does: it looks whether new installs are paused,
// at the Armory and then, as that is only a file here, in the catalog.
var looks = []string{"GET " + armoryURL, "GET " + catalogURL}

func TestCatalogSourceAloneTransfersNothing(t *testing.T) {
	t.Parallel()
	bothWays(t, func(w *importWorld, submit func(int, obj) obj) {
		r := releaseOf(image{})
		r["components"].([]obj)[0]["image"].(obj)["digest"] = digest("b") // Factory has it
		op := submit(202, obj{"release": r})
		must(t, w.settle())
		w.expectState(op, "SUCCEEDED", "", "")
		// Apart from that it only looks whether new installs are paused. That it can't tell, since
		// there is no catalog here, stops nothing.
		calls := slices.DeleteFunc(w.made(), func(c string) bool { return slices.Contains(looks, c) })
		if slices.ContainsFunc(calls, func(c string) bool { return !strings.HasPrefix(c, "pin ") }) || w.asked != 1 {
			w.Errorf("it did %v, and asked Pylon %d times", calls, w.asked)
		}
	})
}

func TestImportFromArmoryToFactory(t *testing.T) {
	t.Parallel()
	bothWays(t, func(w *importWorld, submit func(int, obj) obj) {
		i := newImage("linux/amd64", "layer one", "layer two", "layer one")
		w.deliver("linux/amd64", i)
		w.blobs["web@"+digestOf("layer one")] = "layer one"
		op := submit(202, obj{"release": releaseOf(i), "artifact_imports": []obj{intent("web", i)}})
		if calls := w.made(); !slices.Equal(calls, looks) {
			w.Errorf("the request itself did %v", calls)
		}
		w.nexus.received = func(call string) { // nothing of it is made before it is pinned
			w.factory.mu.Lock()
			defer w.factory.mu.Unlock()
			if call == "POST /v1/keyed/vms" && w.factory.pins["web/wiki.component.web.deployed"].digest != i.digest() {
				w.Error("a VM is made before its image is pinned")
			}
		}
		must(t, w.settle())
		w.expectState(op, "SUCCEEDED", "", "")
		calls := slices.DeleteFunc(w.made(), func(c string) bool { return c == "pin web "+digest("a") }) // to go back to
		want := []string{"GET " + catalogURL, looks[0], looks[1], "GET " + objectURL(objectsURL, "manifests", i.digest()),
			"GET " + objectURL(objectsURL, "blobs", digestOf(i.config)), "GET " + objectURL(objectsURL, "blobs", digestOf("layer two")),
			"upload blob web " + digestOf(i.config), "upload blob web " + digestOf("layer two"), "upload manifest web " + i.digest(), "pin web " + i.digest()}
		if !slices.Equal(calls, want) {
			w.Errorf("it did\n%s\nwant\n%s", strings.Join(calls, "\n"), strings.Join(want, "\n"))
		}
		if w.blobs["web@"+i.digest()] != i.manifest {
			w.Error("the manifest has other bytes")
		}
		vm := w.nexus.running(t)[op["installation_id"].(string)+"/web"]
		if vm == nil || !strings.HasSuffix(vm.request["image"].(string), "@"+i.digest()) {
			w.Errorf("%+v runs", vm)
		}
	})
}

func TestStarportEnforcesPylonApprovedCatalogSources(t *testing.T) {
	t.Parallel()
	bothWays(t, func(w *importWorld, submit func(int, obj) obj) {
		i := newImage("linux/amd64", "layer")
		w.deliver("linux/amd64", i)
		body := obj{"release": releaseOf(i), "artifact_imports": []obj{intent("web", i)}}
		for _, sources := range []map[string]string{nil, {"cat_2": catalogURL}} {
			w.edit(func() { w.sources = sources })
			if e := submit(403, body); e["code"] != notPermitted || e["field"] != "artifact_imports[0].catalog_id" {
				w.Errorf("got %v", e)
			}
		}
		w.edit(func() { w.sources = map[string]string{"cat_1": catalogURL} })
		for _, status := range []int{401, 403, 404, 500, 503} { // that Pylon refuses Starport says nothing about the catalog
			w.edit(func() { w.pylon = status })
			submit(503, body)
		}
		w.edit(func() { w.pylon = 0 })
		if calls := w.made(); len(calls) > 0 {
			w.Errorf("the refused requests did %v", calls)
		}
		op := submit(202, body) // the key wasn't used up
		if calls := w.made(); !slices.Equal(calls, looks) {
			w.Errorf("the accepted request did %v", calls)
		}
		// It is removed before the worker gets to it.
		w.edit(func() { w.sources = nil })
		_ = w.settle()
		w.expectState(op, "FAILED", notPermitted, "artifact_imports[0].catalog_id")
		if calls := w.made(); slices.ContainsFunc(calls, func(c string) bool { return strings.HasPrefix(c, "GET") || strings.HasPrefix(c, "upload") }) {
			w.Errorf("it did %v", calls)
		}
	})
	// The objects of an approved catalog may be on another host, which only the catalog names.
	t.Run("sibling host", func(t *testing.T) {
		bothWays(t, func(w *importWorld, submit func(int, obj) obj) {
			if strings.HasPrefix(objectsURL, "https://apps.example/") {
				t.Fatal("the objects are on the host of the catalog")
			}
			i := newImage("linux/amd64", "layer")
			w.deliver("linux/amd64", i)
			op := submit(202, obj{"release": releaseOf(i), "artifact_imports": []obj{intent("web", i)}})
			must(t, w.settle())
			w.expectState(op, "SUCCEEDED", "", "")
			calls := w.made()
			for _, want := range []string{"GET " + catalogURL, "GET " + objectURL(objectsURL, "manifests", i.digest()), "upload manifest web " + i.digest()} {
				if !slices.Contains(calls, want) {
					w.Errorf("it did %v, not %s", calls, want)
				}
			}
		})
	})
}

func TestImportNeedsAWritableRepository(t *testing.T) {
	t.Parallel()
	bothWays(t, func(w *importWorld, submit func(int, obj) obj) {
		i := newImage("linux/amd64", "layer")
		w.deliver("linux/amd64", i)
		body := func(repo string) obj {
			r := releaseOf(i)
			r["components"].([]obj)[0]["image"].(obj)["factory_repository_id"] = repo
			return obj{"release": r, "artifact_imports": []obj{intent(repo, i)}}
		}
		locked, unknown := submit(403, body("locked")), submit(403, body("gone"))
		if fmt.Sprint(locked) != fmt.Sprint(unknown) || locked["field"] != "artifact_imports[0].target_image_repo_id" {
			w.Errorf("a repository that exists is told apart: %v, %v", locked, unknown)
		}
		w.factory.set(true)
		submit(503, body("web"))
		w.factory.set(false)
		w.authority.down = true
		submit(503, body("web"))
		w.authority.down = false
		// Without a credential to push with an operator didn't allow any import.
		o := operator(w.factory, w.nexus)
		o.Settings, o.Grants, o.SecretGrants = nil, nil, nil
		o.Enrollments = o.Enrollments[:1]
		must(t, w.store.ApplyOperator(t.Context(), o))
		submit(403, body("web"))
		if calls := w.made(); len(calls) > 0 {
			w.Errorf("it did %v", calls)
		}
		o.Enrollments[0].PushCredential = "push-a"
		must(t, w.store.ApplyOperator(t.Context(), o))
		submit(202, body("web")) // nothing was stored, so neither slug nor key nor generation is taken
	})
}

func TestImportThatDoesNotFitChangesNothing(t *testing.T) {
	t.Parallel()
	first, second := newImage("linux/amd64", "good"), newImage("linux/amd64", "one", "two")
	blob := func(content string) string { return objectURL(objectsURL, "blobs", digestOf(content)) }
	manifest := objectURL(objectsURL, "manifests", second.digest())
	for name, c := range map[string]struct {
		spoil func(w *importWorld, body obj)
		field string
	}{
		"platform": {func(_ *importWorld, body obj) { body["artifact_imports"].([]obj)[1]["platform"] = "linux/arm64" }, "platform"},
		"config of another platform": {func(w *importWorld, body obj) {
			body["artifact_imports"].([]obj)[1]["platform"] = "linux/arm64"
			w.public[catalogURL] = strings.Replace(w.public[catalogURL], `"platform":"linux/amd64","platform_manifest_digest":"`+second.digest(),
				`"platform":"linux/arm64","platform_manifest_digest":"`+second.digest(), 1)
		}, "platform"},
		"layer digest":    {func(w *importWorld, _ obj) { w.public[blob("two")] = "TWO" }, "platform_manifest_digest"},
		"layer too long":  {func(w *importWorld, _ obj) { w.public[blob("two")] = "two and more" }, "platform_manifest_digest"},
		"layer too short": {func(w *importWorld, _ obj) { w.public[blob("two")] = "tw" }, "platform_manifest_digest"},
		"config digest":   {func(w *importWorld, _ obj) { w.public[blob(second.config)] = strings.ToUpper(second.config) }, "platform_manifest_digest"},
		"manifest digest": {func(w *importWorld, _ obj) { w.public[manifest] = strings.ReplaceAll(second.manifest, "   ", "\t  ") }, "platform_manifest_digest"},
		"delisted":        {func(w *importWorld, _ obj) { delete(w.public, manifest) }, "platform_manifest_digest"},
		"not in the catalog": {func(w *importWorld, _ obj) {
			w.public[catalogURL] = strings.Replace(w.public[catalogURL], `"wiki"`, `"gone"`, 1)
		}, "platform_manifest_digest"},
		"another release": {func(w *importWorld, _ obj) {
			w.public[catalogURL] = strings.Replace(w.public[catalogURL], "rel_1", "rel_2", 1)
		}, "platform_manifest_digest"},
		"another entry": {func(w *importWorld, _ obj) {
			w.public[catalogURL] = strings.Replace(w.public[catalogURL], digest("e"), digest("f"), 1)
		}, "entry_digest"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			bothWays(t, func(w *importWorld, submit func(int, obj) obj) {
				w.deliver("linux/amd64", first, second)
				before := w.nexus.running(t)
				made := w.nexus.count("POST /v1/keyed/vms")
				r := releaseOf(first)
				api := backend("api", "a")
				api["image"].(obj)["digest"] = second.digest()
				r["components"] = append(r["components"].([]obj), api)
				body := obj{"release": r, "artifact_imports": []obj{intent("web", first), intent("api", second)}}
				w.edit(func() { c.spoil(w, body) })
				op := submit(202, body)
				_ = w.settle()
				index := 1
				if name == "not in the catalog" || name == "another release" || name == "another entry" {
					index = 0
				}
				w.expectState(op, "FAILED", invalidArgument, fmt.Sprintf("artifact_imports[%d].%s", index, c.field))
				if calls := w.made(); changesFactory(calls) {
					w.Errorf("it did %v", calls)
				}
				if after := w.nexus.running(t); !maps.Equal(before, after) || w.nexus.count("POST /v1/keyed/vms") != made {
					w.Errorf("%v runs, before it was %v", after, before)
				}
			})
		})
	}
}

// TestImportGoesOnAfterARestart has nothing but the database say what to import.
func TestImportGoesOnAfterARestart(t *testing.T) {
	t.Parallel()
	bothWays(t, func(w *importWorld, submit func(int, obj) obj) {
		i := newImage("linux/amd64", "layer")
		w.deliver("linux/amd64", i)
		body := obj{"release": releaseOf(i), "artifact_imports": []obj{intent("web", i)}}
		op := submit(202, body)
		w.restart()
		w.edit(func() { w.public[catalogURL] = "" }) // the catalog is broken for now
		if err := w.Pass(t.Context()); !errors.Is(err, domain.ErrUnavailable) {
			w.Errorf("got %v", err)
		}
		w.expectState(op, "BLOCKED", "STARPORT_ERROR_CODE_UNAVAILABLE", "")
		w.deliver("linux/amd64", i)
		w.nexus.edit(func() { w.nexus.sick = true })
		must(t, w.Pass(t.Context()))
		w.expectState(op, "RUNNING", "", "")
		if calls := w.made(); !changesFactory(calls) {
			w.Errorf("it only did %v", calls)
		}
		// Once it is imported, nothing depends on the catalog any more.
		w.restart()
		w.edit(func() { w.public, w.sources = nil, map[string]string{"cat_1": "https://moved.example/catalog.json"} })
		w.nexus.edit(func() {
			w.nexus.sick = false
			for _, vm := range w.nexus.vms {
				vm.healthy = vm.state == "running"
			}
		})
		must(t, w.settle())
		w.expectState(op, "SUCCEEDED", "", "")
		// The same request gives the same operation, and another one a conflict.
		if again := submit(202, body); again["operation_id"] != op["operation_id"] {
			w.Errorf("got %v", again)
		}
		for member, value := range map[string]string{"release_id": "rel_2", "platform": "linux/arm64", "source_index_digest": digest("f")} {
			other := intent("web", i)
			other[member] = value
			if e := submit(409, obj{"release": body["release"], "artifact_imports": []obj{other}}); e["code"] != "STARPORT_ERROR_CODE_IDEMPOTENCY_CONFLICT" {
				w.Errorf("got %v", e)
			}
		}
		submit(409, obj{"release": body["release"]})
		if calls := w.made(); slices.ContainsFunc(calls, func(c string) bool { return !strings.HasPrefix(c, "pin ") }) {
			w.Errorf("it did %v", calls)
		}
		// Access counts before the key.
		w.edit(func() { w.writable["web"] = false })
		other := intent("web", i)
		other["release_id"] = "rel_2"
		submit(403, body)
		submit(403, obj{"release": body["release"], "artifact_imports": []obj{other}})
	})
}

func (n *fakeNexus) edit(change func()) { n.mu.Lock(); defer n.mu.Unlock(); change() }

// TestALongImportHoldsUpNothingElse also stops the installation meanwhile.
func TestALongImportHoldsUpNothingElse(t *testing.T) {
	eachImport(t, func(w *importWorld) {
		i := newImage("linux/amd64", "a large layer")
		w.deliver("linux/amd64", i)
		hold := make(chan struct{})
		w.edit(func() { w.hold = hold })
		body := createBody("k", releaseOf(i))
		body["artifact_imports"] = []obj{intent("web", i)}
		op := w.api(202, "ann", "POST", "prj_a/installations", body)
		other := createBody("k", release(backend("api", "a")))
		other["slug"] = "blog"
		blog := w.api(202, "bob", "POST", "prj_b/installations", other)
		for range 3 {
			must(t, w.Pass(t.Context()))
			w.nexus.tick()
		}
		w.expectState(op, "RUNNING", "", "")
		path := "prj_b/installations/" + blog["installation_id"].(string)
		if got := w.api(200, "bob", "GET", path, nil); got["lifecycle_state"] != "INSTALLATION_LIFECYCLE_STATE_RUNNING" {
			w.Errorf("the other one is %v", got)
		}
		w.made()
		w.api(202, "ann", "POST", "prj_a/installations/"+op["installation_id"].(string)+"/stop", obj{"idempotency_key": "s", "expected_generation": 1})
		close(hold)
		w.imports.Wait()
		must(t, w.settle())
		if calls := w.made(); changesFactory(slices.DeleteFunc(calls, func(c string) bool { return strings.HasPrefix(c, "pin api") })) {
			w.Errorf("after the stop it did %v", calls)
		}
	})
}

type importVectors struct {
	Requests []struct {
		ID    string `json:"id"`
		Body  obj    `json:"body"`
		Moves []obj  `json:"transfers"`
	} `json:"requests"`
	Refusals []struct {
		apiCase
		Authority *importAuthority `json:"authority"`
	} `json:"refusals"`
	Bodies  []apiCase `json:"refused_bodies"`
	Replays []struct {
		ID    string `json:"id"`
		Base  string `json:"base"`
		Calls []struct {
			apiCase
			Authority *importAuthority `json:"authority"`
			Operation string           `json:"operation_id"`
			Transfers int              `json:"transfers"`
		} `json:"calls"`
	} `json:"replays"`
	Transfers []struct {
		ID      string      `json:"id"`
		Base    string      `json:"base"`
		Changes []apiChange `json:"changes"`
		Catalog struct {
			Source  struct{ ID, URL string } `json:"source"`
			Binding struct {
				Release string `json:"release_id"`
				Base    string `json:"artifact_base_url"`
			} `json:"release_artifacts"`
			Entry   string            `json:"entry_digest"`
			Objects map[string]string `json:"objects"`
		} `json:"catalog"`
		Factory map[string]string `json:"factory"`
		Calls   []string          `json:"calls"`
		State   string            `json:"state"`
		Error   *struct{ Code, Field string }
	} `json:"transfers"`
}

type importAuthority struct {
	Grants      []string  `json:"grants"`
	Approved    *[]string `json:"approved_catalogs"`
	Writable    *[]string `json:"writable_repositories"`
	Unavailable bool      `json:"unavailable"`
}

func loadImportVectors(t *testing.T) (v importVectors) {
	t.Helper()
	raw, err := os.ReadFile("testdata/import_vectors.json")
	must(t, err)
	must(t, json.Unmarshal(raw, &v))
	if len(v.Requests) < 9 || len(v.Refusals) < 55 || len(v.Bodies) < 16 || len(v.Replays) < 8 || len(v.Transfers) < 18 {
		t.Fatal("vectors are missing")
	}
	return v
}

// request returns a new copy of a request after the changes, and whether it is a rollout.
func (v importVectors) request(t *testing.T, base string, changes ...apiChange) (body obj, rollout bool) {
	t.Helper()
	for _, r := range v.Requests {
		if r.ID == base {
			raw, err := json.Marshal(r.Body)
			must(t, err)
			must(t, json.Unmarshal(raw, &body))
			for _, c := range changes {
				c.spoil(body)
			}
			return body, strings.HasPrefix(base, "rollout")
		}
	}
	t.Fatalf("no request %s", base)
	return nil, false
}

// obey sets what may be done, and returns who asks.
func (w *importWorld) obey(a *importAuthority) (who string) {
	if a == nil {
		a = &importAuthority{}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	approved, writable := []string{"cat_1"}, []string{"repo_web", "repo_api"}
	if a.Approved != nil {
		approved = *a.Approved
	}
	if a.Writable != nil {
		writable = *a.Writable
	}
	w.sources = map[string]string{}
	for _, id := range approved {
		w.sources[id] = catalogURL
	}
	w.writable = map[string]bool{"repo_web": false, "repo_api": false}
	for _, repo := range writable {
		w.writable[repo] = true
	}
	w.authority.down = a.Unavailable
	if a.Grants != nil && !slices.Contains(a.Grants, "starport:write") {
		return "rea"
	}
	return "ann"
}

// publish has catalog 1 deliver what the vectors have, at the usual place. The vectors
// leave out what the catalog says about each platform: here it is what body asks for.
func (w *importWorld) publish(objects map[string]string, at, base, release, entry string, body obj) {
	w.mu.Lock()
	defer w.mu.Unlock()
	var platforms []obj
	for _, a := range body["artifact_imports"].([]any) {
		d := a.(obj)["platform_manifest_digest"].(string)
		var m ociManifest
		_ = json.Unmarshal([]byte(objects[d]), &m)
		platforms = append(platforms, obj{"platform": a.(obj)["platform"], "platform_manifest_digest": d, "manifest_media_type": "application/vnd.oci.image.manifest.v1+json",
			"manifest_size_bytes": max(1, len(objects[d])), "config_digest": m.Config.Digest, "config_size_bytes": m.Config.Size})
	}
	w.public = map[string]string{at: catalog(base, release, entry, platforms...)}
	for d, content := range objects {
		kind := "blobs"
		if strings.Contains(content, "schemaVersion") || d == platforms[0]["platform_manifest_digest"] {
			kind = "manifests"
		}
		w.public[objectURL(base, kind, d)] = content
	}
}

// TestContractImportRefusals sends what Work-Fort/Proto (contract-tests/
// starport_catalog_import_intent_v1.json) says is refused. Nothing is stored for any.
func TestContractImportRefusals(t *testing.T) {
	t.Parallel()
	v := loadImportVectors(t)
	for _, kind := range []string{"create", "rollout"} {
		t.Run(kind, func(t *testing.T) {
			eachImport(t, func(w *importWorld) {
				path := "prj_a/installations"
				if kind == "rollout" {
					path = w.deployed(release(web("a", "v1"))) + "/rollouts"
				}
				w.made()
				for _, c := range v.Refusals {
					body, rollout := v.request(t, c.Base, c.Changes...)
					if rollout != (kind == "rollout") {
						continue
					}
					e := w.api(c.Status, w.obey(c.Authority), "POST", path, body)
					if field, _ := e["field"].(string); e["code"] != c.Error || field != c.Field {
						t.Errorf("%s: got %v, want %s %s", c.ID, e, c.Error, c.Field)
					}
				}
				for _, c := range v.Bodies {
					body, rollout := v.request(t, c.Base, c.apiChange)
					if rollout == (kind == "rollout") {
						w.api(400, w.obey(nil), "POST", path, body)
					}
				}
				_ = w.settle()
				if calls := w.made(); len(calls) > 0 {
					t.Errorf("they did %v", calls)
				}
				body, _ := v.request(t, kind+"-import")
				w.api(202, w.obey(nil), "POST", path, body) // no key, slug or generation was used up
			})
		})
	}
}

func TestContractImportReplays(t *testing.T) {
	t.Parallel()
	v := loadImportVectors(t)
	objects := map[string]string{}
	for _, c := range v.Transfers {
		for d, content := range c.Catalog.Objects {
			if digestOf(content) == d {
				objects[d] = content
			}
		}
	}
	// The vectors don't have the image of the second component.
	second := newImage("linux/amd64", "api layer")
	for _, content := range append([]string{second.manifest, second.config}, second.layers...) {
		objects[digestOf(content)] = content
	}
	for _, r := range v.Replays {
		t.Run(r.ID, func(t *testing.T) {
			eachImport(t, func(w *importWorld) {
				known := map[string]any{}
				path := "prj_a/installations"
				if _, rollout := v.request(t, r.Base); rollout {
					path = w.deployed(release(web("a", "v1"))) + "/rollouts"
				}
				w.made()
				for n, c := range r.Calls {
					body, rollout := v.request(t, r.Base, c.Changes...)
					if rollout {
						raw, _ := json.Marshal(body)
						raw = bytes.ReplaceAll(raw, []byte("sha256:dd1ba26c79fe7e70224697c2f78f19624a5727255a9f69f47bc1e7d8593a10b6"), []byte(second.digest()))
						body = nil
						must(t, json.Unmarshal(raw, &body))
					}
					if n == 0 {
						w.publish(objects, catalogURL, objectsURL, "rel_1", digest("e"), body)
					}
					out := w.api(c.Status, w.obey(c.Authority), "POST", path, body)
					if c.Status == 202 {
						if was, ok := known[c.Operation]; ok && was != out["operation_id"] {
							t.Errorf("call %d gives %v, want operation %v", n, out, was)
						}
						known[c.Operation] = out["operation_id"]
					} else if field, _ := out["field"].(string); out["code"] != c.Error || field != c.Field {
						t.Errorf("call %d: got %v, want %s %s", n, out, c.Error, c.Field)
					}
					must(t, w.settle())
					w.restart()
					calls := w.made()
					moved := len(slices.DeleteFunc(slices.Clone(calls), func(c string) bool { return !strings.HasPrefix(c, "upload manifest") }))
					if moved != c.Transfers || moved == 0 && len(calls) > 0 {
						t.Errorf("call %d did %v, want %d transfers", n, calls, c.Transfers)
					}
				}
			})
		})
	}
}

// TestContractImportTransfers compares what Starport does with the vectors. If the import
// fails it may do less: it stops at the first thing that doesn't fit.
func TestContractImportTransfers(t *testing.T) {
	t.Parallel()
	v := loadImportVectors(t)
	for _, c := range v.Transfers {
		t.Run(c.ID, func(t *testing.T) {
			eachImport(t, func(w *importWorld) {
				body, _ := v.request(t, c.Base, c.Changes...)
				w.publish(c.Catalog.Objects, c.Catalog.Source.URL, c.Catalog.Binding.Base, c.Catalog.Binding.Release, c.Catalog.Entry, body)
				w.sources = map[string]string{c.Catalog.Source.ID: c.Catalog.Source.URL}
				for d, content := range c.Factory {
					w.blobs["repo_web@"+d] = content
					if strings.Contains(content, "schemaVersion") {
						w.factory.images["repo_web@"+d] = true
					}
				}
				op := w.api(202, "ann", "POST", "prj_a/installations", body)
				// The request looked whether new installs are paused, which is no part of the import.
				for _, call := range w.made() {
					if at := c.Catalog.Source.URL; call != "GET "+at && !strings.HasPrefix(call, "GET "+strings.TrimSuffix(at, "catalog.json")+"api/v1/apps/") {
						t.Errorf("the request itself did %s", call)
					}
				}
				_ = w.Pass(t.Context())
				calls := w.made()
				// So does the worker, once it has read the catalog and before anything else.
				at := c.Catalog.Source.URL
				look := []string{"GET " + strings.TrimSuffix(at, "catalog.json") + "api/v1/apps/wiki", "GET " + at}
				if len(calls) < 3 || !slices.Equal(calls[1:3], look) {
					t.Fatalf("it did %v, and not %v after the catalog", calls, look)
				}
				calls = slices.Delete(calls, 1, 3)
				if c.Error == nil {
					w.expectState(op, "RUNNING", "", "")
					if !slices.Equal(calls, c.Calls) {
						t.Errorf("it did\n%s\nwant\n%s", strings.Join(calls, "\n"), strings.Join(c.Calls, "\n"))
					}
					return
				}
				w.expectState(op, "FAILED", c.Error.Code, c.Error.Field)
				if len(calls) == 0 || len(calls) > len(c.Calls) || !slices.Equal(calls, c.Calls[:len(calls)]) || changesFactory(calls) {
					t.Errorf("it did\n%s\nwant at most\n%s", strings.Join(calls, "\n"), strings.Join(c.Calls, "\n"))
				}
			})
		})
	}
}
