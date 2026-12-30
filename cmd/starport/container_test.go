// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Work-Fort/Starport/internal/config"
	"github.com/Work-Fort/Starport/internal/domain"
	"github.com/Work-Fort/Starport/internal/infra/container"
	"github.com/Work-Fort/Starport/internal/infra/enginetest"
	"github.com/Work-Fort/Starport/internal/infra/secretfiles"
)

// eachEngine runs test on a Starport that has a container engine, and no Nexus.
func eachEngine(t *testing.T, test func(s *service, engine *enginetest.Engine)) {
	for name, podman := range map[string]bool{"docker": false, "podman": true} {
		t.Run(name, func(t *testing.T) {
			eachService(t, func(s *service) {
				engine := enginetest.New(s, podman)
				var err error
				s.engine, err = container.New(container.Options{Engine: engine.Endpoint}, secretfiles.New(s.dir))
				must(s.T, err)
				s.restart()
				o := operator(s.factory, s.nexus)
				o.Settings.NexusURL, o.Settings.NexusCredential = "", ""
				o.Grants[0].Permission = domain.PermissionAdmin // for an uninstall
				must(s.T, s.store.ApplyOperator(s.Context(), o))
				test(s, engine)
			})
		})
	}
}

// containers returns the state of each container by the image's digest.
func containers(engine *enginetest.Engine) map[string]string {
	engine.Lock()
	defer engine.Unlock()
	out := map[string]string{}
	for _, c := range engine.Containers {
		repository, d, _ := strings.Cut(c.Request.Image, "@sha256:")
		out[repository[strings.LastIndex(repository, "/")+1:]+"@"+d[:1]] = c.State
	}
	return out
}

// TestAnInstallationOnAContainerEngine takes one through its life by the same API.
func TestAnInstallationOnAContainerEngine(t *testing.T) {
	t.Parallel()
	eachEngine(t, func(s *service, engine *enginetest.Engine) {
		expect := func(when string, want map[string]string) {
			s.Helper()
			got := containers(engine)
			for name, state := range want {
				if got[name] != state {
					s.Errorf("%s: %s is %q, want %q", when, name, got[name], state)
				}
			}
			if len(got) != len(want) {
				s.Errorf("%s: there are %v", when, got)
			}
		}
		path := s.deployed(release(web("a", "v1"), backend("api", "a")))
		expect("created", map[string]string{"web@a": "running", "api@a": "running"})
		engine.Lock()
		for _, c := range engine.Containers {
			env := strings.Join(c.Request.Env, " ")
			if !strings.Contains(env, "STARPORT_HOST_API=10.90.1.") || strings.Contains(env, secretValue) {
				s.Errorf("the variables of %s are %s", c.Name, env)
			}
		}
		engine.Unlock()

		s.rollout(path, "next", 1, release(web("b", "v2"), backend("api", "a")))
		must(s.T, s.settle())
		expect("rolled out", map[string]string{"web@b": "running", "api@a": "running"})

		// One that has gone is made again.
		engine.Lock()
		for id, c := range engine.Containers {
			if strings.Contains(c.Request.Image, "web") {
				delete(engine.Containers, id)
			}
		}
		engine.Unlock()
		must(s.T, s.settle())
		expect("healed", map[string]string{"web@b": "running", "api@a": "running"})

		generation := s.api(200, "ann", "GET", path, nil)["generation"]
		s.api(202, "ann", "POST", path+"/stop", obj{"idempotency_key": "stop", "expected_generation": generation})
		must(s.T, s.settle())
		if i := s.api(200, "ann", "GET", path, nil); i["lifecycle_state"] != "INSTALLATION_LIFECYCLE_STATE_STOPPED" {
			s.Errorf("after a stop it is %v", i)
		}
		for name, state := range containers(engine) {
			if state == "running" {
				s.Errorf("%s runs after a stop", name)
			}
		}

		generation = s.api(200, "ann", "GET", path, nil)["generation"]
		s.api(202, "ann", "POST", path+"/uninstall", obj{"idempotency_key": "uninstall", "expected_generation": generation})
		must(s.T, s.settle())
		expect("uninstalled", nil)
		engine.Lock()
		defer engine.Unlock()
		if len(engine.Networks)+len(engine.Volumes) > 0 {
			s.Errorf("an uninstall left the networks %v and volumes %v", engine.Networks, engine.Volumes)
		}
	})
}

// TestTheContainerRuntimeRefusesADatabase checks that nothing of the request is recorded.
func TestTheContainerRuntimeRefusesADatabase(t *testing.T) {
	t.Parallel()
	eachEngine(t, func(s *service, engine *enginetest.Engine) {
		for field, value := range map[string]any{
			"database": obj{"engine_version": "17", "image": obj{"factory_repository_id": "postgres", "digest": digest("a")}, "storage_gib": 20,
				"resources": obj{"cores": 1, "memory_mib": 512}, "role_name": "app", "credential_ref_id": "sec_tls", "credential_version": "v1"},
			"ingress": []obj{{"ingress_slot": "main", "front_component": "web", "front_port": "http", "app_native_auth": true, "preserve_host": true}},
		} {
			r := release(web("a", "v1"))
			r[field] = value
			out := s.api(400, "ann", "POST", "prj_a/installations", createBody("create-"+field, r))
			if text := fmt.Sprint(out); !strings.Contains(text, "only Nexus") {
				s.Errorf("%s: the answer doesn't say why: %s", field, text)
			}
		}
		if all := s.api(200, "ann", "GET", "prj_a/installations", nil)["installations"]; all != nil && len(all.([]any)) > 0 {
			s.Errorf("it recorded %v", all)
		}
	})
}

func TestNexusSettingsAreOnlyOptionalOnAContainerEngine(t *testing.T) {
	t.Parallel()
	document := `{"settings": {"factory_url": "https://factory.example", "registry_host": "factory.example"}}`
	for kind, ok := range map[string]bool{config.RuntimeNexus: false, config.RuntimeContainer: true} {
		cfg := &config.Config{DB: filepath.Join(t.TempDir(), "s.db"), Runtime: config.Runtime{Kind: kind}}
		if err := applyOperator(t.Context(), cfg, strings.NewReader(document)); (err == nil) != ok {
			t.Errorf("%s: got %v", kind, err)
		}
	}
}
