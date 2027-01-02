// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Work-Fort/Starport/internal/domain"
	"github.com/Work-Fort/Starport/internal/infra/armory"
	"github.com/Work-Fort/Starport/internal/infra/dbtest"
	"github.com/Work-Fort/Starport/internal/infra/sqlstore"
)

const (
	feedURL   = "https://apps.example/advisories.json"
	armoryURL = "https://apps.example/api/v1/apps/wiki"
)

// alertLog is what operators read.
type alertLog struct {
	mu    sync.Mutex
	lines []obj
}

func (l *alertLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var line obj
	err := json.Unmarshal(p, &line)
	l.lines = append(l.lines, line)
	return len(p), err
}

// warned returns the "<slug> <advisory>" of each alert since the last time, sorted.
func (l *alertLog) warned() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := []string{}
	for _, line := range l.lines {
		if line["advisory"] != nil {
			out = append(out, fmt.Sprintf("%v %v", line["slug"], line["advisory"]))
		}
	}
	l.lines = nil
	slices.Sort(out)
	return out
}

func advisory(id, entry string, more obj) obj {
	a := obj{"advisory_id": id, "advisory_version": 1, "status": "ADVISORY_STATUS_ACTIVE", "entry_kind": "CATALOG_ENTRY_KIND_CONTAINER_APP",
		"entry_id": entry, "affected_entry_digests": []string{}, "affected_content_digests": []string{}, "severity": "SECURITY_SCAN_SEVERITY_CRITICAL",
		"summary": "Update it.", "published_at": "2027-01-02T03:04:05Z", "updated_at": "2027-01-02T03:04:05Z"}
	for k, v := range more {
		a[k] = v
	}
	return a
}

// advise has the catalog publish these advisories.
func (w *importWorld) advise(all ...obj) {
	raw, err := json.Marshal(obj{"schema_version": 1, "generated_at": "2027-01-02T03:04:05Z", "advisories": all})
	must(w.T, err)
	w.edit(func() { w.public[feedURL] = string(raw) })
}

// sent returns what reached the public since the last time: each request in full.
func (w *importWorld) sent() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []string
	for _, r := range w.requests {
		line := fmt.Sprintf("%s %s %v", r.Method, r.URL, r.Header)
		if r.Body != nil || r.ContentLength != 0 {
			line += " with a body"
		}
		out = append(out, line)
	}
	w.requests, w.calls = nil, nil
	return out
}

// enroll allows more installations of ann.
func (w *importWorld) enroll(slugs ...string) {
	var all []domain.Enrollment
	for n, slug := range slugs {
		must(w.T, os.WriteFile(filepath.Join(w.dir, "credentials/pin-"+slug), []byte("pin-"+slug+"-token"), 0o600))
		must(w.T, os.WriteFile(filepath.Join(w.dir, "credentials/push-"+slug), []byte("push-a-token"), 0o600)) // the same rights
		w.factory.grants["pin-"+slug+"-token"] = slug + "."
		all = append(all, domain.Enrollment{ID: "enr_" + slug, ProjectID: "prj_a", Slug: slug, PinPrefix: slug + ".", PinCredential: "pin-" + slug,
			PullCredential: "pull", PushCredential: "push-" + slug, NetworkCIDR: fmt.Sprintf("10.90.%d.0/24", 10+n), Secrets: []string{"sec_tls"}})
	}
	must(w.T, w.store.ApplyOperator(w.Context(), domain.Operator{Enrollments: all}))
}

// install has Starport run an image that Factory has, which came from a catalog entry.
func (w *importWorld) install(slug, image string, source obj) string {
	w.Helper()
	r := release(backend("web", image))
	if source != nil {
		r["catalog_source"] = source
	}
	op := w.api(202, "ann", "POST", "prj_a/installations", obj{"idempotency_key": slug, "slug": slug, "display_name": slug, "release": r})
	return "prj_a/installations/" + op["installation_id"].(string)
}

