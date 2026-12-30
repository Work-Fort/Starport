// SPDX-License-Identifier: Apache-2.0

package main

import (
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Starport/internal/domain"
	"github.com/Work-Fort/Starport/internal/infra/sqlstore"
)

// vanish has the VM of a component disappear, as if someone else had deleted it.
func (n *fakeNexus) vanish(t *testing.T, component string) *fakeVM {
	t.Helper()
	n.mu.Lock()
	defer n.mu.Unlock()
	for name, vm := range n.vms {
		if vm.request["labels"].(obj)["starport.component"] == component {
			delete(n.vms, name)
			return vm
		}
	}
	t.Fatalf("there is no VM of %s", component)
	return nil
}

// end has the VM of a component stop, as for the maintenance of a host.
func (n *fakeNexus) end(component string) (ended *fakeVM) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, vm := range n.vms {
		if vm.request["labels"].(obj)["starport.component"] == component {
			vm.state, vm.healthy, vm.files = "stopped", false, nil
			ended = vm
		}
	}
	return ended
}

func (s *service) generation(path, want string) {
	s.Helper()
	if i := s.api(200, "ann", "GET", path, nil); i["generation"] != want {
		s.Errorf("it is at generation %v, want %s", i["generation"], want)
	}
}

// hour sets the clock to the start of the nth hour after this one.
func hour(n int) time.Time { return time.Now().Truncate(time.Hour).Add(time.Duration(n) * time.Hour) }

func TestALostVMIsReplaced(t *testing.T) {
	for name, r := range map[string]func() obj{
		"one component": func() obj { return release(web("a", "v1")) },
		"two":           func() obj { return release(web("a", "v1"), backend("api", "a")) },
	} {
		t.Run(name, func(t *testing.T) {
			eachService(t, func(s *service) {
				path := s.deployed(r())
				before := s.nexus.running(s.T)
				lost := s.nexus.vanish(s.T, "web")
				// The pass that finds it submits the start, and has nothing to complain about.
				must(s.T, s.Maintain(s.Context()))
				s.generation(path, "2")
				must(s.T, s.settle())
				s.generation(path, "2")
				after := s.nexus.running(s.T)
				if len(after) != len(before) || len(s.nexus.vms) != len(before) {
					s.Fatalf("%d VMs run of %d, want %d", len(after), len(s.nexus.vms), len(before))
				}
				id := strings.TrimPrefix(path, "prj_a/installations/")
				front := after[id+"/web"]
				if front.files["tls.key"] != "256:"+secretValue {
					s.Errorf("the secret files are %v", front.files)
				}
				for component, vm := range after {
					if vm.id == lost.id || vm.id == before[component].id || vm.told["STARPORT_HOST_WEB"] != front.ip {
						s.Errorf("%s is %s and is told %v", component, vm.id, vm.told)
					}
					if back := after[id+"/api"]; back != nil && vm.told["STARPORT_HOST_API"] != back.ip {
						s.Errorf("%s is told %v", component, vm.told)
					}
				}
				op := s.api(200, "ann", "GET", path+"/operations", nil)["operations"].([]any)[0].(obj)
				if op["state"] != "OPERATION_STATE_SUCCEEDED" {
					s.Errorf("the operation is %v", op)
				}
				// Losing the next one in the same hour is another matter.
				s.nexus.vanish(s.T, "web")
				must(s.T, s.settle())
				s.generation(path, "3")
			})
		})
	}
}

// TestAFailedRecoveryIsNotRepeatedAtOnce: each makes a generation, so there is one an hour.
func TestAFailedRecoveryIsNotRepeatedAtOnce(t *testing.T) {
	eachService(t, func(s *service) {
		path := s.deployed(release(web("a", "v1"), backend("api", "a")))
		s.clock = hour(1)
		s.nexus.sick = true
		s.nexus.vanish(s.T, "web")
		must(s.T, s.settle())
		s.clock = s.clock.Add(3 * time.Minute)
		if err := s.Pass(s.Context()); !errors.Is(err, domain.ErrStartupTimeout) {
			s.Fatalf("got %v", err)
		}
		for range 3 {
			if err := s.settle(); !errors.Is(err, domain.ErrNotFound) {
				s.Errorf("got %v", err)
			}
			s.clock = s.clock.Add(10 * time.Minute)
		}
		s.generation(path, "2")
		// The one that is left goes on, and the failed ones are removed.
		if len(s.nexus.running(s.T)) != 1 || len(s.nexus.vms) != 1 {
			s.Errorf("%d VMs are left", len(s.nexus.vms))
		}
		s.nexus.sick = false
		s.restart()
		s.clock = hour(2)
		must(s.T, s.settle())
		s.generation(path, "3")
		if len(s.nexus.running(s.T)) != 2 || len(s.nexus.vms) != 2 {
			s.Errorf("%d VMs are left", len(s.nexus.vms))
		}
	})
}

