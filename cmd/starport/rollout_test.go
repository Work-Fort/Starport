// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Work-Fort/Starport/internal/domain"
	"github.com/Work-Fort/Starport/internal/infra/dbtest"
)

// gateway is a Pylon with one route and one endpoint.
type gateway struct {
	mu       sync.Mutex
	route    obj
	endpoint obj
	revision int
	down     bool
	patches  int
	before   func() // runs before a change is looked at
	after    func() // runs after a change
}

func (g *gateway) address() string {
	a, _ := g.endpoint["address"].(obj)
	if a == nil || g.endpoint["state"] == "ENDPOINT_STATE_STOPPED" {
		return ""
	}
	return fmt.Sprintf("%v:%v", a["host"], a["port"])
}

// serves returns the address that callers reach, or nothing.
func (g *gateway) serves() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.endpoint["disabled"] == true {
		return ""
	}
	return g.address()
}

func (g *gateway) edit(change func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	change()
	g.revision++
}

// cloud is everything around Starport: the Nexus of the components, the one with the
// drives, Pylon and Factory. It outlives Starport, which can be cut off after any
// change that it made there.
type cloud struct {
	*service
	pylon *gateway
	data  *dbNexus
	path  string

	mu      sync.Mutex
	changes []string // all that Starport made outside
	cutAt   int      // Starport ends right after this one, before it hears of it
	kill    context.CancelFunc
	ctx     context.Context
	dead    bool
	jobExit obj // how jobs end; nil: they go on
}

// changed counts a change outside, and ends Starport if it is the one to do so after.
func (c *cloud) changed(what string) {
	c.mu.Lock()
	c.changes = append(c.changes, what)
	cut := len(c.changes) == c.cutAt
	if cut {
		c.dead = true
		c.kill()
	}
	c.mu.Unlock()
	if cut {
		panic(http.ErrAbortHandler)
	}
}

func (c *cloud) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.changes)
}

// reply runs a handler and counts its change if there was one.
func (c *cloud) reply(w http.ResponseWriter, r *http.Request, h http.Handler) {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if r.Method != http.MethodGet && rec.Code < 300 && !strings.HasSuffix(r.URL.Path, "/exec") {
		c.changed(r.Method + " " + r.URL.Path)
	}
	w.WriteHeader(rec.Code)
	_, _ = w.Write(rec.Body.Bytes())
}

func (c *cloud) serveNexus(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(strings.NewReader(string(raw)))
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/"), "/")
	n := c.nexus
	switch {
	case r.URL.Path == "/v1/node/publish":
		n.mu.Lock()
		ports := []obj{}
		for _, vm := range n.vms {
			if vm.request["endpoints"] != nil {
				ports = append(ports, obj{"vm_id": vm.id, "endpoint": "http", "address": vm.host})
			}
		}
		n.mu.Unlock()
		_ = json.NewEncoder(w).Encode(obj{"settings": obj{"allowed_sources": []string{"10.0.0.5/32", "fd00::5"}}, "ports": ports})
		return
	case parts[0] == "networks" && len(parts) == 2 && strings.HasPrefix(parts[1], "net_"):
		n.mu.Lock()
		found := n.networks[strings.TrimPrefix(parts[1], "net_")]
		n.mu.Unlock()
		if found == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(found)
		return
	}
	ofApp := parts[0] == "networks" || r.URL.Path == "/v1/keyed/vms" && strings.Contains(string(raw), `"name":"starport-`)
	if parts[0] == "vms" {
		n.mu.Lock()
		for name, vm := range n.vms {
			if name != parts[1] && vm.id != parts[1] {
				continue
			}
			ofApp = true
			if len(parts) > 2 && parts[2] == "stop" || r.Method == http.MethodDelete {
				if c.pylon.serves() == vm.host {
					c.Errorf("%s %s while traffic goes there", r.Method, name)
				}
			}
		}
		n.mu.Unlock()
		ofApp = ofApp || strings.HasPrefix(parts[1], "starport-")
	}
	if ofApp {
		c.reply(w, r, n.handler())
		return
	}
	c.reply(w, r, c.data)
}

func (n *fakeNexus) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body obj
		_ = json.NewDecoder(r.Body).Decode(&body)
		n.mu.Lock()
		defer n.mu.Unlock()
		if n.down {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		status, out := n.handle(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), r.Method+" "+r.URL.Path, r, body)
		w.WriteHeader(status)
		if out != nil {
			_ = json.NewEncoder(w).Encode(out)
		}
	})
}