func from(entry, version, entryDigest string) obj {
	return obj{"catalog_id": "cat_1", "entry_id": entry, "entry_version": version, "entry_digest": entryDigest}
}

// about returns the IDs of the advisories about an installation, and whether it is known that
// these are all.
func (w *importWorld) about(installation string) (ids []string, known bool) {
	w.Helper()
	feed := w.api(200, "rea", "GET", installation+"/advisories", nil)
	list, _ := feed["advisories"].([]any)
	for _, a := range list {
		ids = append(ids, a.(obj)["advisory_id"].(string))
	}
	return ids, feed["generated_at"] != nil
}

func TestAdvisoryLocalMatchNoInventory(t *testing.T) {
	eachImport(t, func(w *importWorld) {
		const plain = "GET " + feedURL + " map[]"
		tick := func() { w.Helper(); w.watcher.Tick(t.Context(), time.Minute) }
		w.advise(
			advisory("CVE-1", "wiki", obj{"affected_entry_digests": []string{digest("1")}, "status": "ADVISORY_STATUS_RESOLVED", "fixed_version": "2"}),
			advisory("CVE-2", "gone", obj{"affected_entry_digests": []string{digest("2")}}), // the catalog doesn't have it any more
			advisory("CVE-3", "elsewhere", obj{"affected_content_digests": []string{digest("c")}, "severity": "SECURITY_SCAN_SEVERITY_FROM_THE_FUTURE"}),
			advisory("CVE-4", "wiki", obj{"affected_entry_digests": []string{digest("3")}, "status": "ADVISORY_STATUS_WITHDRAWN"}),
		)

		// It asks as soon as it runs, before there is any installation and before anyone calls the API.
		tick()
		if got := w.sent(); !slices.Equal(got, []string{plain}) {
			t.Fatalf("at the start it sent %q", got)
		}
		w.enroll("old", "fixed", "delisted", "content", "legacy", "undigested", "foreign", "withdrawn")
		old := w.install("old", "a", from("wiki", "1", digest("1")))
		fixed := w.install("fixed", "b", from("wiki", "2", digest("4")))
		delisted := w.install("delisted", "a", from("gone", "1", digest("2")))
		content := w.install("content", "c", from("other", "1", digest("5")))
		legacy := w.install("legacy", "a", nil)
		undigested := w.install("undigested", "a", obj{"catalog_id": "cat_1", "entry_id": "wiki", "entry_version": "1"})
		foreign := w.install("foreign", "c", obj{"catalog_id": "cat_9", "entry_id": "wiki", "entry_version": "1", "entry_digest": digest("1")})
		withdrawn := w.install("withdrawn", "a", from("wiki", "0", digest("3")))
		must(t, w.settle())
		before := w.nexus.running(t)
		w.sent()
		w.asked = 0
		if got := w.alerts.warned(); len(got) > 0 {
			t.Errorf("warned about %v", got)
		}

		// The machine slept: it asks at once, and that is the same request as with nothing installed.
		w.clock = w.clock.Add(8 * time.Hour)
		tick()
		etag := `"` + digestOf(w.public[feedURL]) + `"`
		unchanged := fmt.Sprintf("GET %s map[If-None-Match:[%s]]", feedURL, etag)
		if got := w.sent(); !slices.Equal(got, []string{unchanged}) {
			t.Errorf("after sleep it sent %q, want %q", got, unchanged)
		}
		if w.asked != 1 { // servePylon refuses all but the list of catalogs
			t.Errorf("it asked Pylon %d times", w.asked)
		}
		all := []string{"content CVE-3", "delisted CVE-2", "old CVE-1"}
		if got := w.alerts.warned(); !slices.Equal(got, all) {
			t.Errorf("warned about %v, want %v", got, all)
		}

		for name, c := range map[string]struct {
			at    string
			ids   []string
			known bool
		}{
			"version 1, and 2 has the fix":   {old, []string{"CVE-1"}, true},
			"version 2":                      {fixed, nil, true},
			"delisted":                       {delisted, []string{"CVE-2"}, true},
			"an image of another entry":      {content, []string{"CVE-3"}, true},
			"no catalog was recorded":        {legacy, nil, false},
			"no digest was recorded":         {undigested, nil, false},
			"a catalog that nobody approved": {foreign, nil, false},
			"withdrawn":                      {withdrawn, nil, true},
		} {
			if ids, known := w.about(c.at); !slices.Equal(ids, c.ids) || known != c.known {
				t.Errorf("%s: got %v, known %v, want %v, %v", name, ids, known, c.ids, c.known)
			}
		}
		w.api(404, "bob", "GET", old+"/advisories", nil)
		if got := w.sent(); len(got) > 0 {
			t.Errorf("reading the API sent %q", got)
		}

		// Asked again after a while, after a restart and after another sleep, nobody is warned twice.
		w.clock = w.clock.Add(time.Minute)
		tick()
		if got := w.sent(); len(got) > 0 {
			t.Errorf("a minute later it sent %q", got)
		}
		for range 15 {
			w.clock = w.clock.Add(time.Minute)
			tick()
		}
		if got := w.sent(); !slices.Equal(got, []string{unchanged}) {
			t.Errorf("in 15 minutes it sent %q", got)
		}
		w.restart()
		tick()
		w.clock = w.clock.Add(time.Hour)
		tick()
		if got := w.sent(); !slices.Equal(got, []string{unchanged, unchanged}) {
			t.Errorf("after a restart and sleep it sent %q", got)
		}
		if got := w.alerts.warned(); len(got) > 0 {
			t.Errorf("warned again about %v", got)
		}

		// A feed that is gone, broken or older takes nothing back.
		for _, body := range []string{"", "{", `{"schema_version":2,"advisories":[]}`, `{"schema_version":1,"advisories":[]}`} {
			w.edit(func() {
				if w.public[feedURL] = body; body == "" {
					delete(w.public, feedURL)
				}
			})
			w.clock = w.clock.Add(time.Hour)
			tick()
			if ids, known := w.about(old); !slices.Equal(ids, []string{"CVE-1"}) || !known {
				t.Errorf("after the feed %q: %v, %v", body, ids, known)
			}
		}
		// A new version counts, and a new advisory warns.
		w.advise(
			advisory("CVE-1", "wiki", obj{"affected_entry_digests": []string{digest("1")}, "status": "ADVISORY_STATUS_WITHDRAWN", "advisory_version": 2}),
			advisory("CVE-5", "wiki", obj{"affected_entry_digests": []string{digest("1"), digest("4")}}),
		)
		w.clock = w.clock.Add(time.Hour)
		tick()
		if got := w.alerts.warned(); !slices.Equal(got, []string{"fixed CVE-5", "old CVE-5"}) {
			t.Errorf("warned about %v", got)
		}
		if ids, _ := w.about(old); !slices.Equal(ids, []string{"CVE-5"}) {
			t.Errorf("now it is %v", ids)
		}
		// A rollout of another release ends the warning, and nothing else did anything.
		if after := w.nexus.running(t); len(after) != len(before) {
			t.Errorf("%v runs, before it was %v", after, before)
		}
		r := release(backend("web", "b"))
		r["catalog_source"] = from("wiki", "3", digest("6"))
		w.rollout(old, "r", 1, r) // 1: no advisory changed the installation
		if ids, _ := w.about(old); !slices.Equal(ids, []string{"CVE-5"}) {
			t.Errorf("before the rollout is done it is %v", ids)
		}
		must(t, w.settle())
		if ids, known := w.about(old); len(ids) > 0 || !known {
			t.Errorf("after the rollout it is %v, %v", ids, known)
		}
	})
}

