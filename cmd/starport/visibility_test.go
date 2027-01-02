// SPDX-License-Identifier: Apache-2.0

package main

import (
	"testing"

	"github.com/Work-Fort/Starport/internal/domain"
	"github.com/Work-Fort/Starport/internal/infra/dbtest"
	"github.com/Work-Fort/Starport/internal/infra/enginetest"
)

const (
	wirePrivate = "EXPOSURE_VISIBILITY_INTERNAL_PRIVATE"
	wirePublic  = "EXPOSURE_VISIBILITY_EXTERNAL_PUBLIC"
)

// exposed is full with a visibility, or with none if it is empty.
func exposed(d, visibility string) obj {
	r := full(d)
	if visibility != "" {
		r["ingress"].([]obj)[0]["visibility"] = visibility
	}
	return r
}

// publishers has two ephemeral workers that may write, of which only the first may also
// publish. ann is an admin, who may not either.
func publishers(o *domain.Operator) {
	for _, worker := range []domain.Principal{"user:granted", "user:denied"} {
		o.Grants = append(o.Grants, domain.Grant{Principal: worker, ProjectID: "prj_a", Permission: domain.PermissionWrite})
		for _, ref := range []string{"sec_tls", "sec_db"} {
			o.SecretGrants = append(o.SecretGrants, domain.SecretGrant{Principal: worker, Ref: ref})
		}
	}
	o.Grants = append(o.Grants, domain.Grant{Principal: "user:granted", ProjectID: "prj_a", Permission: domain.PermissionPublishExternal})
}

// approveVisibility has an operator allow the slot this visibility from now on.
func (c *cloud) approveVisibility(v domain.Visibility) {
	c.Helper()
	c.approve = func(o *domain.Operator) {
		publishers(o)
		o.Enrollments[0].IngressSlots[0].Visibility = v
	}
	must(c.T, c.store.ApplyOperator(c.Context(), c.operator()))
}

// try is post as anyone, with any outcome. Without a code it is accepted.
func (c *cloud) try(who, route, key string, status int, code string, more obj) {
	c.Helper()
	body := obj{"idempotency_key": key, "expected_generation": c.api(200, "ann", "GET", c.path, nil)["generation"]}
	for k, v := range more {
		body[k] = v
	}
	if code == "" {
		c.api(status, who, "POST", c.path+route, body)
		return
	}
	c.refused(status, code, who, c.path+route, body)
}

// expectVisibility expects what is bound, and that exactly this is served.
func (c *cloud) expectVisibility(when, d, visibility string) {
	c.Helper()
	c.expect(when, d)
	if b := c.binding(); b["visibility"] != visibility || b["private_listener_verified"] != true {
		c.Errorf("%s: bound is %v, want %s", when, b, visibility)
	}
}

// expectWithdrawn expects that the route leads nowhere.
func (c *cloud) expectWithdrawn(when string) {
	c.Helper()
	if b := c.binding(); b["state"] != "INGRESS_BINDING_STATE_MISMATCH" || c.pylon.serves() != "" {
		c.Errorf("%s: %q is served, bound is %v", when, c.pylon.serves(), b)
	}
}

// eachPublic runs test on a Connected Fort with a public slot, and a public revision a.
func eachPublic(t *testing.T, test func(c *cloud)) {
	t.Parallel()
	dbtest.Each(t, func(t *testing.T, db string) {
		c := newCloud(t, db)
		c.approveVisibility(domain.VisibilityExternalPublic)
		// The first deploy has the same checks as a rollout.
		for visibility, want := range map[string]string{"": "EXPOSURE_UNSUPPORTED", wirePrivate: "EXPOSURE_UNSUPPORTED", wirePublic: "PERMISSION_DENIED"} {
			for _, who := range []string{"denied", "ann"} {
				status := map[string]int{"EXPOSURE_UNSUPPORTED": 422, "PERMISSION_DENIED": 403}[want]
				c.refused(status, want, who, "prj_a/installations", createBody("x", exposed("a", visibility)))
			}
		}
		op := c.api(202, "granted", "POST", "prj_a/installations", createBody("create", exposed("a", wirePublic)))
		c.path = "prj_a/installations/" + op["installation_id"].(string)
		c.pylon.edit(func() { c.pylon.endpoint["source_ref"] = op["installation_id"] })
		must(t, c.steady())
		c.expectVisibility("deploy", "a", wirePublic)
		test(c)
	})
}

