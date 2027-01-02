// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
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
	jobExit obj                    // how jobs end; nil: they go on
	drives  int                    // how many the database should have had
	repairs bool                   // a unit that serves may be restarted in place
	node    *appNode               // makes the keys of apps, if any
	approve func(*domain.Operator) // changes what the operator allows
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
	if r.Method != http.MethodGet && rec.Code < 300 {
		c.changed(r.Method + " " + r.URL.Path)
	}
	w.WriteHeader(rec.Code)
	_, _ = w.Write(rec.Body.Bytes())
}

// The names of units, unlike those of databases and jobs.
var (
	unitNames   = regexp.MustCompile(`^sp-[0-9a-f]{12}(-|$)`)
	unitRequest = regexp.MustCompile(`"name":\s*"sp-[0-9a-f]{12}[-"]`)
)

func (c *cloud) serveNexus(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(strings.NewReader(string(raw)))
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/"), "/")
	n := c.nexus
	if c.node != nil && c.node.serves(r, raw) {
		c.reply(w, r, c.node)
		return
	}
	switch r.URL.Path {
	case "/v1/node/publish":
		n.mu.Lock()
		ports := []obj{}
		for _, vm := range n.vms {
			list, _ := vm.request["endpoints"].([]any)
			for _, e := range list {
				ports = append(ports, obj{"vm_id": vm.id, "endpoint": e.(obj)["name"], "address": vm.host})
			}
		}
		n.mu.Unlock()
		_ = json.NewEncoder(w).Encode(obj{"settings": obj{"allowed_sources": []string{"10.0.0.5/32", "fd00::5"}}, "ports": ports})
		return
	case "/v1/vms":
		n.mu.Lock()
		list := n.list()
		n.mu.Unlock()
		c.data.mu.Lock() // which may wait for n
		list = append(list, c.data.list()...)
		c.data.mu.Unlock()
		_ = json.NewEncoder(w).Encode(list)
		return
	}
	ofApp := parts[0] == "networks" || r.URL.Path == "/v1/keyed/vms" && unitRequest.Match(raw)
	if parts[0] == "vms" {
		n.mu.Lock()
		for name, vm := range n.vms {
			if name != parts[1] && vm.id != parts[1] {
				continue
			}
			ofApp = true
			if len(parts) > 2 && parts[2] == "stop" || r.Method == http.MethodDelete {
				if c.pylon.serves() == vm.host && !c.repairs {
					c.Errorf("%s %s while traffic goes there", r.Method, name)
				}
			}
		}
		n.mu.Unlock()
		ofApp = ofApp || unitNames.MatchString(parts[1])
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
		case "GET /api/catalog-sources": // a request that names a catalog looks whether it pauses installs
			answer(200, obj{"catalog_sources": []obj{}})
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
	if c.approve != nil {
		c.approve(&o)
	}
	return o
}

func newCloud(t *testing.T, db string, more ...func(*cloud)) *cloud {
	s := &service{T: t, db: db, dir: dbtest.Dir(t), factory: newFactory(t), nexus: newNexus(t), clock: time.Now()}
	data, _ := startNexus(t)
	data.n = 1100 // IDs and addresses apart from those of the components
	data.network = func(id string) obj {
		s.nexus.mu.Lock()
		defer s.nexus.mu.Unlock()
		return s.nexus.networks[strings.TrimPrefix(id, "net_")]
	}
	c := &cloud{service: s, data: data, drives: 1, jobExit: obj{"exit_reason": "exited", "last_exit_code": 0, "started_at": "x"},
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
	for _, change := range more {
		change(c)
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
	c.clock = c.clock.Add(110 * time.Second)
	return err
}

// steady steps until nothing is changed any more, and returns the last error.
func (c *cloud) steady() (err error) {
	quiet := 0
	c.clock = time.Now() // the store records the real time
	for n := 0; n < 50 && quiet < 4; n++ {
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
	servers, drives, jobs, host := 0, 0, map[string]int{}, ""
	for name, vm := range c.data.vms {
		if strings.HasPrefix(name, "sp-db") && vm.state == "running" {
			servers++
			host = vm.ip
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
	if conflicts > 0 || drives != c.drives {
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
		// Every component only knows those of its own revision, and the database that
		// runs now.
		if api == nil || vm.told["STARPORT_HOST_API"] != api.ip || vm.told["STARPORT_HOST_WEB"] != front.ip || vm.told["STARPORT_DATABASE_HOST"] != host {
			c.Errorf("%s: %v is told %v", when, vm.request["name"], vm.told)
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

// phases runs one after the other, each until nothing changes any more. Once Starport
// was cut off the rest is left out, except for the uninstall at the end: it shows
// whether anything was forgotten.
func (c *cloud) phases(each ...func()) {
	for _, phase := range each {
		phase()
		if c.cutAt > 0 && c.count() >= c.cutAt || c.Failed() {
			break
		}
	}
	c.post("/uninstall", "u", nil)
	_ = c.steady()
	c.expect("uninstall", "")
	c.expectPins(pinsOf("", "", nil))
	i := c.api(200, "ann", "GET", c.path, nil)
	if db := i["managed_database"].(obj); i["lifecycle_state"] != "INSTALLATION_LIFECYCLE_STATE_UNINSTALLED" || db["state"] != "DATABASE_STATE_RETAINED" || db["drive_ref"] == nil {
		c.Errorf("uninstalled: %v", i)
	}
}

func (c *cloud) active() any {
	c.Helper()
	return c.api(200, "ann", "GET", c.path, nil)["active_revision_id"]
}

func (c *cloud) migrations(want int) {
	c.Helper()
	runs, _ := c.api(200, "ann", "GET", c.path+"/jobs", nil)["job_runs"].([]any)
	if len(runs) != want || runs[0].(obj)["state"] != "ONE_SHOT_JOB_STATE_SUCCEEDED" {
		c.Errorf("want %d jobs: %v", want, runs)
	}
}

// life is the whole life of an installation.
func life(c *cloud) {
	var first any
	c.phases(func() {
		c.install(full("a", backend("cache", "a")))
		_ = c.steady()
		c.expect("deploy", "a")
		c.expectPins(pinsOf("a", "", map[string]string{"cache/wiki.component.cache.deployed": "a"}))
		first = c.active()
	}, func() {
		c.post("/rollouts", "r", obj{"release": full("b")})
		_ = c.steady()
		c.expect("rollout", "b")
		c.expectPins(pinsOf("b", "a", map[string]string{"cache/wiki.component.cache.rollback": "a"}))
		c.migrations(2)
	}, func() {
		c.post("/rollbacks", "b", obj{"revision_id": first})
		_ = c.steady()
		c.expect("rollback", "a")
		c.migrations(2)
	}, func() {
		c.post("/stop", "s", nil)
		_ = c.steady()
		c.expect("stop", "")
	}, func() {
		c.post("/start", "s", nil)
		_ = c.steady()
		c.expect("start", "a")
		c.migrations(2)
	})
}

// data is what is done with a database, from the first backup to a restore from
// before the present password.
func data(c *cloud) {
	var first any
	var backup any
	c.phases(func() {
		c.install(full("a"))
		_ = c.steady()
		first = c.active()
		c.post("/database/backups", "b", nil)
		_ = c.steady()
		c.expect("backup", "a")
		backups := c.api(200, "ann", "GET", c.path+"/database/backups", nil)["backups"].([]any)
		if len(backups) != 1 || backups[0].(obj)["state"] != "DATABASE_BACKUP_STATE_COMPLETED" {
			c.Fatalf("backups: %v", backups)
		}
		backup = backups[0].(obj)["backup_id"]
	}, func() {
		c.post("/database/rotate-credentials", "r", obj{"credential_version": "v2"})
		_ = c.steady()
		c.expect("rotation", "a")
		c.ended("SUCCEEDED", "")
		generation, _ := strconv.Atoi(c.api(200, "ann", "GET", c.path, nil)["generation"].(string))
		c.refused(409, "ROLLBACK_BLOCKED", "ann", c.path+"/rollbacks", obj{"idempotency_key": "x", "expected_generation": generation, "revision_id": first})
		c.migrations(1)
	}, func() {
		c.post("/database/restore", "s", obj{"backup_id": backup, "target_name": "again"})
		_ = c.steady()
		c.drives = 2 // the one before is kept
		c.expect("restore", "a")
		c.ended("SUCCEEDED", "")
	}, func() {
		file := []obj{{"filename": "db-password", "ref_id": "sec_db", "version": "v2", "uid": 1000}}
		c.post("/jobs", "j", obj{"purpose": "ONE_SHOT_JOB_PURPOSE_AD_HOC_BOOTSTRAP", "job": obj{"name": "seed", "image": obj{"factory_repository_id": "migrate", "digest": digest("b")},
			"resources": obj{"cores": 1, "memory_mib": 256}, "secret_files": file, "max_duration_sec": 3600}})
		_ = c.steady()
		c.expect("job", "a")
		c.ended("SUCCEEDED", "")
		c.migrations(2)
	})
}

// TestStarportCanEndAfterEveryChange cuts Starport off after each change that it makes
// in Factory, Nexus and Pylon. The answer is lost with everything in memory.
func TestStarportCanEndAfterEveryChange(t *testing.T) {
	out := logs(t)
	for name, run := range map[string]func(*cloud){"life": life, "data": data} {
		t.Run(name, func(t *testing.T) {
			total := 0
			t.Run("whole", func(t *testing.T) {
				c := newCloud(t, dbtest.File(t))
				run(c)
				total = c.count()
			})
			if total < 30 {
				t.Fatalf("only %d changes", total)
			}
			for n := 1; n <= total; n++ {
				t.Run(strconv.Itoa(n), func(t *testing.T) {
					t.Parallel()
					dbtest.Each(t, func(t *testing.T, db string) {
						c := newCloud(t, db)
						c.cutAt = n
						run(c)
						if c.count() < n {
							t.Error("Starport was never cut off")
						} else if t.Failed() {
							t.Logf("cut after %s; %v", c.changes[n-1], c.api(200, "ann", "GET", c.path+"/operations", nil))
						}
					})
				})
			}
		})
	}
	if strings.Contains(out.String(), "hunter2") {
		t.Error("a secret is in the logs")
	}
}

// eachCloud runs test with release a in service.
func eachCloud(t *testing.T, test func(c *cloud)) {
	t.Parallel()
	dbtest.Each(t, func(t *testing.T, db string) {
		c := newCloud(t, db)
		c.install(full("a"))
		must(t, c.steady())
		c.expect("deploy", "a")
		test(c)
	})
}

func (c *cloud) binding() obj {
	list, _ := c.api(200, "ann", "GET", c.path, nil)["ingress"].([]any)
	if len(list) != 1 {
		c.Fatalf("%d bindings", len(list))
	}
	return list[0].(obj)
}

func (c *cloud) revoke(change func(o *domain.Operator)) {
	o := c.operator()
	change(&o)
	must(c.T, c.store.ApplyOperator(c.Context(), o))
}

func TestACandidateThatFailsNeverServes(t *testing.T) {
	eachCloud(t, func(c *cloud) {
		was := c.pylon.serves()
		c.nexus.mu.Lock()
		c.nexus.sick = true
		c.nexus.mu.Unlock()
		c.post("/rollouts", "r", obj{"release": full("b")})
		for range 12 {
			_ = c.step()
			if c.pylon.serves() != was {
				c.Fatalf("%q is served", c.pylon.serves())
			}
		}
		_ = c.steady()
		c.ended("FAILED", "COMPONENT_NOT_READY")
		c.expect("failed", "a")
		c.expectPins(pinsOf("a", "a", nil))
		c.nexus.mu.Lock()
		c.nexus.sick = false
		c.nexus.mu.Unlock()
		c.post("/rollouts", "again", obj{"release": full("b")})
		must(c.T, c.steady())
		c.expect("again", "b")
	})
}

func TestAMigrationOfUnknownOutcomeHoldsTheTraffic(t *testing.T) {
	eachCloud(t, func(c *cloud) {
		c.jobExit = obj{"exit_reason": "runtime_lost", "started_at": "x"}
		c.post("/rollouts", "r", obj{"release": full("b")})
		_ = c.steady()
		c.ended("BLOCKED", "MIGRATION_OUTCOME_UNKNOWN")
		if len(c.nexus.running(c.T)) != 2 || c.binding()["state"] != "INGRESS_BINDING_STATE_BOUND" {
			c.Error("the old revision doesn't serve alone")
		}
		c.revive()
		_ = c.steady()
		c.ended("BLOCKED", "MIGRATION_OUTCOME_UNKNOWN")
		c.jobExit = obj{"exit_reason": "exited", "last_exit_code": 0, "started_at": "x"}
		c.post("/stop", "s", nil)
		must(c.T, c.steady())
		c.expect("stop", "")
	})
}

func TestAFailedMigrationEndsTheRollout(t *testing.T) {
	eachCloud(t, func(c *cloud) {
		c.jobExit = obj{"exit_reason": "exited", "last_exit_code": 3, "started_at": "x"}
		c.post("/rollouts", "r", obj{"release": full("b")})
		_ = c.steady()
		c.ended("FAILED", "JOB_FAILED")
		c.expect("failed", "a")
		c.expectPins(pinsOf("a", "a", nil))
	})
}

func TestRevokedAccessStopsARollout(t *testing.T) {
	for name, change := range map[string]func(o *domain.Operator){
		"job":    func(o *domain.Operator) { o.Enrollments[0].Jobs = nil },
		"secret": func(o *domain.Operator) { o.Enrollments[0].Secrets = []string{"sec_tls"} },
		"slot":   func(o *domain.Operator) { o.Enrollments[0].IngressSlots = nil },
	} {
		t.Run(name, func(t *testing.T) {
			eachCloud(t, func(c *cloud) {
				was, jobs := c.pylon.serves(), c.count()
				c.post("/rollouts", "r", obj{"release": full("b")})
				c.revoke(change)
				_ = c.steady()
				c.ended("FAILED", "PERMISSION_DENIED")
				if now := c.pylon.serves(); now != was && (name != "slot" || now != "") {
					c.Errorf("%q is served, was %q", now, was)
				}
				for _, made := range c.changes[jobs:] {
					if name != "slot" && made == "PATCH endpoint" {
						c.Error("the endpoint was changed")
					}
				}
				if len(c.nexus.running(c.T)) != 2 {
					c.Errorf("%d VMs run", len(c.nexus.running(c.T)))
				}
				if name == "job" { // the others are refused before the pins
					c.expectPins(pinsOf("a", "a", nil))
				} else {
					c.expectPins(pinsOf("a", "", nil))
				}
			})
		})
	}
}

func TestAStoppedInstallationWaitsForItsSecret(t *testing.T) {
	eachCloud(t, func(c *cloud) {
		c.post("/stop", "s", nil)
		must(c.T, c.steady())
		must(c.T, os.Rename(filepath.Join(c.dir, "secrets/sec_db/v1"), filepath.Join(c.dir, "gone")))
		c.post("/start", "s", nil)
		_ = c.steady()
		c.ended("BLOCKED", "SECRETS_MISSING")
		if n := len(c.nexus.running(c.T)); n > 0 || c.pylon.serves() != "" {
			c.Errorf("%d VMs run, %q is served", n, c.pylon.serves())
		}
		must(c.T, os.Rename(filepath.Join(c.dir, "gone"), filepath.Join(c.dir, "secrets/sec_db/v1")))
		must(c.T, c.steady())
		c.expect("start", "a")
	})
}

func TestARouteThatChangesUnderARolloutIsWithdrawn(t *testing.T) {
	eachCloud(t, func(c *cloud) {
		drift := func() { c.pylon.route["access"].(obj)["mode"] = "ROUTE_ACCESS_MODE_GATEHOUSE_SIGN_IN" }
		once := sync.OnceFunc(func() { c.pylon.edit(drift) })
		c.pylon.after = once
		c.post("/rollouts", "r", obj{"release": full("b")})
		_ = c.steady()
		if b := c.binding(); b["state"] != "INGRESS_BINDING_STATE_MISMATCH" || c.pylon.serves() != "" {
			c.Errorf("%q is served, bound is %v", c.pylon.serves(), b)
		}
		c.ended("FAILED", "ROUTE_READBACK_MISMATCH")
	})
}

func TestARouteThatChangesInServiceIsWithdrawn(t *testing.T) {
	eachCloud(t, func(c *cloud) {
		c.pylon.edit(func() { c.pylon.route["listener"].(obj)["match"].(obj)["host"] = "other.example" })
		_ = c.steady()
		if b := c.binding(); b["state"] != "INGRESS_BINDING_STATE_MISMATCH" || c.pylon.serves() != "" {
			c.Errorf("%q is served, bound is %v", c.pylon.serves(), b)
		}
	})
}

func TestAnOperatorDisablesDuringAWithdrawal(t *testing.T) {
	eachCloud(t, func(c *cloud) {
		c.pylon.before = sync.OnceFunc(func() { c.pylon.edit(func() { c.pylon.endpoint["disabled"] = true }) })
		c.post("/stop", "s", nil)
		_ = c.steady()
		c.ended("SUCCEEDED", "")
		c.expect("stop", "")
		if c.pylon.endpoint["disabled"] != true || c.pylon.patches != 1 {
			c.Errorf("Starport changed the endpoint: %v", c.pylon.endpoint)
		}
		// Were it enabled again, its address would lead nowhere: Starport withdraws it.
		c.pylon.edit(func() { c.pylon.endpoint["disabled"] = false })
		_ = c.steady()
		c.expect("enabled", "")
	})
}

func TestWithoutPylonNothingMoves(t *testing.T) {
	eachCloud(t, func(c *cloud) {
		was := c.pylon.serves()
		set := func(down bool) { c.pylon.mu.Lock(); c.pylon.down = down; c.pylon.mu.Unlock() }
		set(true)
		c.post("/rollouts", "r", obj{"release": full("b")})
		_ = c.steady()
		c.ended("BLOCKED", "UNAVAILABLE")
		if c.pylon.serves() != was || c.binding()["state"] == "INGRESS_BINDING_STATE_BOUND" {
			c.Errorf("%q is served, bound is %v", c.pylon.serves(), c.binding())
		}
		set(false)
		must(c.T, c.steady())
		c.expect("rollout", "b")
		// Neither is anything stopped before the endpoint is known to be withdrawn.
		set(true)
		c.post("/stop", "s", nil)
		_ = c.steady()
		c.ended("BLOCKED", "UNAVAILABLE")
		if len(c.nexus.running(c.T)) != 2 {
			c.Error("the revision was stopped behind its route")
		}
		set(false)
		must(c.T, c.steady())
		c.expect("stop", "")
	})
}

func TestARefusedPinStartsNothing(t *testing.T) {
	eachCloud(t, func(c *cloud) {
		c.factory.mu.Lock()
		delete(c.factory.images, "api@"+digest("b"))
		c.factory.mu.Unlock()
		c.post("/rollouts", "r", obj{"release": full("b")})
		_ = c.steady()
		c.expect("refused", "a")
		c.expectPins(pinsOf("a", "a", nil))
	})
}

func TestSlowMigrationsAreNotAutomatic(t *testing.T) {
	eachCloud(t, func(c *cloud) {
		for _, kind := range []string{"DESTRUCTIVE_NO_ROLLBACK", "MAJOR_DB_UPGRADE"} {
			r := full("b")
			r["migration_compatibility"] = "MIGRATION_COMPATIBILITY_" + kind
			c.refused(422, "MIGRATION_NOT_AUTOMATIC", "ann", c.path+"/rollouts", obj{"idempotency_key": kind, "expected_generation": 1, "release": r})
		}
		r := full("b")
		r["ingress"].([]obj)[0]["visibility"] = "EXPOSURE_VISIBILITY_EXTERNAL_PUBLIC"
		c.refused(403, "PERMISSION_DENIED", "ann", c.path+"/rollouts", obj{"idempotency_key": "x", "expected_generation": 1, "release": r})
		c.expect("refused", "a")
	})
}

func TestLists(t *testing.T) {
	eachCloud(t, func(c *cloud) {
		for _, key := range []string{"1", "2", "3"} {
			c.post("/stop", key, nil)
			_ = c.steady()
			c.post("/start", key, nil)
			_ = c.steady()
		}
		var seen []string
		token := ""
		for range 9 {
			page := c.api(200, "ann", "GET", c.path+"/operations?page_size=3&page_token="+token, nil)
			for _, o := range page["operations"].([]any) {
				seen = append(seen, o.(obj)["generation"].(string))
			}
			if token, _ = page["next_page_token"].(string); token == "" {
				break
			}
			c.refusedGet(400, "INVALID_ARGUMENT", c.path+"/revisions?page_token="+token) // of another list
		}
		if strings.Join(seen, "") != "7654321" {
			c.Errorf("operations: %v", seen)
		}
		if r := c.api(200, "ann", "GET", c.path+"/revisions", nil)["revisions"].([]any); len(r) != 1 {
			c.Errorf("%d revisions", len(r))
		}
		c.refusedGet(400, "INVALID_ARGUMENT", c.path+"/operations?page_size=-1")
		c.post("/uninstall", "u", nil)
		_ = c.steady()
		for query, want := range map[string]int{"": 0, "?include_uninstalled=true": 1} {
			if l, _ := c.api(200, "ann", "GET", "prj_a/installations"+query, nil)["installations"].([]any); len(l) != want {
				c.Errorf("%q lists %d", query, len(l))
			}
		}
		c.refused(409, "INSTALLATION_UNINSTALLED", "ann", c.path+"/start", obj{"idempotency_key": "x", "expected_generation": 1})
		c.refused(409, "INSTALLATION_UNINSTALLED", "ann", c.path+"/database/backups", obj{"idempotency_key": "x", "expected_generation": 1})
	})
}

// TestBackupsAreMadeOnASchedule and only those are removed again.
func TestBackupsAreMadeOnASchedule(t *testing.T) {
	t.Parallel()
	dbtest.Each(t, func(t *testing.T, db string) {
		c := newCloud(t, db)
		r := full("a")
		r["database"].(obj)["backup_policy"] = obj{"interval_hours": 24, "keep_count": 2}
		c.install(r)
		must(t, c.steady())
		c.post("/database/backups", "mine", nil)
		must(t, c.steady())
		mine := c.api(200, "ann", "GET", c.path+"/operations", nil)["operations"].([]any)[0].(obj)["backup_id"]
		for day := range 5 {
			for range 5 {
				c.clock = time.Now().Add(time.Duration(day+1) * 25 * time.Hour)
				must(t, c.step())
			}
		}
		list := c.api(200, "ann", "GET", c.path+"/database/backups", nil)["backups"].([]any)
		if len(list) != 3 || list[2].(obj)["backup_id"] != mine {
			t.Errorf("want two backups and %v: %v", mine, list)
		}
		c.expect("backups", "a")
	})
}

func (c *cloud) refusedGet(status int, code, path string) {
	c.Helper()
	if e := c.api(status, "ann", "GET", path, nil); e["code"] != "STARPORT_ERROR_CODE_"+code {
		c.Errorf("GET %s: %v", path, e)
	}
}

// TestAUnitKeepsItsOldName has units that an earlier version of Starport named. They
// stay in service.
func TestAUnitKeepsItsOldName(t *testing.T) {
	eachCloud(t, func(c *cloud) {
		driver := "sqlite"
		if strings.HasPrefix(c.db, "postgres") {
			driver = "pgx"
		}
		db, err := sql.Open(driver, c.db)
		must(t, err)
		defer func() { must(t, db.Close()) }()
		c.onNexus(func() {
			for name, vm := range maps.Clone(c.nexus.vms) {
				old := "starport-" + strings.TrimPrefix(name, "sp-")
				result, err := db.ExecContext(t.Context(), "UPDATE units SET name = '"+old+"' WHERE name = '"+name+"'")
				must(t, err)
				if n, err := result.RowsAffected(); err != nil || n != 1 {
					t.Fatalf("%d units are named %s: %v", n, name, err)
				}
				vm.request["name"] = old
				delete(c.nexus.vms, name)
				c.nexus.vms[old] = vm
			}
		})
		was := c.pylon.serves()
		must(t, c.steady())
		if b := c.binding(); was == "" || c.pylon.serves() != was || b["state"] != "INGRESS_BINDING_STATE_BOUND" {
			t.Errorf("%q is served, not %q, bound is %v", c.pylon.serves(), was, b)
		}
		c.expect("with old names", "a")
		c.post("/rollouts", "r", obj{"release": full("b")})
		must(t, c.steady())
		c.expect("after the next rollout", "b")
	})
}