func (c *cloud) servePylon(w http.ResponseWriter, r *http.Request) {
	g := c.pylon
	if r.Method == http.MethodPatch && g.before != nil {
		g.before()
	}
	g.mu.Lock()
	answer := func(status int, v obj) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	patched := false
	func() {
		defer g.mu.Unlock()
		if g.down {
			answer(http.StatusBadGateway, obj{})
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/routes/rt_1":
			answer(200, obj{"route": g.route})
		case "GET /v1/endpoints/ep_1":
			e := maps.Clone(g.endpoint)
			e["revision"] = strconv.Itoa(g.revision)
			answer(200, obj{"endpoint": e})
		case "PATCH /v1/endpoints/ep_1":
			var in obj
			_ = json.NewDecoder(r.Body).Decode(&in)
			if in["base_revision"] != strconv.Itoa(g.revision) {
				answer(409, obj{"code": "stale_revision"})
				return
			}
			if g.endpoint["disabled"] == true {
				c.Error("Starport writes over an operator's disable")
			}
			to := in["endpoint"].(obj)
			g.endpoint["state"], g.endpoint["protocol"], g.endpoint["address"] = to["state"], to["protocol"], to["address"]
			g.revision++
			g.patches++
			patched = true
		default:
			c.Errorf("Starport called Pylon: %s %s", r.Method, r.URL.Path)
			answer(404, obj{})
		}
	}()
	if patched {
		if g.after != nil {
			g.after()
		}
		c.changed("PATCH endpoint")
		g.mu.Lock()
		defer g.mu.Unlock()
		answer(200, obj{"endpoint": obj{"endpoint_id": "ep_1", "revision": strconv.Itoa(g.revision)}})
	}
}

func openRoute() obj {
	return obj{"id": "rt_1", "project_id": "prj_a", "revision": "7", "status": obj{"state": "ROUTE_STATE_ACTIVE"},
		"listener": obj{"bind": obj{"scope": "BIND_SCOPE_PRIVATE", "address": "10.0.0.5"}, "protocol": "ROUTE_PROTOCOL_HTTPS", "port": 443,
			"match": obj{"host": "wiki.example", "path_prefix": "/"}, "tls_mode": "TLS_MODE_TERMINATE"},
		"upstream": obj{"service_endpoint": obj{"endpoint_id": "ep_1", "preserve_host": true}},
		"access":   obj{"mode": "ROUTE_ACCESS_MODE_OPEN", "policy_ref": "pol_app"}}
}

func jobRef(d string) domain.ImageRef {
	return domain.ImageRef{Repository: "migrate", Digest: digest(d)}
}

// cloudOperator allows the installation wiki everything that full asks for.
func (c *cloud) operator() domain.Operator {
	o := operator(c.factory, c.nexus)
	o.Settings.NexusURL, o.Settings.PylonURL = c.nexus.url, c.pylon.route["url"].(string)
	o.Settings.Nodes = map[string]string{"node_1": c.nexus.url}
	o.Grants = append(o.Grants, domain.Grant{Principal: "user:ann", ProjectID: "prj_a", Permission: domain.PermissionAdmin},
		domain.Grant{Principal: "user:ann", ProjectID: "prj_a", Permission: domain.PermissionRunJob})
	o.SecretGrants = append(o.SecretGrants, domain.SecretGrant{Principal: "user:ann", Ref: "sec_db"})
	e := &o.Enrollments[0]
	e.Secrets, e.RestoreCIDR = append(e.Secrets, "sec_db"), "10.90.3.0/24"
	e.IngressSlots = []domain.IngressSlot{{Name: "main", EndpointSource: "starport", RouteID: "rt_1", EndpointID: "ep_1", Host: "wiki.example",
		Listener: domain.Listener{Scope: domain.ScopePrivate, Address: "10.0.0.5", Protocol: domain.ProtocolHTTPS, Port: 443},
		Access:   domain.Access{Mode: domain.AccessOpen, PolicyRef: "pol_app"}, ProxySources: []string{"10.0.0.5", "fd00::5"}}}
	for _, d := range []string{"a", "b", "c"} {
		for _, p := range []domain.JobPurpose{domain.JobMigration, domain.JobBootstrap} {
			for _, v := range []string{"v1", "v2"} {
				e.Jobs = append(e.Jobs, domain.JobApproval{Purpose: p, Image: jobRef(d), Network: e.NetworkCIDR, Secrets: []domain.SecretVersion{{Ref: "sec_db", Version: v}}})
			}
		}
	}
	return o
}