// TestImportRecordsWhereItCameFrom has a request that doesn't name the catalog entry.
func TestImportRecordsWhereItCameFrom(t *testing.T) {
	t.Parallel()
	bothWays(t, func(w *importWorld, submit func(int, obj) obj) {
		i := newImage("linux/amd64", "layer")
		w.deliver("linux/amd64", i)
		w.advise(advisory("CVE-1", "wiki", obj{"affected_entry_digests": []string{digest("e")}}))
		r := releaseOf(i)
		delete(r, "catalog_source")
		body := obj{"release": r, "artifact_imports": []obj{intent("web", i)}}
		op := submit(202, body)
		must(t, w.settle())
		w.expectState(op, "SUCCEEDED", "", "")
		if again := submit(202, body); again["operation_id"] != op["operation_id"] {
			t.Errorf("got %v", again)
		}
		at := "prj_a/installations/" + op["installation_id"].(string)
		revision := w.api(200, "ann", "GET", at+"/revisions/"+op["target_revision_id"].(string), nil)
		if s := revision["catalog_source"].(obj); s["catalog_id"] != "cat_1" || s["entry_id"] != "wiki" || s["entry_digest"] != digest("e") {
			t.Errorf("recorded %v", s)
		}
		w.watcher.Tick(t.Context(), time.Minute)
		if ids, known := w.about(at); !slices.Equal(ids, []string{"CVE-1"}) || !known {
			t.Errorf("got %v, %v", ids, known)
		}
	})
}

