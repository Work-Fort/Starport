// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"maps"
	"strings"
	"testing"

	"github.com/Work-Fort/Starport/internal/domain"
)

// stranger puts a VM on network that Starport didn't make for it.
func (n *fakeNexus) stranger(network obj) func(labels obj) {
	return func(labels obj) {
		n.foreign = []obj{{"id": "vm_x", "name": "x", "state": "running", "network_id": network["id"], "labels": labels}}
	}
}

// networks returns those of the installation. Both are there once it was deployed.
func (c *cloud) networks() (app, restore obj) {
	c.Helper()
	for name, n := range c.nexus.networks {
		if strings.HasSuffix(name, "-restore") {
			restore = n
		} else {
			app = n
		}
	}
	if len(c.nexus.networks) != 2 || app == nil || restore == nil {
		c.Fatalf("the networks are %v", c.nexus.networks)
	}
	return app, restore
}

func (c *cloud) onNexus(change func()) {
	c.nexus.mu.Lock()
	defer c.nexus.mu.Unlock()
	change()
}

func TestTheNetworksAreClosed(t *testing.T) {
	eachCloud(t, func(c *cloud) {
		app, restore := c.networks()
		for _, n := range []obj{app, restore} {
			if n["isolation"] != "strict" || n["vpn_expose"] != nil || n["firewall_rules"] != nil {
				c.Errorf("the network is %v", n)
			}
		}
		if app["cidr"] != "10.90.1.0/24" || restore["cidr"] != "10.90.3.0/24" {
			c.Errorf("the blocks are %v and %v", app["cidr"], restore["cidr"])
		}
	})
}

// TestNoRolloutOnAnOpenNetwork has a network of the right name that isn't as it has to
// be. It is neither taken nor changed.
func TestNoRolloutOnAnOpenNetwork(t *testing.T) {
	t.Parallel()
	for name, spoil := range spoiled {
		for _, which := range []string{"app", "restore"} {
			t.Run(name+" "+which, func(t *testing.T) {
				eachCloud(t, func(c *cloud) {
					network, restore := c.networks()
					if which == "restore" {
						network = restore
					}
					good := maps.Clone(network)
					c.onNexus(func() { spoil(network, c.nexus.stranger(network)) })
					made, starts, networks := c.nexus.made, c.starts(), len(c.nexus.networks)
					c.post("/rollouts", "r", obj{"release": full("b")})
					_ = c.steady()
					c.ended("FAILED", "PERMISSION_DENIED")
					if c.nexus.made != made || c.starts() != starts || len(c.nexus.networks) != networks {
						c.Error("something was made or started")
					}
					c.onNexus(func() {
						clear(network)
						maps.Copy(network, good)
						c.nexus.foreign = nil
					})
					c.post("/rollouts", "again", obj{"release": full("b")})
					must(c.T, c.steady())
					c.expect("again", "b")
				})
			})
		}
	}
}

func (c *cloud) starts() (n int) {
	c.onNexus(func() {
		for _, vm := range c.nexus.vms {
			n += vm.starts
		}
	})
	return n
}

// TestNothingIsRevivedOnAnOpenNetwork: a unit that lost its secrets isn't started again
// once its network has been opened.
func TestNothingIsRevivedOnAnOpenNetwork(t *testing.T) {
	eachCloud(t, func(c *cloud) {
		c.repairs = true
		network, _ := c.networks()
		starts := c.starts()
		c.onNexus(func() { network["isolation"] = "vpc" })
		c.nexus.restart()
		if err := c.steady(); !errors.Is(err, domain.ErrPermissionDenied) {
			c.Errorf("got %v", err)
		}
		if n := c.starts(); n != starts {
			c.Errorf("%d starts on an open network", n-starts)
		}
		c.onNexus(func() { network["isolation"] = "strict" })
		must(c.T, c.steady())
		c.expect("closed again", "a")
	})
}

// TestNothingStartsWithoutAddresses: names don't resolve on the network, so there is
// nothing to fall back to.
func TestNothingStartsWithoutAddresses(t *testing.T) {
	t.Parallel()
	for name, ip := range map[string]string{"none": "", "no address": "starport-api", "on another network": "10.90.2.7", "the network itself": "10.90.1.0", "IPv6": "fd00::7"} {
		for _, of := range []string{"component", "database"} {
			t.Run(name+" "+of, func(t *testing.T) {
				eachCloud(t, func(c *cloud) {
					starts := c.starts()
					c.onNexus(func() { c.nexus.noIP = of == "component" })
					c.post("/rollouts", "r", obj{"release": full("b")})
					var was string
					db := c.data.one("sp-db")
					if of == "database" {
						was, db.ip = db.ip, ip
					}
					for range 6 {
						_ = c.step()
						c.onNexus(func() {
							for _, vm := range c.nexus.vms {
								if vm.ip == "" {
									vm.ip = ip
								}
							}
						})
					}
					c.ended("BLOCKED", "UNAVAILABLE")
					if n := c.starts(); n != starts {
						c.Errorf("%d VMs were started", n-starts)
					}
					if of == "database" {
						db.ip = was
					}
					c.onNexus(func() {
						n := 100
						for _, vm := range c.nexus.vms {
							if n++; vm.starts == 0 {
								vm.ip = address(obj{"cidr": "10.90.1.0/24"}, n)
							}
						}
					})
					must(c.T, c.steady())
					c.expect("with addresses", "b")
				})
			})
		}
	}
}

// loseDatabase has the VM of the database disappear. Its next instance is elsewhere.
func (c *cloud) loseDatabase() {
	c.data.mu.Lock()
	defer c.data.mu.Unlock()
	for name, vm := range c.data.vms {
		if strings.HasPrefix(name, "sp-db") {
			c.data.driveOf(vm).vm = ""
			delete(c.data.vms, name)
		}
	}
}

// TestAReplacedDatabaseIsFound: what runs is told the new address by a restart, once.
func TestAReplacedDatabaseIsFound(t *testing.T) {
	for name, meanwhile := range map[string]func(c *cloud){
		"all run": func(*cloud) {},
		// Such as for want of the database. The runtime may start them again any time.
		"all have ended": func(c *cloud) {
			c.onNexus(func() {
				for _, vm := range c.nexus.vms {
					vm.state = "stopped"
				}
			})
		},
		"Starport restarts": func(c *cloud) { c.revive() },
	} {
		t.Run(name, func(t *testing.T) {
			eachCloud(t, func(c *cloud) {
				c.repairs = true
				before, starts, made := c.data.one("sp-db").ip, c.starts(), c.nexus.made
				c.loseDatabase()
				meanwhile(c)
				must(c.T, c.steady())
				if after := c.data.one("sp-db").ip; after == before {
					c.Fatal("the address is the same")
				}
				c.expect("replaced", "a")
				if n := c.starts() - starts; n != 2 || c.nexus.made != made {
					c.Errorf("%d starts for two components, %d new VMs", n, c.nexus.made-made)
				}
			})
		})
	}
}

// TestNoRestartWithoutAReason: if Nexus doesn't say what a component was told, that is no
// reason to restart it.
func TestNoRestartWithoutAReason(t *testing.T) {
	eachCloud(t, func(c *cloud) {
		c.onNexus(func() {
			for _, vm := range c.nexus.vms {
				vm.env = nil
			}
		})
		stops := c.nexus.count("/stop")
		if err := c.steady(); !errors.Is(err, domain.ErrUnavailable) {
			c.Errorf("got %v", err)
		}
		if c.nexus.count("/stop") != stops || len(c.nexus.running(c.T)) != 2 {
			c.Error("a component was stopped")
		}
	})
}