func newCloud(t *testing.T, db string) *cloud {
	s := &service{T: t, db: db, dir: t.TempDir(), factory: newFactory(t), nexus: newNexus(t), clock: time.Now()}
	data, _ := startNexus(t)
	data.n = 1000 // IDs apart from those of the components
	c := &cloud{service: s, data: data, jobExit: obj{"exit_reason": "exited", "last_exit_code": 0, "started_at": "x"},
		pylon: &gateway{route: openRoute(), revision: 3, endpoint: obj{"endpoint_id": "ep_1", "project_id": "prj_a", "source": "starport",
			"source_ref": "", "protocol": "ROUTE_PROTOCOL_HTTP", "state": "ENDPOINT_STATE_STOPPED"}}}
	for name, h := range map[string]http.HandlerFunc{"nexus": c.serveNexus, "pylon": c.servePylon} {
		server := httptest.NewUnstartedServer(h)
		server.Config.ErrorLog = nil
		server.Start()
		t.Cleanup(server.Close)
		if name == "nexus" {
			s.nexus.url = server.URL
		} else {
			c.pylon.route["url"] = server.URL
		}
	}
	for name, content := range map[string]string{"credentials/nexus": "nexus-token", "credentials/pull": "pull-token", "credentials/pin-a": "pin-a-token",
		"credentials/pin-b": "pin-b-token", "secrets/sec_tls/v1": secretValue, "secrets/sec_db/v1": "hunter2-db-one", "secrets/sec_db/v2": "hunter2-db-two"} {
		c.write(name, content)
	}
	s.factory.grants = map[string]string{"pull-token": "read", "pin-a-token": "wiki.", "pin-b-token": "blog."}
	for _, repo := range []string{"web", "api", "cache", "postgres", "migrate"} {
		for _, d := range []string{"a", "b", "c"} {
			s.factory.images[repo+"@"+digest(d)] = true
		}
	}
	s.factory.lose = func(call string) bool {
		if strings.HasPrefix(call, "GET") {
			return false
		}
		s.factory.mu.Unlock()
		defer s.factory.mu.Lock()
		c.changed(call)
		return false
	}
	c.revive()
	t.Cleanup(func() { must(t, c.store.Close()) })
	must(t, c.store.ApplyOperator(t.Context(), c.operator()))
	return c
}

func (c *cloud) write(name, content string) {
	file := filepath.Join(c.dir, name)
	must(c.T, os.MkdirAll(filepath.Dir(file), 0o700))
	must(c.T, os.WriteFile(file, []byte(content), 0o600))
}

// revive starts Starport, with nothing but its database.
func (c *cloud) revive() {
	c.mu.Lock()
	c.ctx, c.kill = context.WithCancel(c.Context())
	c.dead = false
	c.mu.Unlock()
	if c.store != nil {
		c.restart()
		return
	}
	c.open()
}

// step lets Starport look at everything once, and then the world go on.
func (c *cloud) step() error {
	err := c.Pass(c.ctx)
	for _, next := range []func(context.Context) error{c.Maintain, c.worker.Pass} {
		if e := next(c.ctx); err == nil {
			err = e
		}
	}
	c.mu.Lock()
	dead := c.dead
	c.mu.Unlock()
	if dead {
		c.revive()
	}
	c.nexus.tick()
	c.data.mu.Lock()
	for name, vm := range c.data.vms {
		if strings.HasPrefix(name, "sp-job") && vm.state == "running" && c.jobExit != nil {
			vm.state, vm.exit = "stopped", c.jobExit
		}
	}
	c.data.mu.Unlock()
	c.clock = c.clock.Add(time.Minute)
	return err
}

// steady steps until nothing is changed any more, and returns the last error.
func (c *cloud) steady() (err error) {
	quiet := 0
	c.clock = time.Now() // the store records the real time
	for n := 0; n < 80 && quiet < 6; n++ {
		before := c.count()
		err = c.step()
		if quiet++; c.count() != before {
			quiet = 0
		}
	}
	return err
}

