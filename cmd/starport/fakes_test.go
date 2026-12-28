// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

type obj = map[string]any

// nexusName is what Nexus takes as the name of a network, VM, drive or snapshot.
var nexusName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,22}[a-z0-9])?$`)

var numericUser = regexp.MustCompile(`^[0-9]+(:[0-9]+)?$`)

// takesUser is whether Nexus takes the user of a request for a VM. Without one
// it uses that of the image.
func takesUser(in obj) bool {
	user, set := in["user"]
	name, _ := user.(string)
	return !set || numericUser.MatchString(name)
}

// fake is a service that a test can cut off, make fail, and look into.
type fake struct {
	mu       sync.Mutex
	url      string
	calls    []string // "<METHOD> <path>", without reads
	bodies   []string
	received func(call string) // runs before a change, without the lock
	lose     func(call string) bool
	down     bool
}

func (f *fake) serve(t *testing.T, handle func(who, call string, r *http.Request, body obj) (int, any)) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body obj
		_ = json.Unmarshal(raw, &body)
		call := r.Method + " " + r.URL.Path
		if r.Method != http.MethodGet && f.received != nil {
			f.received(call)
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.down {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if r.Method != http.MethodGet {
			f.calls, f.bodies = append(f.calls, call), append(f.bodies, string(raw))
		}
		who := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		status, out := handle(who, call, r, body)
		if f.lose != nil && f.lose(call) {
			panic(http.ErrAbortHandler) // it was done, and nobody is told
		}
		w.WriteHeader(status)
		if out != nil {
			_ = json.NewEncoder(w).Encode(out)
		}
	}))
	s.Config.ErrorLog = nil
	t.Cleanup(s.Close)
	f.url = s.URL
}

// count returns how many changes were asked for that contain all parts.
func (f *fake) count(parts ...string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if !slices.ContainsFunc(parts, func(p string) bool { return !strings.Contains(c, p) }) {
			n++
		}
	}
	return n
}

func (f *fake) set(down bool) { f.mu.Lock(); f.down = down; f.mu.Unlock() }

type fakePin struct {
	digest, kind string
	revision     int
}

// fakeFactory has one repository per component, and grants like Factory v0.4.0:
// "read", or a pin prefix.
type fakeFactory struct {
	fake
	grants  map[string]string // by credential
	images  map[string]bool   // "<repo>@<digest>"
	pins    map[string]fakePin
	history []string // "<pin>=<digest>", in order
}

func newFactory(t *testing.T) *fakeFactory {
	f := &fakeFactory{grants: map[string]string{}, images: map[string]bool{}, pins: map[string]fakePin{}}
	f.serve(t, f.handle)
	return f
}

func refused(status int, code string) (int, any) {
	return status, obj{"code": "FACTORY_ERROR_CODE_" + code, "message": "from factory"}
}

func (f *fakeFactory) handle(who, _ string, r *http.Request, in obj) (int, any) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/repositories/"), "/")
	grant, repo := f.grants[who], parts[0]
	if grant == "" {
		return refused(404, "REPOSITORY_NOT_FOUND")
	}
	if parts[1] == "images" {
		if grant != "read" {
			return refused(403, "PERMISSION_DENIED")
		}
		if !f.images[repo+"@"+parts[2]] {
			return refused(404, "MANIFEST_NOT_FOUND")
		}
		return 200, obj{"image_repo_id": repo, "digest": parts[2], "full_name": "apps/" + repo, "pull_ref": "evil.example/x:latest"}
	}
	if r.Method == http.MethodGet {
		var pins []obj
		for key, p := range f.pins {
			if name, ok := strings.CutPrefix(key, repo+"/"); ok {
				pins = append(pins, obj{"pin_name": name, "digest": p.digest, "kind": p.kind, "revision": strconv.Itoa(p.revision)})
			}
		}
		return 200, obj{"pins": pins}
	}
	name, _ := in["pin_name"].(string)
	if len(parts) > 2 {
		name = parts[2]
	}
	if grant == "read" || !strings.HasPrefix(name, grant) {
		return refused(403, "PERMISSION_DENIED")
	}
	key := repo + "/" + name
	before, exists := f.pins[key]
	digest, _ := in["digest"].(string)
	kind, _ := in["kind"].(string)
	if r.Method == http.MethodPost && len(parts) == 2 {
		if exists {
			return refused(409, "ALREADY_EXISTS")
		}
	} else if !exists {
		return refused(404, "PIN_NOT_FOUND")
	} else if in["expected_revision"] != strconv.Itoa(before.revision) {
		return refused(409, "STALE_REVISION")
	}
	if len(parts) == 4 {
		delete(f.pins, key)
		f.history = append(f.history, name+"=")
		return 200, obj{"pin_name": name}
	}
	if !f.images[repo+"@"+digest] {
		return refused(404, "MANIFEST_NOT_FOUND")
	}
	f.pins[key] = fakePin{digest, kind, before.revision + 1}
	f.history = append(f.history, name+"="+digest)
	return 201, obj{"pin_name": name, "digest": digest, "kind": kind, "revision": strconv.Itoa(before.revision + 1)}
}

type fakeVM struct {
	request  obj
	ip       string
	env      obj // for the next start
	told     obj // what the run got
	id       string
	state    string
	draining bool
	healthy  bool
	missing  bool
	files    map[string]string // what the run got
	starts   int
	host     string // where its endpoints are
}

// fakeNexus is as strict as Nexus v0.131.0 where it matters here.
type fakeNexus struct {
	fake
	networks map[string]obj
	vms      map[string]*fakeVM // by name
	keys     map[string]obj     // the request a key was used for
	made     int
	sick     bool  // new runs don't become healthy
	foreign  []obj // VMs that others made
	noIP     bool  // new VMs get no address
	// listen returns where the port of a new VM is, if it isn't only made up.
	listen func(vm string) string
}

// address returns the address of the nth VM on the network n.
func address(n obj, nth int) string {
	block, _ := n["cidr"].(string)
	return fmt.Sprintf("%s.%d", block[:strings.LastIndex(block, ".")], 2+nth%250)
}

// patched returns env with the changes of a PATCH.
func patched(env any, in obj) obj {
	out := obj{}
	for _, from := range []any{env, in["set"]} {
		vars, _ := from.(obj)
		maps.Copy(out, vars)
	}
	return out
}

func newNexus(t *testing.T) *fakeNexus {
	n := &fakeNexus{networks: map[string]obj{}, vms: map[string]*fakeVM{}, keys: map[string]obj{}}
	n.serve(t, n.handle)
	return n
}

func (v *fakeVM) view() obj {
	labels := obj{}
	for k, l := range v.request["labels"].(obj) {
		labels[k] = l
	}
	if v.missing {
		labels["nexus.secrets"] = "missing"
	}
	out := obj{"id": v.id, "name": v.request["name"], "image": v.request["image"], "network_id": v.request["network_id"],
		"ip": v.ip, "env": v.env, "state": v.state, "draining": v.draining, "labels": labels, "tags": nil, "created_at": "2026-12-28T00:00:00Z", "unknown": 1}
	if list, ok := v.request["endpoints"].([]any); ok && v.host != "" {
		var published []obj
		for _, e := range list {
			published = append(published, obj{"name": e.(obj)["name"], "port": e.(obj)["port"], "protocol": e.(obj)["protocol"], "address": v.host})
		}
		out["node_id"], out["endpoints"] = "node_1", published
	}
	if v.request["health_check"] != nil {
		state := "starting"
		if v.healthy {
			state = "healthy"
		}
		out["health_check"], out["health"] = v.request["health_check"], obj{"state": state, "restarts": 0}
	}
	return out
}

func (n *fakeNexus) handle(who, call string, r *http.Request, in obj) (int, any) {
	if who != "nexus-token" {
		return 401, nil
	}
	problem := func(status int, code string) (int, any) {
		return status, obj{"code": "PROVISIONING_ERROR_CODE_" + code, "detail": fmt.Sprint(in)} // it may echo the request
	}
	if name, ok := strings.CutPrefix(r.URL.Path, "/v1/networks"); ok {
		name = strings.TrimPrefix(strings.TrimPrefix(name, "/"), "net_") // by name or ID
		if r.Method == http.MethodPost {
			name = in["name"].(string)
			if !nexusName.MatchString(name) {
				return problem(400, "")
			}
			if n.networks[name] != nil {
				return problem(409, "RESOURCE_NAME_TAKEN")
			}
			in["id"] = "net_" + name
			n.networks[name] = in
			return 201, in
		}
		if n.networks[name] == nil {
			return problem(404, "")
		}
		return 200, n.networks[name]
	}
	if call == "POST /v1/keyed/vms" {
		key := in["idempotency_key"].(string)
		name := in["name"].(string)
		if !nexusName.MatchString(name) || !takesUser(in) {
			return problem(400, "")
		}
		if before := n.keys[key]; before != nil {
			if !reflect.DeepEqual(before, in) {
				return problem(409, "IDEMPOTENCY_CONFLICT")
			}
			if n.vms[name] == nil {
				return problem(409, "RESOURCE_CHANGED")
			}
			return 201, obj{"vm": n.vms[name].view(), "revision": "1"}
		}
		if n.vms[name] != nil {
			return problem(409, "RESOURCE_NAME_TAKEN")
		}
		n.made++
		n.keys[key] = in
		n.vms[name] = &fakeVM{request: in, id: fmt.Sprintf("vm_%d", n.made), state: "created", env: patched(in["env"], nil)}
		if !n.noIP {
			n.vms[name].ip = address(n.networks[strings.TrimPrefix(in["network_id"].(string), "net_")], n.made)
		}
		n.vms[name].host = fmt.Sprintf("10.0.1.7:%d", 30000+n.made)
		if n.listen != nil {
			n.vms[name].host = n.listen(n.vms[name].id)
		}
		return 201, obj{"vm": n.vms[name].view(), "revision": "1"}
	}
	if call == "GET /v1/vms" {
		return 200, n.list()
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/vms/"), "/")
	var vm *fakeVM
	for name, v := range n.vms {
		if name == parts[0] || v.id == parts[0] {
			vm = v
		}
	}
	if vm == nil {
		return problem(404, "")
	}
	switch {
	case r.Method == http.MethodGet:
		return 200, vm.view()
	case r.Method == http.MethodDelete:
		if vm.state == "running" {
			return problem(409, "")
		}
		delete(n.vms, vm.request["name"].(string))
		return 204, nil
	case r.Method == http.MethodPatch && parts[1] == "env":
		vm.env = patched(vm.env, in)
		return 200, vm.view()
	case parts[1] == "start":
		if vm.state == "running" {
			return problem(409, "")
		}
		vm.files = map[string]string{}
		files, _ := in["secret_files"].([]any)
		for _, f := range files {
			content, err := base64.StdEncoding.DecodeString(f.(obj)["content_b64"].(string))
			if err != nil {
				return problem(400, "")
			}
			vm.files[f.(obj)["name"].(string)] = fmt.Sprintf("%v:%s", f.(obj)["mode"], content)
		}
		vm.state, vm.healthy, vm.missing = "running", !n.sick, false
		vm.starts++
		vm.told = vm.env
		return 200, obj{"status": "started"}
	case parts[1] == "stop":
		vm.draining = vm.state == "running"
		return 202, nil
	}
	return 500, nil
}

func (n *fakeNexus) list() []obj {
	list := append([]obj{}, n.foreign...)
	for _, v := range n.vms {
		list = append(list, v.view())
	}
	return list
}

// tick ends what is draining.
func (n *fakeNexus) tick() {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, v := range n.vms {
		if v.draining {
			v.draining, v.missing, v.state, v.files = false, false, "stopped", nil
		}
	}
}

// restart loses the secret files that Nexus had in memory.
func (n *fakeNexus) restart() {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, v := range n.vms {
		if len(v.files) > 0 {
			v.files, v.missing = nil, true
		}
	}
}

// running returns the running VMs by component, and fails if a component has two.
func (n *fakeNexus) running(t *testing.T) map[string]*fakeVM {
	t.Helper()
	n.mu.Lock()
	defer n.mu.Unlock()
	out := map[string]*fakeVM{}
	for _, v := range n.vms {
		if v.state != "running" {
			continue
		}
		labels := v.request["labels"].(obj)
		key := labels["starport.installation"].(string) + "/" + labels["starport.component"].(string)
		if out[key] != nil {
			t.Errorf("%s runs twice", key)
		}
		out[key] = v
	}
	return out
}
