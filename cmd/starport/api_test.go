// SPDX-License-Identifier: Apache-2.0

package main

import (
	"testing"

	"github.com/Work-Fort/Starport/internal/domain"
)

func (s *service) refused(status int, code, who, path string, body obj) obj {
	s.Helper()
	e := s.api(status, who, "POST", path, body)
	if errorCode(obj{"error": e}) != code {
		s.Errorf("%s: got %v, want %s", path, e, code)
	}
	return e
}

// TestLostReply is the call sequence lost-reply of the contract.
func TestLostReply(t *testing.T) {
	eachService(t, func(s *service) {
		create := createBody("create", release(web("a", "v1")))
		first := s.api(202, "ann", "POST", "prj_a/installations", create)
		path := "prj_a/installations/" + first["installation_id"].(string)
		must(s.T, s.settle())
		body := func(key string, generation int, d string) obj {
			return obj{"idempotency_key": key, "expected_generation": generation, "release": release(web(d, "v1"))}
		}
		op := s.api(202, "ann", "POST", path+"/rollouts", body("a", 1, "b"))
		must(s.T, s.settle())
		s.api(202, "ann", "POST", path+"/stop", obj{"idempotency_key": "a", "expected_generation": 2}) // a key counts per path
		must(s.T, s.settle())
		s.restart()
		made := s.nexus.made
		for original, again := range map[string]obj{
			op["operation_id"].(string):    s.api(202, "ann", "POST", path+"/rollouts", body("a", 1, "b")),
			first["operation_id"].(string): s.api(202, "ann", "POST", "prj_a/installations", create),
		} {
			if again["operation_id"] != original || again["state"] != "OPERATION_STATE_SUCCEEDED" {
				s.Errorf("the replay gave %v, want %s", again, original)
			}
		}
		s.refused(409, "IDEMPOTENCY_CONFLICT", "ann", path+"/rollouts", body("a", 1, "c"))
		s.refused(409, "IDEMPOTENCY_CONFLICT", "ann", path+"/rollouts", body("a", 3, "b"))
		s.refused(409, "IDEMPOTENCY_CONFLICT", "ann", "prj_a/installations", createBody("create", release(web("b", "v1"))))
		s.refused(409, "ALREADY_EXISTS", "ann", "prj_a/installations", createBody("other", release(web("a", "v1"))))
		if e := s.refused(409, "STALE_GENERATION", "ann", path+"/rollouts", body("c", 1, "b")); e["current_generation"] != "3" {
			s.Errorf("got %v", e)
		}
		must(s.T, s.settle())
		if i := s.api(200, "ann", "GET", path, nil); i["generation"] != "3" || s.nexus.made != made {
			s.Errorf("a replay changed something: %v", i)
		}
		// A refused request didn't use up its key.
		if o := s.api(202, "ann", "POST", path+"/rollouts", body("c", 3, "b")); o["generation"] != "4" {
			s.Errorf("got %v", o)
		}
	})
}

// TestReplaysAreAuthorized is replay-is-authorized of the contract.
func TestReplaysAreAuthorized(t *testing.T) {
	eachService(t, func(s *service) {
		path := s.deployed(release(web("a", "v1")))
		grant := func(o domain.Operator) { must(s.T, s.store.ApplyOperator(s.Context(), o)) }
		body := obj{"idempotency_key": "r", "expected_generation": 1, "release": release(web("b", "v1"))}
		op := s.api(202, "ann", "POST", path+"/rollouts", body)
		must(s.T, s.settle())
		all := operator(s.factory, s.nexus)

		grant(domain.Operator{Grants: []domain.Grant{{Principal: "user:ann", ProjectID: "prj_a", Installation: domain.InstallationID(op["installation_id"].(string)), Permission: domain.PermissionRead}}})
		s.refused(403, "PERMISSION_DENIED", "ann", path+"/rollouts", body)
		grant(domain.Operator{Grants: []domain.Grant{}})
		s.refused(404, "NOT_FOUND", "ann", path+"/rollouts", body)
		grant(domain.Operator{Grants: all.Grants, SecretGrants: all.SecretGrants[2:]})
		s.refused(403, "PERMISSION_DENIED", "ann", path+"/rollouts", body)
		grant(domain.Operator{SecretGrants: all.SecretGrants})
		s.authority.down = true
		s.refused(503, "UNAVAILABLE", "ann", path+"/rollouts", body)
		s.authority.down = false
		s.refused(401, "UNAUTHENTICATED", "forged", path+"/rollouts", body)
		s.refused(403, "PERMISSION_DENIED", "rea", path+"/rollouts", obj{"nonsense": 1}) // before the body is read
		if again := s.api(202, "ann", "POST", path+"/rollouts", body); again["operation_id"] != op["operation_id"] {
			s.Errorf("got %v", again)
		}
	})
}