// TestCLIAdvisories shows them without a Chat or a browser.
func TestCLIAdvisories(t *testing.T) {
	t.Parallel()
	eachFort(t, func(f *fort) {
		f.edit(func() { f.sources = map[string]string{"cat_1": catalogURL} })
		at := f.install("wiki", "a", from("wiki", "1", digest("1")))
		sh := f.as("rea")
		sh.flags = slices.Concat(sh.flags[:2], sh.flags[4:]) // no --pylon-url
		show := []string{"installations", "advisories", path.Base(at), "--project", "prj_a"}
		if out, _ := sh.ok(show...); !strings.Contains(out, "Not checked yet") {
			f.Errorf("before the catalog was read it printed %s", out)
		}
		f.advise(advisory("CVE-1", "wiki", obj{"affected_entry_digests": []string{digest("1")}, "fixed_version": "2"}))
		f.watcher.Tick(f.Context(), time.Minute)
		out, _ := sh.ok(show...)
		for _, want := range []string{"Problem found", "What the security check found", "Serious", "CVE-1", "Update it."} {
			if !strings.Contains(out, want) {
				f.Errorf("%q isn't in\n%s", want, out)
			}
		}
		// Small ones alone are only notes.
		f.advise(advisory("CVE-1", "wiki", obj{"affected_entry_digests": []string{digest("1")}, "status": "ADVISORY_STATUS_WITHDRAWN", "advisory_version": 2}),
			advisory("CVE-2", "wiki", obj{"affected_entry_digests": []string{digest("1")}, "severity": "SECURITY_SCAN_SEVERITY_LOW"}))
		f.clock = f.clock.Add(time.Hour)
		f.watcher.Tick(f.Context(), time.Minute)
		if out, _ := sh.ok(show...); !strings.Contains(out, "Passed with notes") || !strings.Contains(out, "Small") || strings.Contains(out, "Problem found") {
			f.Errorf("with a small one it printed %s", out)
		}
	})
}

// secure sets what the catalog says about the security of the app, and with live only what the
// Armory itself says: the catalog is then an old copy.
func (f *fort) secure(app obj, scan obj, live bool) {
	raw, err := json.Marshal(obj{"app": obj{"app": obj{"id": app["id"], "entry_digest": app["entry_digest"], "security_scan": scan}}})
	must(f.T, err)
	f.edit(func() {
		f.public[strings.Replace(f.catalog, "catalog.json", "api/v1/apps/"+app["id"].(string), 1)] = string(raw)
	})
	if live {
		return
	}
	app["security_scan"] = scan
	raw, err = json.Marshal(obj{"schema_version": 1, "apps": []obj{app}})
	must(f.T, err)
	f.edit(func() { f.public[f.catalog] = string(raw) })
}