func TestALostVMThatIsNotWanted(t *testing.T) {
	change := func(route string) func(s *service, path string) {
		return func(s *service, path string) {
			s.api(202, "ann", "POST", path+route, obj{"idempotency_key": "s", "expected_generation": 1})
		}
	}
	for name, c := range map[string]struct {
		do         func(s *service, path string)
		generation string
		want       error
	}{
		"stopped":     {change("/stop"), "2", nil},
		"uninstalled": {change("/uninstall"), "2", nil},
		"revoked": {func(s *service, _ string) {
			driver := "sqlite"
			if sqlstore.IsPostgres(s.db) {
				driver = "pgx"
			}
			db, err := sql.Open(driver, s.db)
			must(s.T, err)
			defer func() { must(s.T, db.Close()) }()
			_, err = db.ExecContext(s.Context(), `UPDATE enrollments SET installation_id = '' WHERE id = 'enr_a'`)
			must(s.T, err)
		}, "1", domain.ErrPermissionDenied},
	} {
		t.Run(name, func(t *testing.T) {
			eachService(t, func(s *service) {
				o := operator(s.factory, s.nexus)
				o.Grants = append(o.Grants, domain.Grant{Principal: "user:ann", ProjectID: "prj_a", Permission: domain.PermissionAdmin})
				must(s.T, s.store.ApplyOperator(s.Context(), o))
				path := s.deployed(release(web("a", "v1")))
				made := s.nexus.made
				c.do(s, path)
				s.nexus.vanish(s.T, "web")
				if err := s.settle(); !errors.Is(err, c.want) {
					s.Errorf("got %v", err)
				}
				s.generation(path, c.generation)
				if s.nexus.made != made || len(s.nexus.vms) != 0 {
					s.Errorf("%d VMs were made", s.nexus.made-made)
				}
			})
		})
	}
}

func TestAStoppedVMIsStartedAgain(t *testing.T) {
	eachService(t, func(s *service) {
		path := s.deployed(release(web("a", "v1"), backend("api", "a")))
		made := s.nexus.made
		front, back := s.nexus.end("web"), s.nexus.end("api")
		must(s.T, s.settle())
		if front.state != "running" || back.state != "running" || front.starts != 2 || back.starts != 2 || s.nexus.made != made {
			s.Errorf("they are %s and %s after %d and %d starts", front.state, back.state, front.starts, back.starts)
		}
		if front.files["tls.key"] != "256:"+secretValue {
			s.Errorf("the secret files are %v", front.files)
		}
		s.generation(path, "1")

		s.api(202, "ann", "POST", path+"/stop", obj{"idempotency_key": "s", "expected_generation": 1})
		s.nexus.end("web")
		must(s.T, s.settle())
		if front.starts != 2 || len(s.nexus.vms) != 0 {
			s.Errorf("%d starts, %d VMs are left", front.starts, len(s.nexus.vms))
		}
	})
}

func TestTheTrafficMovesToTheReplacement(t *testing.T) {
	for _, component := range []string{"web", "api"} {
		t.Run(component, func(t *testing.T) {
			eachCloud(t, func(c *cloud) {
				was := c.pylon.serves()
				c.nexus.vanish(c.T, component)
				must(c.T, c.steady())
				c.expect("replaced", "a")
				c.generation(c.path, "2")
				c.migrations(1)
				if c.pylon.serves() == was {
					c.Error("the traffic goes where it went")
				}
			})
		})
	}
}

// TestAFailedRecoveryLeavesNothing: without the VM that served, the candidates of a
// recovery that failed can only go once the endpoint is withdrawn.
func TestAFailedRecoveryLeavesNothing(t *testing.T) {
	eachCloud(t, func(c *cloud) {
		c.clock = hour(1)
		c.onNexus(func() { c.nexus.sick = true })
		c.nexus.vanish(c.T, "web")
		for range 12 { // 22 minutes
			_ = c.step()
		}
		c.ended("FAILED", "COMPONENT_NOT_READY")
		c.generation(c.path, "2")
		if len(c.nexus.running(c.T)) != 1 || len(c.nexus.vms) != 1 || c.pylon.serves() != "" {
			c.Errorf("%d VMs are left, %q is served", len(c.nexus.vms), c.pylon.serves())
		}
		c.onNexus(func() { c.nexus.sick = false })
		c.clock = hour(2)
		var err error
		for range 12 {
			err = c.step()
		}
		must(c.T, err)
		c.expect("recovered", "a")
		c.generation(c.path, "3")
	})
}

func TestTheReplacementGetsItsOwnCertificate(t *testing.T) {
	eachAppCloud(t, func(a *appCloud) {
		first := a.node.only()
		a.nexus.vanish(a.T, "web")
		must(a.T, a.steady())
		a.expect("replaced", "a")
		a.trusted(true)
		if second := a.node.only(); second.id == first.id || second.vm == first.vm {
			a.Error("the old drive is used again")
		}
		if list := a.enrollments(); len(list) != 2 || list[0].Status != domain.UpstreamRetired || list[1].Status != domain.UpstreamIssued {
			a.Errorf("the enrollments are %+v", list)
		}
	})
}