// TestRefusals are those of the contract, on what is supported so far. None of
// them may store anything.
func TestRefusals(t *testing.T) {
	eachService(t, func(s *service) {
		path := s.deployed(release(web("a", "v1")))
		for name, c := range map[string]struct {
			spoil func(c obj)
			field string
		}{
			"tag":              {func(c obj) { c["image"].(obj)["digest"] = "latest" }, "image.digest"},
			"short digest":     {func(c obj) { c["image"].(obj)["digest"] = "sha256:abc" }, "image.digest"},
			"no repository":    {func(c obj) { delete(c["image"].(obj), "factory_repository_id") }, "image.factory_repository_id"},
			"path as an ID":    {func(c obj) { c["image"].(obj)["factory_repository_id"] = "../x" }, "image.factory_repository_id"},
			"no role":          {func(c obj) { delete(c, "role") }, "role"},
			"backend publish":  {func(c obj) { c["role"] = "COMPONENT_ROLE_BACKEND" }, "ports[0].publishable"},
			"traversal":        {func(c obj) { c["secret_files"].([]obj)[0]["filename"] = "../tls.key" }, "secret_files[0].filename"},
			"hidden":           {func(c obj) { c["secret_files"].([]obj)[0]["filename"] = ".tls" }, "secret_files[0].filename"},
			"no version":       {func(c obj) { delete(c["secret_files"].([]obj)[0], "version") }, "secret_files[0].version"},
			"latest":           {func(c obj) { c["secret_files"].([]obj)[0]["version"] = "latest" }, "secret_files[0].version"},
			"writable":         {func(c obj) { c["secret_files"].([]obj)[0]["mode"] = 0o600 }, "secret_files[0].mode"},
			"readable for all": {func(c obj) { c["secret_files"].([]obj)[0]["mode"] = 0o444 }, "secret_files[0].mode"},
			"no readiness":     {func(c obj) { delete(c, "readiness") }, "readiness"},
			"no memory":        {func(c obj) { delete(c["resources"].(obj), "memory_mib") }, "resources.memory_mib"},
			// Unknown fields are refused, not dropped.
			"command":    {func(c obj) { c["command"] = []string{"/bin/sh"} }, ""},
			"pin prefix": {func(c obj) { c["image"].(obj)["pin_prefix"] = "blog." }, ""},
			"secret content": {func(c obj) {
				c["secret_files"].([]obj)[0]["content_b64"] = "aHVudGVyMg=="
			}, ""},
		} {
			c1 := web("b", "v1")
			c.spoil(c1)
			e := s.refused(400, "INVALID_ARGUMENT", "ann", path+"/rollouts", obj{"idempotency_key": "x", "expected_generation": 1, "release": release(c1)})
			want := c.field
			if want != "" {
				want = "release.components[0]." + want
			}
			if got, _ := e["field"].(string); got != want {
				s.Errorf("%s: the field is %q, want %q", name, got, want)
			}
		}
		for field, body := range map[string]obj{
			"idempotency_key":     {"expected_generation": 1, "release": release(web("b", "v1"))},
			"expected_generation": {"idempotency_key": "x", "release": release(web("b", "v1"))},
			"release":             {"idempotency_key": "x", "expected_generation": 1},
			"release.components":  {"idempotency_key": "x", "expected_generation": 1, "release": obj{}},
			"release.ingress": {"idempotency_key": "x", "expected_generation": 1,
				"release": obj{"components": []obj{web("b", "v1")}, "ingress": []obj{{"ingress_slot": "main"}}}},
		} {
			if e := s.refused(400, "INVALID_ARGUMENT", "ann", path+"/rollouts", body); e["field"] != field {
				s.Errorf("got %v, want %s", e, field)
			}
		}
		// A project without an enrollment for the slug gets nothing.
		other := createBody("n", release(web("a", "v1")))
		other["slug"] = "unknown"
		s.refused(403, "PERMISSION_DENIED", "ann", "prj_a/installations", other)
		if i := s.api(200, "ann", "GET", path, nil); i["generation"] != "1" {
			s.Errorf("a refused request changed the generation: %v", i)
		}
	})
}