func TestPausedCatalogInstall(t *testing.T) {
	t.Parallel()
	const field = "artifact_imports[0].entry_digest"
	passed := obj{"status": "passed", "scanned_at": "2027-01-02T03:04:05Z", "severity_counts": obj{}}
	paused := obj{"status": "failed", "installs_paused": true, "scanned_at": "2027-01-02T05:04:05Z", "severity_counts": obj{"critical": 1}}
	eachFort(t, func(f *fort) {
		f.enroll("second", "third", "fourth")
		i, app := newImage("linux/amd64", "layer"), wikiApp(nil)
		f.publish(app, i, newImage("linux/arm64", "b"))
		f.secure(app, passed, false)
		ann := f.as("ann")
		ann.ok(installWiki("--idempotency-key", "first")...)
		must(f.T, f.settle())
		first := f.installations()[0].(obj)
		if first["lifecycle_state"] != "INSTALLATION_LIFECYCLE_STATE_RUNNING" {
			f.Fatalf("it doesn't run: %v", first)
		}
		f.made()

		// The catalog that everyone sees is still green, but the Armory pauses new installs.
		f.secure(app, paused, true)
		if out, _ := f.reader().ok("catalog", "show", "org-wiki"); !strings.Contains(out, "Passed") {
			f.Fatalf("the preview isn't green: %s", out)
		}
		second := installWiki("--slug", "second", "--idempotency-key", "second")
		ann.refused(second, "HTTP 403", field, domain.ProblemInstallsPaused)
		// What the web UI and a worker with a grant send is the same request, without the command.
		r := releaseOf(i)
		r["catalog_source"] = from("org-wiki", "1.2.0", digest("e"))
		in := intent("web", i)
		in["entry_id"] = "org-wiki"
		o := operator(f.factory, f.nexus)
		must(f.T, f.store.ApplyOperator(f.Context(), domain.Operator{
			Grants:       append(o.Grants, domain.Grant{Principal: "user:worker", ProjectID: "prj_a", Permission: domain.PermissionWrite}),
			SecretGrants: append(o.SecretGrants, domain.SecretGrant{Principal: "user:worker", Ref: "sec_tls"})}))
		request := func(slug string) obj {
			return obj{"idempotency_key": slug, "slug": slug, "display_name": slug, "release": r, "artifact_imports": []obj{in}}
		}
		for _, who := range []string{"ann", "worker"} {
			if e := f.api(403, who, "POST", "prj_a/installations", request("second")); e["code"] != notPermitted || e["field"] != field || e["message"] != domain.ProblemInstallsPaused {
				f.Errorf("%s got %v", who, e)
			}
		}
		// Nor does it help to leave the import out.
		bare := request("second")
		delete(bare, "artifact_imports")
		if e := f.api(403, "ann", "POST", "prj_a/installations", bare); e["field"] != "release.catalog_source.entry_digest" {
			f.Errorf("got %v", e)
		}
		must(f.T, f.settle())
		if calls := f.made(); changesFactory(calls) {
			f.Errorf("it did %v", calls)
		}
		// What is there stays: the same request gives its operation, and a rollout of the same
		// entry is no new install.
		ann.ok(installWiki("--idempotency-key", "first")...)
		if list := f.installations(); len(list) != 1 || fmt.Sprint(list[0]) != fmt.Sprint(first) {
			f.Errorf("there are %v, before it was %v", list, first)
		}
		at := "prj_a/installations/" + first["installation_id"].(string)
		op := f.api(202, "ann", "POST", at+"/rollouts", obj{"idempotency_key": "r", "expected_generation": 1, "release": r, "artifact_imports": []obj{in}})
		must(f.T, f.settle())
		f.expectState(op, "SUCCEEDED", "", "")

		// Once the catalog itself says it, the command doesn't even ask Starport.
		f.secure(app, paused, false)
		ann.refused(second, "Nothing was sent", domain.ProblemInstallsPaused)
		out, notes := f.reader().ok("catalog", "show", "org-wiki")
		if !strings.Contains(out, "Problem found") || !strings.Contains(notes, domain.ProblemInstallsPaused) {
			f.Errorf("it printed %s%s", out, notes)
		}

		// A waiver for this very digest ends it. The key wasn't used up.
		f.secure(app, obj{"status": "failed", "waived": true, "waiver_disclosure": "It is never reached.", "severity_counts": obj{"critical": 1}}, false)
		ann.ok(second...)
		must(f.T, f.settle())
		// So does a fixed release.
		f.secure(app, paused, false)
		app["entry_digest"] = digest("f")
		f.secure(app, passed, false)
		ann.ok(installWiki("--slug", "third")...)
		must(f.T, f.settle())
		for _, got := range f.installations() {
			if got.(obj)["lifecycle_state"] != "INSTALLATION_LIFECYCLE_STATE_RUNNING" {
				f.Errorf("it is %v", got)
			}
		}

		// It is paused after the request was accepted, before anything was copied.
		f.made()
		ann.ok(installWiki("--slug", "fourth")...)
		f.secure(app, paused, false)
		_ = f.settle()
		if calls := f.made(); changesFactory(calls) {
			f.Errorf("it did %v", calls)
		}
		for _, got := range f.installations() {
			if got := got.(obj); got["slug"] == "fourth" {
				op := f.operations(got["installation_id"].(string))[0].(obj)
				f.expectState(op, "FAILED", notPermitted, field)
				if e := op["error"].(obj); e["message"] != domain.ProblemInstallsPaused {
					f.Errorf("it failed with %v", e)
				}
			} else if got["lifecycle_state"] != "INSTALLATION_LIFECYCLE_STATE_RUNNING" {
				f.Errorf("it is %v", got)
			}
		}
	})
}