// full is a release with everything: a front, a backend, a database, a migration and
// an ingress.
func full(d string, more ...obj) obj {
	file := []obj{{"filename": "db-password", "ref_id": "sec_db", "version": "v1", "uid": 1000}}
	api := backend("api", d)
	api["secret_files"] = file
	return obj{"components": append([]obj{web(d, "v1"), api}, more...),
		"database": obj{"engine_version": "17", "image": obj{"factory_repository_id": "postgres", "digest": digest("a")}, "storage_gib": 20,
			"resources": obj{"cores": 1, "memory_mib": 512}, "role_name": "app", "credential_ref_id": "sec_db", "credential_version": "v1"},
		"ingress": []obj{{"ingress_slot": "main", "front_component": "web", "front_port": "http", "app_native_auth": true, "preserve_host": true}},
		"pre_switch_job": obj{"name": "migrate", "image": obj{"factory_repository_id": "migrate", "digest": digest(d)},
			"resources": obj{"cores": 1, "memory_mib": 256}, "secret_files": file, "max_duration_sec": 3600},
		"migration_compatibility": "MIGRATION_COMPATIBILITY_COMPATIBLE_BACKWARD", "schema_version": d}
}

func (c *cloud) install(r obj) {
	c.Helper()
	c.path = c.create(r)
	c.pylon.edit(func() { c.pylon.endpoint["source_ref"] = strings.TrimPrefix(c.path, "prj_a/installations/") })
}

func (c *cloud) post(route, key string, more obj) obj {
	c.Helper()
	i := c.api(200, "ann", "GET", c.path, nil)
	generation, _ := strconv.Atoi(i["generation"].(string))
	body := obj{"idempotency_key": key, "expected_generation": generation}
	maps.Copy(body, more)
	return c.api(202, "ann", "POST", c.path+route, body)
}

// expect compares what is there with the active revision, all of whose images have
// digest d. Without d nothing may run.
func (c *cloud) expect(when, d string) {
	c.Helper()
	i := c.api(200, "ann", "GET", c.path, nil)
	running := c.nexus.running(c.T)
	c.nexus.mu.Lock()
	all := len(c.nexus.vms)
	c.nexus.mu.Unlock()
	c.data.mu.Lock()
	servers, drives, jobs := 0, 0, map[string]int{}
	for name, vm := range c.data.vms {
		if strings.HasPrefix(name, "sp-db") && vm.state == "running" {
			servers++
		}
		if strings.HasPrefix(name, "sp-job") {
			jobs[name] += vm.started
		}
	}
	drives = len(c.data.drives)
	conflicts := c.data.conflicts
	c.data.mu.Unlock()
	for name, n := range jobs {
		if n != 1 {
			c.Errorf("%s: job %s ran %d times", when, name, n)
		}
	}
	if conflicts > 0 || drives != 1 {
		c.Errorf("%s: %d drives, and a second writer was refused %d times", when, drives, conflicts)
	}
	if d == "" {
		if len(running) > 0 || all > 0 || servers > 0 || c.pylon.serves() != "" {
			c.Errorf("%s: %d VMs, %d run, %d databases, %q is served", when, all, len(running), servers, c.pylon.serves())
		}
		return
	}
	if servers != 1 {
		c.Errorf("%s: %d databases run", when, servers)
	}
	binding := obj{}
	if list, _ := i["ingress"].([]any); len(list) == 1 {
		binding = list[0].(obj)
	}
	front := running[strings.TrimPrefix(c.path, "prj_a/installations/")+"/web"]
	if front == nil || c.pylon.serves() != front.host || binding["state"] != "INGRESS_BINDING_STATE_BOUND" || binding["revision_id"] != i["active_revision_id"] {
		c.Errorf("%s: %q is served, bound is %v, active is %v", when, c.pylon.serves(), binding, i["active_revision_id"])
	}
	if len(running) != all {
		c.Errorf("%s: %d VMs run of %d", when, len(running), all)
	}
	api := running[strings.TrimPrefix(c.path, "prj_a/installations/")+"/api"]
	for _, vm := range running {
		if !strings.HasSuffix(vm.request["image"].(string), digest(d)) {
			c.Errorf("%s: %v runs", when, vm.request["image"])
		}
		if vm != front && vm.request["endpoints"] != nil {
			c.Errorf("%s: %v listens on the host", when, vm.request["name"])
		}
		// Every component only knows those of its own revision.
		if api == nil || vm.request["env"].(obj)["STARPORT_HOST_API"] != api.request["name"] {
			c.Errorf("%s: %v is told %v", when, vm.request["name"], vm.request["env"])
		}
	}
}