// TestExternalPublicVisibility: an app is only public if an operator approved that for
// its slot, and whoever asks for it may publish. The route, its private listener and the
// node, which only admits the proxy, are as for any other app.
func TestExternalPublicVisibility(t *testing.T) {
	t.Parallel()

	t.Run("both gates", func(t *testing.T) {
		eachPublic(t, func(c *cloud) {
			first := c.active()
			c.try("denied", "/rollouts", "x", 403, "PERMISSION_DENIED", obj{"release": exposed("b", wirePublic)})
			c.try("ann", "/rollouts", "x", 403, "PERMISSION_DENIED", obj{"release": exposed("b", wirePublic)})
			for _, visibility := range []string{"", wirePrivate} {
				c.try("granted", "/rollouts", "x", 422, "EXPOSURE_UNSUPPORTED", obj{"release": exposed("b", visibility)})
			}
			c.expectVisibility("refused", "a", wirePublic)
			c.try("granted", "/rollouts", "b", 202, "", obj{"release": exposed("b", wirePublic)})
			must(c.T, c.steady())
			c.expectVisibility("rollout", "b", wirePublic)

			c.try("denied", "/rollbacks", "x", 403, "PERMISSION_DENIED", obj{"revision_id": first})
			c.try("ann", "/rollbacks", "x", 403, "PERMISSION_DENIED", obj{"revision_id": first})
			c.expectVisibility("rollback refused", "b", wirePublic)
			c.try("granted", "/rollbacks", "a", 202, "", obj{"revision_id": first})
			must(c.T, c.steady())
			c.expectVisibility("rollback", "a", wirePublic)
		})
	})

	t.Run("the slot becomes private", func(t *testing.T) {
		eachPublic(t, func(c *cloud) {
			first := c.active()
			c.approveVisibility("") // as an operator who leaves it out
			_ = c.steady()
			c.expectWithdrawn("in service")
			c.try("granted", "/rollouts", "x", 422, "EXPOSURE_UNSUPPORTED", obj{"release": exposed("b", wirePublic)})
			c.post("/rollouts", "b", obj{"release": exposed("b", "")})
			must(c.T, c.steady())
			c.expectVisibility("private again", "b", wirePrivate)
			c.try("granted", "/rollbacks", "x", 422, "EXPOSURE_UNSUPPORTED", obj{"revision_id": first})
			c.try("denied", "/rollbacks", "x", 403, "PERMISSION_DENIED", obj{"revision_id": first})
			c.expectVisibility("rollback refused", "b", wirePrivate)
		})
	})

	t.Run("the slot becomes private before the switch", func(t *testing.T) {
		eachPublic(t, func(c *cloud) {
			c.try("granted", "/rollouts", "b", 202, "", obj{"release": exposed("b", wirePublic)})
			c.approveVisibility(domain.VisibilityInternalPrivate)
			_ = c.steady()
			c.ended("FAILED", "ROUTE_READBACK_MISMATCH")
			c.expectWithdrawn("before the switch")
		})
	})

	t.Run("the route drifts", func(t *testing.T) {
		for name, drift := range map[string]func(route obj){
			"listener": func(r obj) { r["listener"].(obj)["bind"].(obj)["scope"] = "BIND_SCOPE_PUBLIC" },
			"host":     func(r obj) { r["listener"].(obj)["match"].(obj)["host"] = "other.example" },
			"access":   func(r obj) { r["access"].(obj)["mode"] = "ROUTE_ACCESS_MODE_GATEHOUSE_SIGN_IN" },
		} {
			t.Run(name, func(t *testing.T) {
				eachPublic(t, func(c *cloud) {
					c.pylon.edit(func() { drift(c.pylon.route) })
					_ = c.steady()
					c.expectWithdrawn("in service")
					c.try("granted", "/rollouts", "b", 202, "", obj{"release": exposed("b", wirePublic)})
					_ = c.steady()
					c.ended("FAILED", "ROUTE_READBACK_MISMATCH")
					c.expectWithdrawn("before the switch")
				})
			})
		}
	})

	t.Run("a private slot", func(t *testing.T) {
		eachCloud(t, func(c *cloud) { // neither the slot nor the release says anything
			first := c.active()
			c.expectVisibility("by default", "a", wirePrivate)
			c.approveVisibility(domain.VisibilityInternalPrivate)
			c.try("granted", "/rollouts", "x", 422, "EXPOSURE_UNSUPPORTED", obj{"release": exposed("b", wirePublic)})
			c.try("denied", "/rollouts", "x", 403, "PERMISSION_DENIED", obj{"release": exposed("b", wirePublic)})
			c.try("denied", "/rollouts", "b", 202, "", obj{"release": exposed("b", wirePrivate)})
			must(c.T, c.steady())
			c.expectVisibility("rollout", "b", wirePrivate)

			c.approveVisibility(domain.VisibilityExternalPublic)
			_ = c.steady()
			c.expectWithdrawn("once the slot is public")
			c.try("granted", "/rollbacks", "x", 422, "EXPOSURE_UNSUPPORTED", obj{"revision_id": first})
			c.try("granted", "/rollouts", "c", 202, "", obj{"release": exposed("c", wirePublic)})
			must(c.T, c.steady())
			c.expectVisibility("public", "c", wirePublic)
		})
	})

	// An Embedded Fort has no ingress at all, whoever asks and whatever is approved.
	t.Run("embedded", func(t *testing.T) {
		t.Parallel()
		eachEngine(t, func(s *service, _ *enginetest.Engine) {
			o := operator(s.factory, s.nexus)
			o.Settings = nil
			publishers(&o)
			o.Enrollments[0].IngressSlots = []domain.IngressSlot{{Name: "main", EndpointSource: "starport", RouteID: "rt_1", EndpointID: "ep_1",
				Host: "wiki.example", Visibility: domain.VisibilityExternalPublic, ProxySources: []string{"10.0.0.5"},
				Listener: domain.Listener{Scope: domain.ScopePrivate, Address: "10.0.0.5", Protocol: domain.ProtocolHTTPS, Port: 443},
				Access:   domain.Access{Mode: domain.AccessOpen, PolicyRef: "pol_app"}}}
			must(s.T, s.store.ApplyOperator(s.Context(), o))
			for _, who := range []string{"granted", "denied"} {
				r := release(web("a", "v1"))
				r["ingress"] = exposed("a", wirePublic)["ingress"]
				if out := s.refused(400, "INVALID_ARGUMENT", who, "prj_a/installations", createBody("x", r)); out["field"] != "release.ingress" {
					s.Errorf("%s: got %v", who, out)
				}
			}
			if all, _ := s.api(200, "ann", "GET", "prj_a/installations", nil)["installations"].([]any); len(all) > 0 {
				s.Errorf("it recorded %v", all)
			}
			s.deployed(release(web("a", "v1"))) // without an ingress it is as before
		})
	})
}