// TestPausedAfterSubmit: the worker believes the Armory, and not a copy of the catalog that is green
// still. Without an answer it copies nothing, and the request waits.
func TestPausedAfterSubmit(t *testing.T) {
	t.Parallel()
	bothWays(t, func(w *importWorld, submit func(int, obj) obj) {
		i := newImage("linux/amd64", "layer")
		w.deliver("linux/amd64", i)
		answer := func(paused bool) {
			raw, err := json.Marshal(obj{"app": obj{"app": obj{"id": "wiki", "entry_digest": digest("e"), "security_scan": obj{"status": "passed", "installs_paused": paused}}}})
			must(t, err)
			w.edit(func() { w.public[armoryURL] = string(raw) })
		}
		answer(false)
		before := w.nexus.running(t)
		op := submit(202, obj{"release": releaseOf(i), "artifact_imports": []obj{intent("web", i)}})
		w.made()

		untouched := func(when string) {
			t.Helper()
			calls := w.made()
			if !slices.Contains(calls, "GET "+armoryURL) {
				t.Errorf("%s: it didn't ask the Armory: %v", when, calls)
			}
			if slices.ContainsFunc(calls, func(c string) bool { return strings.HasPrefix(c, "GET "+objectsURL) || strings.HasPrefix(c, "upload") }) {
				t.Errorf("%s: it did %v", when, calls)
			}
		}
		w.edit(func() { w.broken = armoryURL })
		_ = w.settle()
		untouched("without an answer")
		if got := w.api(200, "ann", "GET", "prj_a/installations/"+op["installation_id"].(string)+"/operations/"+op["operation_id"].(string), nil); got["state"] == "OPERATION_STATE_FAILED" || got["state"] == "OPERATION_STATE_SUCCEEDED" {
			t.Errorf("without an answer the operation is %v", got)
		}
		w.edit(func() { w.broken = "" })
		answer(true)
		_ = w.settle()
		untouched("paused")
		w.expectState(op, "FAILED", notPermitted, "artifact_imports[0].entry_digest")
		if after := w.nexus.running(t); len(after) != len(before) {
			t.Errorf("%v runs, before it was %v", after, before)
		}
	})
}