// ended expects how the latest operation ended, or what it waits for.
func (c *cloud) ended(state, code string) obj {
	c.Helper()
	o := c.api(200, "ann", "GET", c.path+"/operations", nil)["operations"].([]any)[0].(obj)
	if o["state"] != "OPERATION_STATE_"+state || errorCode(o) != code {
		c.Errorf("%v: got %v %v, want %s %s", o["kind"], o["state"], o["error"], state, code)
	}
	return o
}

func pinsOf(d, was string, more map[string]string) map[string]string {
	out := map[string]string{"postgres/wiki.database.deployed": "a"}
	for _, p := range []string{"web/wiki.component.web.", "api/wiki.component.api.", "migrate/wiki.job.migrate."} {
		if d != "" {
			out[p+"deployed"] = d
		}
		if was != "" {
			out[p+"rollback"] = was
		}
	}
	maps.Copy(out, more)
	return out
}

// life is the whole life of an installation.
func life(c *cloud) {
	c.install(full("a", backend("cache", "a")))
	_ = c.steady()
	c.expect("deploy", "a")
	first := c.api(200, "ann", "GET", c.path, nil)["active_revision_id"]
	c.expectPins(pinsOf("a", "", map[string]string{"cache/wiki.component.cache.deployed": "a"}))
	c.post("/rollouts", "r", obj{"release": full("b")})
	_ = c.steady()
	c.expect("rollout", "b")
	c.expectPins(pinsOf("b", "a", map[string]string{"cache/wiki.component.cache.rollback": "a"}))
	c.post("/rollbacks", "b", obj{"revision_id": first})
	_ = c.steady()
	c.expect("rollback", "a")
	c.post("/stop", "s", nil)
	_ = c.steady()
	c.expect("stop", "")
	c.post("/start", "s", nil)
	_ = c.steady()
	c.expect("start", "a")
	c.post("/uninstall", "u", nil)
	_ = c.steady()
	c.expect("uninstall", "")
	c.expectPins(pinsOf("", "", nil))
	i := c.api(200, "ann", "GET", c.path, nil)
	if db := i["managed_database"].(obj); i["lifecycle_state"] != "INSTALLATION_LIFECYCLE_STATE_UNINSTALLED" || db["state"] != "DATABASE_STATE_RETAINED" || db["drive_ref"] == nil {
		c.Errorf("uninstalled: %v", i)
	}
	c.data.mu.Lock()
	defer c.data.mu.Unlock()
	if jobs := len(slices.Collect(maps.Keys(c.data.vms))); jobs != 2 {
		c.Errorf("%d migrations ran, want one for the deploy and one for the rollout", jobs)
	}
}

// TestStarportCanEndAfterEveryChange cuts Starport off after each change that it makes
// in Factory, Nexus and Pylon. The answer is lost with everything in memory.
func TestStarportCanEndAfterEveryChange(t *testing.T) {
	t.Parallel()
	out := logs(t)
	var total int
	t.Run("count", func(t *testing.T) {
		dbtest.Each(t, func(t *testing.T, db string) {
			c := newCloud(t, db)
			life(c)
			total = c.count()
			t.Logf("%d changes: %v", total, c.changes)
		})
	})
	if total < 40 {
		t.Fatalf("only %d changes", total)
	}
	t.Run("cut", func(t *testing.T) {
		for n := 1; n <= total; n++ {
			t.Run(strconv.Itoa(n), func(t *testing.T) {
				t.Parallel()
				dbtest.Each(t, func(t *testing.T, db string) {
					c := newCloud(t, db)
					c.cutAt = n
					life(c)
					if t.Failed() {
						o := c.api(200, "ann", "GET", c.path+"/operations", nil)
						t.Logf("operations: %v", o)
						t.Logf("cut after %s", c.changes[n-1])
					}
				})
			})
		}
	})
	if strings.Contains(out.String(), "hunter2") {
		t.Error("a secret is in the logs")
	}
}
