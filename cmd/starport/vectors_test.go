// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/Work-Fort/Starport/internal/domain"
	"github.com/Work-Fort/Starport/internal/infra/dbtest"
)

type apiVectors struct {
	Requests []struct {
		ID     string `json:"id"`
		Route  string `json:"route"`
		Body   obj    `json:"body"`
		Status int    `json:"status"`
		Error  string `json:"error"`
		Field  string `json:"field"`
	} `json:"requests"`
	Refusals []apiCase `json:"refusals"`
	Bodies   []apiCase `json:"refused_bodies"`
	Creds    struct {
		Cases []apiCase `json:"cases"`
	} `json:"credentials"`
}

type apiChange struct {
	Path  []any `json:"path"`
	Value any   `json:"value"`
}

type apiCase struct {
	apiChange
	ID      string      `json:"id"`
	Base    string      `json:"base"`
	Changes []apiChange `json:"changes"`
	Status  int         `json:"status"`
	Error   string      `json:"error"`
	Field   string      `json:"field"`
}

// spoil sets what is at the path, or removes it if there is no value.
func (c apiChange) spoil(body obj) {
	if len(c.Path) == 0 {
		return
	}
	var at any = body
	for _, step := range c.Path[:len(c.Path)-1] {
		if n, ok := step.(float64); ok {
			at = at.([]any)[int(n)]
		} else {
			at = at.(obj)[step.(string)]
		}
	}
	last := c.Path[len(c.Path)-1].(string)
	if c.Value == nil {
		delete(at.(obj), last)
	} else {
		at.(obj)[last] = c.Value
	}
}

// TestContractRequests sends the requests of workfort.starport.v1 (Work-Fort/Proto,
// contract-tests/starport_app.json), with one change: readiness is on the HTTP port,
// since Starport doesn't check any over HTTPS yet.
func TestContractRequests(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("testdata/api_vectors.json")
	must(t, err)
	raw = []byte(strings.ReplaceAll(string(raw), `"port_name": "https"`, `"port_name": "metrics"`))
	var v apiVectors
	must(t, json.Unmarshal(raw, &v))
	if len(v.Requests) < 18 || len(v.Refusals) < 27 || len(v.Bodies) < 16 || len(v.Creds.Cases) < 14 {
		t.Fatal("vectors are missing")
	}
	base := func(id string) (path string, body obj) {
		var v apiVectors // a new copy
		must(t, json.Unmarshal(raw, &v))
		for _, r := range v.Requests {
			if r.ID == id {
				_, path, _ = strings.Cut(r.Route, "/installations")
				return strings.TrimPrefix(path, "/{installation_id}"), r.Body
			}
		}
		t.Fatalf("no request %s", id)
		return "", nil
	}

	c := newCloud(t, dbtest.File(t))
	for repo, d := range map[string]string{"repo_web": "a", "repo_api": "b", "repo_postgres": "c", "repo_migrate": "d"} {
		c.factory.images[repo+"@"+digest(d)] = true
	}
	c.factory.images["repo_api@"+digest("e")] = true
	c.revoke(func(o *domain.Operator) {
		o.Grants = append(o.Grants, domain.Grant{Principal: "user:ann", ProjectID: "prj_a", Permission: domain.PermissionPublishExternal})
		o.SecretGrants = append(o.SecretGrants, domain.SecretGrant{Principal: "user:ann", Ref: "sec_db2"})
		e := &o.Enrollments[0]
		e.Secrets = append(e.Secrets, "sec_db2")
		e.Jobs = nil
		for _, version := range []string{"ver_0", "ver_1", "ver_2"} {
			c.write("secrets/sec_tls/"+version, "hunter2-tls")
			c.write("secrets/sec_db/"+version, "hunter2-"+version)
			for _, p := range []domain.JobPurpose{domain.JobMigration, domain.JobBootstrap} {
				e.Jobs = append(e.Jobs, domain.JobApproval{Purpose: p, Image: domain.ImageRef{Repository: "repo_migrate", Digest: digest("d")},
					Network: e.NetworkCIDR, Secrets: []domain.SecretVersion{{Ref: "sec_db", Version: version}}})
			}
		}
	})
	_, first := base("create-full")
	old, _ := json.Marshal(first)
	must(t, json.Unmarshal([]byte(strings.ReplaceAll(string(old), "ver_1", "ver_0")), &first))
	c.path = "prj_a/installations/" + c.api(202, "ann", "POST", "prj_a/installations", first)["installation_id"].(string)
	c.pylon.edit(func() {
		c.pylon.route["access"].(obj)["forward_authorization"] = true
		c.pylon.endpoint["source_ref"], c.pylon.endpoint["protocol"] = strings.TrimPrefix(c.path, "prj_a/installations/"), "ROUTE_PROTOCOL_HTTPS"
	})
	must(t, c.steady())
	c.ended("SUCCEEDED", "")
	revisions := map[string]any{"rollback-across-rotation": c.api(200, "ann", "GET", c.path, nil)["active_revision_id"]}
	c.post("/database/rotate-credentials", "rotated", obj{"credential_version": "ver_1"})
	must(t, c.steady())
	c.ended("SUCCEEDED", "")
	revisions["rollback-same"] = c.api(200, "ann", "GET", c.path, nil)["active_revision_id"]

	send := func(id, path string, body obj, status int, code, field string) {
		t.Helper()
		now := c.api(200, "ann", "GET", c.path, nil)
		if body["expected_generation"] != nil {
			body["expected_generation"] = now["generation"]
		}
		if body["idempotency_key"] != nil {
			body["idempotency_key"] = id
		}
		at := c.path + path
		if path == "" {
			at = "prj_a/installations"
		}
		out := c.api(status, "ann", "POST", at, body)
		if status == 202 {
			must(t, c.steady())
			c.ended("SUCCEEDED", "")
			return
		}
		if got, _ := out["field"].(string); out["code"] != code || field != "" && got != field {
			t.Errorf("%s: got %v, want %s %s", id, out, code, field)
		}
		if after := c.api(200, "ann", "GET", c.path, nil); after["generation"] != now["generation"] {
			t.Errorf("%s: a refused request changed the generation", id)
		}
	}
	for _, r := range v.Requests {
		if r.Status == 400 {
			path, body := base(r.ID)
			send(r.ID, path, body, r.Status, r.Error, r.Field)
		}
	}
	for _, r := range append(v.Refusals, v.Bodies...) {
		path, body := base(r.Base)
		r.spoil(body)
		send(r.ID, path, body, r.Status, r.Error, r.Field)
	}
	for _, r := range v.Creds.Cases {
		// A revision with another role or secret can't be made here, and
		// TestStarportCanEndAfterEveryChange restores from before a rotation.
		if r.Base == "restore" || r.Base == "rollback" && revisions[r.ID] == nil {
			continue
		}
		path, body := base(r.Base)
		if r.Base == "rollback" {
			body["revision_id"] = revisions[r.ID]
		}
		for _, change := range r.Changes {
			change.spoil(body)
		}
		if r.ID == "rotate" {
			continue // the last one
		}
		send(r.ID, path, body, r.Status, r.Error, r.Field)
	}
	path, body := base("rotate")
	send("rotate", path, body, 202, "", "")
}