// TestPausedAsksTheArmory: only an Armory that doesn't have the address is a file.
func TestPausedAsksTheArmory(t *testing.T) {
	const green, paused = `{"schema_version":1,"apps":[{"id":"wiki"}]}`, `{"schema_version":1,"apps":[{"id":"wiki","security_scan":{"installs_paused":true}}]}`
	app := func(id string, paused bool) string {
		return fmt.Sprintf(`{"app":{"app":{"id":%q,"security_scan":{"installs_paused":%v}}}}`, id, paused)
	}
	for name, c := range map[string]struct {
		status        int
		body, catalog string
		paused        bool
		err           error
	}{
		"it is paused":            {200, app("wiki", true), green, true, nil},
		"the catalog is old":      {200, app("wiki", false), paused, false, nil},
		"a file, paused":          {404, "", paused, true, nil},
		"a file, not paused":      {404, "", green, false, nil},
		"it is down":              {503, "", green, false, domain.ErrUnavailable},
		"it is down, old catalog": {503, "", paused, false, domain.ErrUnavailable},
		"something else answers":  {200, "<html>", green, false, domain.ErrUnavailable},
		"it is about another app": {200, app("blog", false), green, false, domain.ErrUnavailable},
		"it leads somewhere else": {302, "", green, false, domain.ErrUnavailable},
		"neither has the app":     {404, "", `{"schema_version":1}`, false, domain.ErrNotFound},
		"there is nothing at all": {404, "", "", false, domain.ErrUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/api/v1/apps/wiki":
					rw.WriteHeader(c.status)
					_, _ = io.WriteString(rw, c.body)
				case r.URL.Path == "/catalog.json" && c.catalog != "":
					_, _ = io.WriteString(rw, c.catalog)
				default:
					rw.WriteHeader(http.StatusNotFound)
				}
			}))
			defer s.Close()
			got, err := armory.New(nil, t.TempDir()).Paused(t.Context(), domain.CatalogSource{ID: "cat_1", URL: s.URL + "/catalog.json"}, "wiki")
			if got != c.paused || !errors.Is(err, c.err) {
				t.Errorf("got %v, %v, want %v, %v", got, err, c.paused, c.err)
			}
		})
	}
}

// TestPausedRollout: a version that isn't installed yet isn't brought in by a rollout either.
func TestPausedRollout(t *testing.T) {
	t.Parallel()
	bothWays(t, func(w *importWorld, submit func(int, obj) obj) {
		i := newImage("linux/amd64", "layer")
		w.deliver("linux/amd64", i)
		w.edit(func() {
			w.public[catalogURL] = strings.Replace(w.public[catalogURL], `"id":"wiki"`, `"id":"wiki","security_scan":{"installs_paused":true}`, 1)
		})
		before := w.nexus.running(t)
		body := obj{"release": releaseOf(i), "artifact_imports": []obj{intent("web", i)}}
		if e := submit(403, body); e["field"] != "artifact_imports[0].entry_digest" {
			t.Errorf("got %v", e)
		}
		must(t, w.settle())
		if after := w.nexus.running(t); len(after) != len(before) {
			t.Errorf("%v runs, before it was %v", after, before)
		}
		w.deliver("linux/amd64", i)
		op := submit(202, body)
		must(t, w.settle())
		w.expectState(op, "SUCCEEDED", "", "")
	})
}

// TestContractAdvisories compares installations with feeds as Work-Fort/Proto
// (contract-tests/armory_advisories_v1.json) says.
func TestContractAdvisories(t *testing.T) {
	var v struct {
		Feeds []struct {
			ID   string
			Body json.RawMessage
		}
		Newer   json.RawMessage `json:"newer_feed"`
		Matches []struct {
			ID, Feed     string
			Installation struct {
				Entry    string   `json:"entry_id"`
				Digest   string   `json:"entry_digest"`
				Contents []string `json:"content_digests"`
			}
			Result []string // nil: it isn't known
		}
	}
	raw, err := os.ReadFile(filepath.Join("testdata", "advisory_vectors.json"))
	must(t, err)
	must(t, json.Unmarshal(raw, &v))
	feeds := map[string]string{"newer": string(v.Newer)}
	for _, f := range v.Feeds {
		feeds[f.ID] = string(f.Body)
	}
	if len(v.Matches) < 12 || len(feeds) < 6 {
		t.Fatalf("only %d matches and %d feeds", len(v.Matches), len(feeds))
	}
	eachImport(t, func(w *importWorld) {
		for _, c := range v.Matches {
			source := domain.CatalogSource{ID: "cat_" + c.ID, URL: catalogURL}
			w.edit(func() { w.public[feedURL], w.sources = feeds[c.Feed], map[string]string{source.ID: source.URL} })
			must(t, w.watcher.Pass(t.Context()))
			known, err := w.store.KnownAdvisories(t.Context(), source)
			must(t, err)
			got := known.Warn(domain.Provenance{Source: source.ID, Entry: c.Installation.Entry, EntryDigest: c.Installation.Digest, Contents: c.Installation.Contents})
			var ids []string
			for _, a := range got.Found {
				ids = append(ids, a.ID)
			}
			if !slices.Equal(ids, c.Result) || got.CheckedAt.IsZero() != (c.Result == nil) {
				t.Errorf("%s: got %v at %v, want %v", c.ID, ids, got.CheckedAt, c.Result)
			}
		}
	})
}

// TestAdvisoriesFollowNoRedirect: a catalog can't have Starport ask somebody else.
func TestAdvisoriesFollowNoRedirect(t *testing.T) {
	var elsewhere atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere.Add(1) }))
	defer other.Close()
	public := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) { http.Redirect(rw, r, other.URL, http.StatusFound) }))
	defer public.Close()
	eachImport(t, func(w *importWorld) {
		w.catalogs = nil // as usual
		w.edit(func() { w.sources = map[string]string{"cat_1": public.URL + "/catalog.json"} })
		w.restart()
		if err := w.watcher.Pass(t.Context()); err == nil || strings.Contains(err.Error(), other.URL) {
			t.Errorf("got %v", err)
		}
	})
	t.Cleanup(func() {
		if n := elsewhere.Load(); n > 0 {
			t.Errorf("it followed %d redirects", n)
		}
	})
}

// TestDaemonReadsAdvisoriesAtItsStart is about the real process, which nobody asks anything.
func TestDaemonReadsAdvisoriesAtItsStart(t *testing.T) {
	t.Parallel()
	dbtest.Each(t, func(t *testing.T, db string) {
		asked := make(chan string, 10)
		catalog := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(rw, `{"schema_version": 1}`)
			asked <- r.Method + " " + r.URL.String()
		}))
		defer catalog.Close()
		pylon := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(rw).Encode(obj{"catalog_sources": []obj{{"id": "cat_1", "url": catalog.URL + "/catalog.json"}}})
		}))
		defer pylon.Close()
		store, err := sqlstore.Open(t.Context(), db)
		must(t, err)
		o := operator(&fakeFactory{url: "https://factory.example"}, &fakeNexus{url: "https://nexus.example"})
		o.Settings.PylonURL = pylon.URL
		must(t, errors.Join(store.ApplyOperator(t.Context(), o), store.Close()))
		for range 2 {
			host, port := freeAddr(t)
			cmd := command(t, "daemon", "--bind", host, "--port", port, "--db", db)
			must(t, cmd.Start())
			select {
			case call := <-asked:
				if call != "GET /advisories.json" {
					t.Errorf("it did %s", call)
				}
			case <-time.After(20 * time.Second):
				t.Error("it didn't read the advisories")
			}
			must(t, errors.Join(cmd.Process.Signal(syscall.SIGTERM), cmd.Wait()))
		}
	})
}
