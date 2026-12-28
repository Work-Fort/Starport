// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/Work-Fort/Starport/internal/app"
	"github.com/Work-Fort/Starport/internal/domain"
	"github.com/Work-Fort/Starport/internal/infra/dbtest"
	"github.com/Work-Fort/Starport/internal/infra/peer"
	"github.com/Work-Fort/Starport/internal/infra/sqlstore"
)

type wireListener struct {
	Scope    string `json:"scope"`
	Address  string `json:"address"`
	Protocol string `json:"protocol"`
	Port     int    `json:"port"`
}

type wireAccess struct {
	Mode           string `json:"mode"`
	PolicyRef      string `json:"policy_ref"`
	RequiredRoleID string `json:"required_role_id"`
}

type wireRoute struct {
	ProjectID            string       `json:"project_id"`
	RouteID              string       `json:"pylon_route_id"`
	EndpointID           string       `json:"pylon_endpoint_id"`
	Host                 string       `json:"host"`
	Revision             int64        `json:"revision,string"`
	State                string       `json:"state"`
	Listener             wireListener `json:"listener"`
	Access               wireAccess   `json:"access"`
	ForwardAuthorization bool         `json:"forward_authorization"`
	PreserveHost         bool         `json:"preserve_host"`
}

type wireEndpoint struct {
	EndpointID     string `json:"pylon_endpoint_id"`
	ProjectID      string `json:"project_id"`
	Source         string `json:"source"`
	InstallationID string `json:"installation_id"`
	Revision       int64  `json:"revision,string"`
	Disabled       bool   `json:"disabled"`
	Hop            string `json:"hop"`
	Serves         string `json:"serves"`
}

type wireIntent struct {
	Slot                 string `json:"ingress_slot"`
	Component            string `json:"front_component"`
	Port                 string `json:"front_port"`
	Visibility           string `json:"visibility"`
	AppNativeAuth        bool   `json:"app_native_auth"`
	ForwardAuthorization bool   `json:"forward_authorization"`
	PreserveHost         bool   `json:"preserve_host"`
	RequireProtectedHop  bool   `json:"require_protected_upstream_hop"`
}

type vectors struct {
	Slot struct {
		Name string `json:"ingress_slot"`
		wireRoute
		Source string `json:"endpoint_source"`
	} `json:"ingress_slot"`
	Readbacks []struct {
		ID     string     `json:"id"`
		Intent wireIntent `json:"intent"`
		Slot   struct {
			Listener *wireListener `json:"listener"`
			Access   *wireAccess   `json:"access"`
		} `json:"slot"`
		Route    *wireRoute    `json:"route"`
		Endpoint *wireEndpoint `json:"endpoint"`
		Binding  struct {
			State                string `json:"state"`
			RouteRevision        int64  `json:"pylon_route_revision,string"`
			EndpointRevision     int64  `json:"pylon_endpoint_revision,string"`
			RevisionID           string `json:"revision_id"`
			ForwardAuthorization bool   `json:"forward_authorization_verified"`
			PreserveHost         bool   `json:"preserve_host_verified"`
			ProtectedHop         bool   `json:"protected_hop_verified"`
			PrivateListener      bool   `json:"private_listener_verified"`
			AccessPolicy         bool   `json:"access_policy_verified"`
		} `json:"binding"`
	} `json:"ingress_readbacks"`
	Switches []struct {
		ID      string   `json:"id"`
		Changes []change `json:"changes"`
		Calls   []string `json:"calls"`
		State   string   `json:"state"`
		After   struct {
			Serves   string `json:"serves"`
			Revision int64  `json:"revision,string"`
			Disabled bool   `json:"disabled"`
		} `json:"after"`
	} `json:"ingress_switches"`
}

// change happens after a number of calls to Pylon.
type change struct {
	AfterCall       int             `json:"after_call"`
	Route           json.RawMessage `json:"route"`
	Endpoint        json.RawMessage `json:"endpoint"`
	Unavailable     *bool           `json:"unavailable"`
	Generation      int64           `json:"generation,string"`
	CandidateFailed bool            `json:"candidate_failed"`
	do              func()
}

func loadVectors(t *testing.T) (v vectors) {
	t.Helper()
	b, err := os.ReadFile("testdata/ingress_vectors.json")
	must(t, err)
	must(t, json.Unmarshal(b, &v))
	if len(v.Readbacks) < 20 || len(v.Switches) < 19 {
		t.Fatalf("only %d and %d vectors", len(v.Readbacks), len(v.Switches))
	}
	return v
}

func lower(value, prefix string) string { return strings.ToLower(strings.TrimPrefix(value, prefix)) }

func (i wireIntent) domain() domain.IngressIntent {
	return domain.IngressIntent{Slot: i.Slot, Component: i.Component, Port: i.Port,
		Visibility: domain.Visibility(lower(i.Visibility, "EXPOSURE_VISIBILITY_")), AppNativeAuth: i.AppNativeAuth,
		ForwardAuthorization: i.ForwardAuthorization, PreserveHost: i.PreserveHost, RequireProtectedHop: i.RequireProtectedHop}
}

// addresses says where each revision answers.
var addresses = map[string]domain.Address{
	"spr_2": {Protocol: domain.ProtocolHTTPS, Host: "10.0.1.7", Port: 30002},
	"spr_3": {Protocol: domain.ProtocolHTTPS, Host: "10.0.1.7", Port: 30003},
	"spr_4": {Protocol: domain.ProtocolHTTPS, Host: "10.0.1.7", Port: 30004},
}

func hopAddress(hop string) domain.Address {
	switch hop {
	case "loopback":
		return domain.Address{Protocol: domain.ProtocolHTTP, Host: "127.0.0.1", Port: 30002}
	case "private_http":
		return domain.Address{Protocol: domain.ProtocolHTTP, Host: "10.0.1.7", Port: 30002}
	}
	return addresses["spr_2"]
}

func hostPort(a domain.Address) string { return net.JoinHostPort(a.Host, strconv.Itoa(a.Port)) }

// pylon is a Pylon with one route and one endpoint, and a node with its ports.
type pylon struct {
	*testing.T
	mu          sync.Mutex
	route       wireRoute
	endpoint    wireEndpoint
	address     domain.Address
	unavailable bool
	secret      string // what error bodies hold
	calls       []string
	changes     []change
	changed     bool // after the last call
	candidate   bool // it has failed
	setGen      func(int64)
	// hold keeps the next change of the endpoint back, and answers 503.
	hold     bool
	held     []func()
	sources  []string
	nodeDown bool
	workload func(revision string) string
}

func (p *pylon) serves() string {
	for revision, a := range addresses {
		if a == p.address {
			return revision
		}
	}
	return ""
}

func (p *pylon) after() {
	p.changed = false
	for _, c := range p.changes {
		if c.AfterCall != len(p.calls) {
			continue
		}
		p.changed = true
		p.candidate = p.candidate || c.CandidateFailed
		if c.Unavailable != nil {
			p.unavailable = *c.Unavailable
		}
		if c.Generation != 0 {
			p.setGen(c.Generation)
		}
		if c.Route != nil {
			must(p.T, json.Unmarshal(c.Route, &p.route))
		}
		if c.Endpoint != nil {
			p.endpoint.Serves = p.serves()
			must(p.T, json.Unmarshal(c.Endpoint, &p.endpoint))
			p.address = addresses[p.endpoint.Serves]
		}
		if c.do != nil {
			c.do()
		}
	}
}

func (p *pylon) entry() map[string]any {
	e := map[string]any{"endpoint_id": p.endpoint.EndpointID, "source": p.endpoint.Source, "source_ref": p.endpoint.InstallationID,
		"name": "front", "project_id": p.endpoint.ProjectID, "protocol": "ROUTE_PROTOCOL_HTTPS", "roles": []string{"ui"},
		"state": "ENDPOINT_STATE_STOPPED", "disabled": p.endpoint.Disabled, "revision": strconv.FormatInt(p.endpoint.Revision, 10), "from_the_future": 1}
	if p.address != (domain.Address{}) {
		e["state"] = "ENDPOINT_STATE_AVAILABLE"
		e["protocol"] = "ROUTE_PROTOCOL_" + strings.ToUpper(string(p.address.Protocol))
		e["address"] = map[string]any{"host": p.address.Host, "port": p.address.Port}
	}
	return e
}

func (p *pylon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	answer := func(code int, v any) {
		w.WriteHeader(code)
		must(p.T, json.NewEncoder(w).Encode(v))
	}
	call := func(name string, serve func() string) {
		if p.unavailable {
			p.calls = append(p.calls, name+" -> unavailable")
			answer(http.StatusServiceUnavailable, map[string]string{"error": p.secret})
		} else {
			p.calls = append(p.calls, name+" -> "+serve())
		}
		p.after()
	}
	switch r.Method + " " + r.URL.Path {
	case "GET /v1/routes/rt_1":
		call("GET route", func() string {
			access := map[string]any{"mode": p.route.Access.Mode, "policy_ref": p.route.Access.PolicyRef, "forward_authorization": p.route.ForwardAuthorization}
			if p.route.Access.RequiredRoleID != "" {
				access["required_role_id"] = p.route.Access.RequiredRoleID
			}
			l := p.route.Listener
			revision := strconv.FormatInt(p.route.Revision, 10)
			answer(http.StatusOK, map[string]any{"route": map[string]any{
				"id": p.route.RouteID, "project_id": p.route.ProjectID, "revision": revision, "status": map[string]any{"state": p.route.State},
				"listener": map[string]any{"bind": map[string]any{"scope": l.Scope, "address": l.Address}, "protocol": l.Protocol, "port": l.Port,
					"match": map[string]any{"host": p.route.Host, "path_prefix": "/"}, "tls_mode": "TLS_MODE_TERMINATE"},
				"upstream": map[string]any{"service_endpoint": map[string]any{"endpoint_id": p.route.EndpointID, "preserve_host": p.route.PreserveHost}},
				"access":   access,
			}})
			return revision
		})
	case "GET /v1/endpoints/ep_1":
		call("GET endpoint", func() string {
			answer(http.StatusOK, map[string]any{"endpoint": p.entry()})
			return strconv.FormatInt(p.endpoint.Revision, 10)
		})
	case "PATCH /v1/endpoints/ep_1":
		var in struct {
			EndpointID string `json:"endpoint_id"`
			Base       int64  `json:"base_revision,string"`
			Endpoint   struct {
				State    string   `json:"state"`
				Protocol string   `json:"protocol"`
				Roles    []string `json:"roles"`
				Address  *struct {
					Host string `json:"host"`
					Port int    `json:"port"`
				} `json:"address"`
			} `json:"endpoint"`
		}
		d := json.NewDecoder(r.Body)
		d.DisallowUnknownFields() // Starport names nothing that it can't change
		if err := d.Decode(&in); err != nil {
			p.Errorf("PATCH: %v", err)
		}
		var to domain.Address
		state, what := "ENDPOINT_STATE_STOPPED", "withdraw"
		if in.Endpoint.Address != nil {
			to = domain.Address{Protocol: domain.Protocol(lower(in.Endpoint.Protocol, "ROUTE_PROTOCOL_")), Host: in.Endpoint.Address.Host, Port: in.Endpoint.Address.Port}
			state, what = "ENDPOINT_STATE_AVAILABLE", "to unknown"
			for revision, a := range addresses {
				if a == to {
					what = "to " + revision
				}
			}
		}
		if in.EndpointID != "ep_1" || in.Endpoint.State != state || in.Endpoint.Protocol == "" || !slices.Equal(in.Endpoint.Roles, []string{"ui"}) {
			p.Errorf("PATCH with %+v", in)
		}
		apply := func() bool {
			if in.Base != p.endpoint.Revision {
				return false
			}
			p.endpoint.Revision++
			p.address = to
			return true
		}
		if p.hold {
			p.hold = false
			p.held = append(p.held, func() {
				if apply() {
					p.calls = append(p.calls, "late PATCH applied")
				}
			})
			answer(http.StatusGatewayTimeout, map[string]string{})
			return
		}
		call(fmt.Sprintf("PATCH endpoint %s base_revision %d", what, in.Base), func() string {
			if !apply() {
				answer(http.StatusConflict, map[string]string{"code": "stale_revision", "message": p.secret})
				return "stale_revision"
			}
			answer(http.StatusOK, map[string]any{"endpoint": p.entry()})
			return strconv.FormatInt(p.endpoint.Revision, 10)
		})
	case "GET /v1/node/publish":
		if p.nodeDown {
			answer(http.StatusBadGateway, map[string]string{"error": p.secret})
			return
		}
		ports := []map[string]any{}
		for revision, a := range addresses {
			ports = append(ports, map[string]any{"vm_id": p.workload(revision), "endpoint": "front", "host_port": a.Port, "address": hostPort(a)})
		}
		for _, hop := range []string{"loopback", "private_http"} {
			ports = append(ports, map[string]any{"vm_id": "vm_" + hop, "endpoint": "front", "address": hostPort(hopAddress(hop))})
		}
		answer(http.StatusOK, map[string]any{"settings": map[string]any{"addresses": []string{"10.0.1.7"}, "allowed_sources": p.sources}, "ports": ports})
	default:
		p.Errorf("Starport called %s %s", r.Method, r.URL.Path)
		answer(http.StatusTeapot, nil)
	}
}

// ingressService is what a daemon would run, against pylon over HTTP.
type ingressService struct {
	*pylon
	db    string
	store *sqlstore.Store
	*app.Ingress
	server *httptest.Server
	slot   domain.IngressSlot
	intent domain.IngressIntent
	id     domain.InstallationID
}

// newIngress has an installation at generation 3, whose slot leads to spr_2.
func newIngress(t *testing.T, db string, v vectors, prepare func(*ingressService)) *ingressService {
	t.Helper()
	start := v.Readbacks[0]
	p := &pylon{T: t, route: *start.Route, endpoint: *start.Endpoint, address: addresses["spr_2"], secret: "s3cr3t-" + "value",
		sources: []string{"10.0.0.5/32", "fd00::5"}, workload: func(revision string) string { return "vm_" + revision }}
	s := &ingressService{pylon: p, db: db, server: httptest.NewServer(p), intent: start.Intent.domain()}
	t.Cleanup(s.server.Close)
	s.open()
	t.Cleanup(func() { must(t, s.store.Close()) })
	s.id = s.installation(v.Slot.ProjectID, "10.90.1.0/24")
	p.setGen = func(generation int64) {
		// Ingress only looks at the generation. A stop doesn't wait for the deploy.
		_, err := s.store.Submit(t.Context(), domain.Change{Kind: domain.OperationStop, Caller: "user:ann", ProjectID: v.Slot.ProjectID,
			Installation: s.id, Expected: generation - 1, Key: strconv.FormatInt(generation, 10)})
		must(t, err)
	}
	p.setGen(2)
	p.setGen(3)
	if p.endpoint.InstallationID == "spi_1" {
		p.endpoint.InstallationID = string(s.id)
	}
	s.slot = slotOf(v, s.id)
	if prepare != nil {
		prepare(s)
	}
	must(t, s.store.ApproveIngressSlot(t.Context(), s.slot))
	return s
}

// installation makes one, at generation 1.
func (s *ingressService) installation(project, network string) domain.InstallationID {
	s.Helper()
	must(s.T, s.store.ApplyOperator(s.Context(), domain.Operator{Enrollments: []domain.Enrollment{{ID: "enr_" + project, ProjectID: project, Slug: "wiki",
		PinPrefix: project + ".", PinCredential: "pin-" + project, PullCredential: "pull", NetworkCIDR: network}}}))
	o, err := s.store.Submit(s.Context(), domain.Change{Kind: domain.OperationDeploy, Caller: "user:ann", ProjectID: project, Slug: "wiki",
		DisplayName: "Wiki", EnrollmentID: "enr_" + project, Key: "k", Release: &domain.Release{Components: []domain.Component{{Name: "web",
			Role: domain.RoleWorker, Image: domain.ImageRef{Repository: "web", Digest: digest("a")}, Cores: 1, MemoryMiB: 64}}}})
	must(s.T, err)
	return o.InstallationID
}

func slotOf(v vectors, id domain.InstallationID) domain.IngressSlot {
	return domain.IngressSlot{InstallationID: id, Name: v.Slot.Name, ProjectID: v.Slot.ProjectID, EndpointSource: v.Slot.Source,
		RouteID: v.Slot.RouteID, EndpointID: v.Slot.EndpointID, Host: v.Slot.Host, Listener: listenerOf(v.Slot.Listener),
		Access: accessOf(v.Slot.Access), ProxySources: []string{"10.0.0.5", "fd00::5"}}
}

func listenerOf(l wireListener) domain.Listener {
	return domain.Listener{Scope: domain.BindScope(lower(l.Scope, "BIND_SCOPE_")), Address: l.Address,
		Protocol: domain.Protocol(lower(l.Protocol, "ROUTE_PROTOCOL_")), Port: l.Port}
}

func accessOf(a wireAccess) domain.Access {
	return domain.Access{Mode: domain.AccessMode(lower(a.Mode, "ROUTE_ACCESS_MODE_")), PolicyRef: a.PolicyRef, RequiredRoleID: a.RequiredRoleID}
}

func (s *ingressService) open() {
	s.Helper()
	store, err := sqlstore.Open(s.Context(), s.db)
	must(s.T, err)
	client, err := peer.NewClient(s.server.URL, s.server.Client())
	must(s.T, err)
	s.store = store
	s.Ingress = app.NewIngress(store, peer.NewPylon(client), peer.NewNodes(map[string]*peer.Client{"node-1": client}))
}

func (s *ingressService) restart() {
	s.Helper()
	must(s.T, s.store.Close())
	s.open()
}

func (s *ingressService) target(revision string) domain.IngressTarget {
	return domain.IngressTarget{RevisionID: revision, Intent: s.intent, Node: "node-1", WorkloadID: "vm_" + revision, Endpoint: "front", Address: addresses[revision]}
}

// bind records that spr_2 is bound, and forgets the calls for it.
func (s *ingressService) bind() {
	s.Helper()
	b, err := s.Publish(s.Context(), s.id, 3, s.target("spr_2"))
	must(s.T, err)
	if b.State != domain.BindingBound || b.RevisionID != "spr_2" {
		s.Fatalf("%+v", b)
	}
	s.calls = nil
}

func (s *ingressService) expect(b domain.IngressBinding, err error, state domain.BindingState, cause error) {
	s.Helper()
	if b.State != state || !errors.Is(err, cause) || (err == nil) != (cause == nil) || (b.RevisionID != "") != (state == domain.BindingBound) {
		s.Errorf("got %s to %q, %v; want %s, %v; calls %q", b.State, b.RevisionID, err, state, cause, s.calls)
	}
	if err != nil && (strings.Contains(err.Error(), s.secret) || strings.Contains(err.Error(), s.server.URL)) {
		s.Errorf("the error tells too much: %v", err)
	}
	if errors.Is(err, domain.ErrStale) {
		return // a newer generation records its own
	}
	if stored, readErr := s.store.IngressBinding(s.Context(), s.id, "main"); readErr != nil || !reflect.DeepEqual(stored, b) {
		s.Errorf("recorded %+v, %v, want %+v", stored, readErr, b)
	}
}

func (s *ingressService) expectCalls(want ...string) {
	s.Helper()
	if !slices.Equal(s.calls, want) {
		s.Errorf("\n got %q\nwant %q", s.calls, want)
	}
}

func (s *ingressService) patches() (n int) {
	for _, c := range s.calls {
		if strings.HasPrefix(c, "PATCH") {
			n++
		}
	}
	return n
}

func eachIngress(t *testing.T, prepare func(*ingressService), test func(s *ingressService)) {
	t.Parallel()
	v := loadVectors(t)
	dbtest.Each(t, func(t *testing.T, db string) {
		s := newIngress(t, db, v, prepare)
		s.bind()
		test(s)
	})
}

var bindingErrors = map[domain.BindingState]error{
	domain.BindingMismatch: domain.ErrRouteMismatch, domain.BindingUnavailable: domain.ErrUnavailable,
}

// TestIngressReadbacks checks the contract's vectors for a revision that is
// already served.
func TestIngressReadbacks(t *testing.T) {
	t.Parallel()
	all := loadVectors(t)
	for _, v := range all.Readbacks {
		t.Run(v.ID, func(t *testing.T) {
			t.Parallel()
			dbtest.Each(t, func(t *testing.T, db string) {
				if v.ID == "listener-not-private" {
					// Such a slot can't even be approved.
					slot := slotOf(all, "ins_x")
					slot.Listener = listenerOf(*v.Slot.Listener)
					if err := slot.Validate(); !errors.Is(err, domain.ErrInvalid) {
						t.Errorf("got %v", err)
					}
					return
				}
				s := newIngress(t, db, all, func(s *ingressService) {
					if v.Slot.Listener != nil {
						s.slot.Listener = listenerOf(*v.Slot.Listener)
					}
					if v.Slot.Access != nil {
						s.slot.Access = accessOf(*v.Slot.Access)
					}
				})
				target := s.target("spr_2")
				target.Intent = v.Intent.domain()
				if v.Route == nil {
					s.unavailable = true
				} else {
					s.route, s.endpoint = *v.Route, *v.Endpoint
					if s.endpoint.InstallationID == "spi_1" {
						s.endpoint.InstallationID = string(s.id)
					}
					s.address = hopAddress(v.Endpoint.Hop)
					target.Address = s.address
					if v.Endpoint.Hop != "https_verified" {
						target.WorkloadID = "vm_" + v.Endpoint.Hop
					}
				}
				b, err := s.Publish(t.Context(), s.id, 3, target)
				state := domain.BindingState(lower(v.Binding.State, "INGRESS_BINDING_STATE_"))
				s.expect(b, err, state, bindingErrors[state])
				w := v.Binding
				if want := (domain.Verified{PrivateListener: w.PrivateListener, AccessPolicy: w.AccessPolicy, ForwardAuthorization: w.ForwardAuthorization,
					PreserveHost: w.PreserveHost, ProtectedHop: w.ProtectedHop}); b.Verified != want {
					t.Errorf("verified %+v, want %+v", b.Verified, want)
				}
				if withdrawn := int64(s.patches()); b.RouteRevision != w.RouteRevision || b.EndpointRevision != w.EndpointRevision+withdrawn {
					t.Errorf("revisions %d and %d after %d changes", b.RouteRevision, b.EndpointRevision, withdrawn)
				}
				if b.RouteID != "rt_1" || b.EndpointID != "ep_1" || b.Host != "wiki.example.com" {
					t.Errorf("a substitute was reported: %+v", b)
				}
				if state == domain.BindingBound && s.patches() != 0 {
					t.Errorf("changed needlessly: %q", s.calls)
				}
			})
		})
	}
}

// TestIngressSwitches replays the contract's vectors for a rollout from spr_2
// to spr_3: the calls to Pylon, what is reported, and what is served.
func TestIngressSwitches(t *testing.T) {
	t.Parallel()
	all := loadVectors(t)
	for _, v := range all.Switches {
		t.Run(v.ID, func(t *testing.T) {
			t.Parallel()
			dbtest.Each(t, func(t *testing.T, db string) {
				s := newIngress(t, db, all, nil)
				s.bind()
				s.changes = v.Changes
				b, err := s.Publish(t.Context(), s.id, 3, s.target("spr_3"))
				// Something changed after the last call: look again, after a restart.
				for s.changed || s.candidate {
					if i, err := s.store.Installation(t.Context(), s.id); err != nil || i.Generation != 3 {
						must(t, err)
						break // the rest is up to the newer generation
					}
					s.restart()
					if s.candidate && b.State == domain.BindingBound {
						b, err = s.Publish(t.Context(), s.id, 3, s.target("spr_2"))
					} else if s.changed {
						b, err = s.Recheck(t.Context(), s.id, 3, "main")
					}
					s.candidate = false
				}
				calls := v.Calls
				if v.ID == "candidate-failed" {
					// Whether a component works is for the rollout to find out. It then
					// publishes the old revision, which reads both once more.
					calls = slices.Insert(slices.Clone(calls), 5, "GET route -> 4", "GET endpoint -> 10")
				}
				s.expectCalls(calls...)
				state := domain.BindingState(lower(v.State, "INGRESS_BINDING_STATE_"))
				s.expect(b, err, state, bindingErrors[state])
				if s.serves() != v.After.Serves || s.endpoint.Revision != v.After.Revision || s.endpoint.Disabled != v.After.Disabled {
					t.Errorf("serves %q at revision %d, disabled %t; want %+v", s.serves(), s.endpoint.Revision, s.endpoint.Disabled, v.After)
				}
			})
		})
	}
}

// TestIngressLateWriteOfAnOlderGeneration: Pylon carries out a request of
// generation 3 only after generation 4 has looked, and found nothing to change.
func TestIngressLateWriteOfAnOlderGeneration(t *testing.T) {
	eachIngress(t, nil, func(s *ingressService) {
		s.hold = true
		b, err := s.Publish(s.Context(), s.id, 3, s.target("spr_3"))
		s.expect(b, err, domain.BindingUnavailable, domain.ErrUnavailable)
		s.setGen(4)
		s.restart()
		s.calls = nil

		_, err = s.Publish(s.Context(), s.id, 3, s.target("spr_3"))
		if !errors.Is(err, domain.ErrStale) || s.patches() != 0 {
			s.Errorf("the older generation goes on: %v, %q", err, s.calls)
		}
		s.calls = nil

		b, err = s.Recheck(s.Context(), s.id, 4, "main")
		s.expect(b, err, domain.BindingBound, nil)
		s.held[0]()
		s.expectCalls("GET route -> 4", "GET endpoint -> 9", "PATCH endpoint to spr_2 base_revision 9 -> 10", "GET route -> 4", "GET endpoint -> 10")
		if s.serves() != "spr_2" || b.Generation != 4 || b.RevisionID != "spr_2" {
			s.Errorf("serves %q, bound %+v", s.serves(), b)
		}
		s.calls = nil
		b, err = s.Recheck(s.Context(), s.id, 4, "main")
		s.expect(b, err, domain.BindingBound, nil)
		s.expectCalls("GET route -> 4", "GET endpoint -> 10")
	})
}

// TestIngressLateWriteBehindAWrongRoute: nothing is served and the route is
// wrong, but a request that would serve something is still on its way.
func TestIngressLateWriteBehindAWrongRoute(t *testing.T) {
	eachIngress(t, nil, func(s *ingressService) {
		s.address = domain.Address{}
		s.hold = true
		b, err := s.Publish(s.Context(), s.id, 3, s.target("spr_3"))
		s.expect(b, err, domain.BindingUnavailable, domain.ErrUnavailable)
		s.route.Access.PolicyRef = "pol_other"
		b, err = s.Recheck(s.Context(), s.id, 3, "main")
		s.expect(b, err, domain.BindingMismatch, domain.ErrRouteMismatch)
		s.held[0]()
		if s.serves() != "" {
			s.Errorf("serves %q behind a route that nobody approved", s.serves())
		}
	})
}

// TestIngressGenerationMovesDuringTheLastCheck: the endpoint is right, but it is
// for the newer generation to say so.
func TestIngressGenerationMovesDuringTheLastCheck(t *testing.T) {
	eachIngress(t, nil, func(s *ingressService) {
		s.changes = []change{{AfterCall: 4, Generation: 4}}
		b, err := s.Publish(s.Context(), s.id, 3, s.target("spr_3"))
		s.expect(b, err, domain.BindingPending, domain.ErrStale)
		b, err = s.Publish(s.Context(), s.id, 4, s.target("spr_3"))
		s.expect(b, err, domain.BindingBound, nil)
		if s.patches() != 1 {
			s.Errorf("%q", s.calls)
		}
	})
}

// TestIngressCandidateOnlyMismatch: the route fits what is served, so that stays.
func TestIngressCandidateOnlyMismatch(t *testing.T) {
	eachIngress(t, func(s *ingressService) {
		s.intent.PreserveHost, s.route.PreserveHost = false, false
	}, func(s *ingressService) {
		candidate := s.target("spr_3")
		candidate.Intent.PreserveHost = true
		b, err := s.Publish(s.Context(), s.id, 3, candidate)
		s.expect(b, err, domain.BindingMismatch, domain.ErrRouteMismatch)
		candidate = s.target("spr_3")
		candidate.Address.Protocol = domain.ProtocolHTTP // over the network, unprotected
		b, err = s.Publish(s.Context(), s.id, 3, candidate)
		s.expect(b, err, domain.BindingMismatch, domain.ErrRouteMismatch)
		if s.serves() != "spr_2" || s.patches() != 0 {
			s.Errorf("serves %q, %q", s.serves(), s.calls)
		}
	})
}

func TestIngressPendingRoute(t *testing.T) {
	eachIngress(t, nil, func(s *ingressService) {
		s.route.State = "ROUTE_STATE_PENDING"
		b, err := s.Publish(s.Context(), s.id, 3, s.target("spr_3"))
		s.expect(b, err, domain.BindingPending, domain.ErrUnavailable)
		if s.patches() != 0 || b.Verified != (domain.Verified{}) {
			s.Errorf("%q, %+v", s.calls, b)
		}
	})
}

// TestIngressChecksTheNode: only Pylon may reach the port, on IPv4 and on IPv6.
func TestIngressChecksTheNode(t *testing.T) {
	eachIngress(t, nil, func(s *ingressService) {
		for _, sources := range [][]string{
			nil,                            // nobody, so not Pylon either
			{"fd00::5"},                    // not over the family that is used
			{"0.0.0.0/0"},                  // everyone
			{"10.0.0.5", "::/0"},           // everyone on IPv6
			{"10.0.0.5", "10.0.0.6"},       // someone else
			{"10.0.0.5", "fd00::/64"},      // Pylon's neighbours
			{"10.0.0.0/24", "fd00::5"},     // the same on IPv4
			{"10.0.0.5", "not an address"}, // who knows
		} {
			s.sources = sources
			b, err := s.Publish(s.Context(), s.id, 3, s.target("spr_3"))
			s.expect(b, err, domain.BindingPending, domain.ErrNodeExposed)
		}
		s.sources = []string{"10.0.0.5"} // nobody on IPv6
		s.workload = func(string) string { return "vm_other" }
		b, err := s.Publish(s.Context(), s.id, 3, s.target("spr_3"))
		s.expect(b, err, domain.BindingPending, domain.ErrNodeExposed)
		s.nodeDown = true
		b, err = s.Publish(s.Context(), s.id, 3, s.target("spr_3"))
		s.expect(b, err, domain.BindingUnavailable, domain.ErrUnavailable)
		elsewhere := s.target("spr_3")
		elsewhere.Node = "node-2"
		b, err = s.Publish(s.Context(), s.id, 3, elsewhere)
		s.expect(b, err, domain.BindingPending, domain.ErrNotFound)
		if s.patches() != 0 {
			s.Errorf("%q", s.calls)
		}
		// Drift is withdrawn even while the node doesn't answer.
		s.route.Host = "other.example.com"
		b, err = s.Recheck(s.Context(), s.id, 3, "main")
		s.expect(b, err, domain.BindingMismatch, domain.ErrRouteMismatch)
		if s.serves() != "" {
			s.Errorf("serves %q", s.serves())
		}
		s.route.Host, s.nodeDown = "wiki.example.com", false
		s.workload = func(revision string) string { return "vm_" + revision }
		b, err = s.Publish(s.Context(), s.id, 3, s.target("spr_3"))
		s.expect(b, err, domain.BindingBound, nil)
	})
}

// TestIngressRouteSubstitution: an installation gets only the slots approved
// for it, and an operator can't give one endpoint to two.
func TestIngressRouteSubstitution(t *testing.T) {
	eachIngress(t, nil, func(s *ingressService) {
		ctx := s.Context()
		other := s.installation("prj_2", "10.90.2.0/24")
		refuse := func(err, cause error) {
			s.Helper()
			if !errors.Is(err, cause) {
				s.Errorf("got %v, want %v", err, cause)
			}
		}
		_, err := s.Publish(ctx, other, 1, s.target("spr_3"))
		refuse(err, domain.ErrPermissionDenied)
		_, err = s.Recheck(ctx, other, 1, "main")
		refuse(err, domain.ErrPermissionDenied)
		for _, name := range []string{"ep_1", "rt_1", "other"} {
			t := s.target("spr_3")
			t.Intent.Slot = name
			_, err = s.Publish(ctx, s.id, 3, t)
			refuse(err, domain.ErrPermissionDenied)
		}

		stolen := s.slot
		stolen.InstallationID = other
		refuse(s.store.ApproveIngressSlot(ctx, stolen), domain.ErrInvalid) // of another project
		stolen.ProjectID = "prj_2"
		refuse(s.store.ApproveIngressSlot(ctx, stolen), domain.ErrConflict)
		stolen.RouteID = "rt_2"
		refuse(s.store.ApproveIngressSlot(ctx, stolen), domain.ErrConflict)
		moved := s.slot
		moved.RouteID, moved.EndpointID = "rt_2", "ep_2"
		refuse(s.store.ApproveIngressSlot(ctx, moved), domain.ErrConflict) // ep_1 may still serve
		stolen.EndpointID = "ep_2"
		must(s.T, s.store.ApproveIngressSlot(ctx, stolen))
		_, err = s.Recheck(ctx, other, 1, "main")
		refuse(err, domain.ErrNotFound)

		if len(s.calls) != 0 {
			s.Errorf("%q", s.calls)
		}
		// A slot that an operator changes no longer fits the route.
		s.slot.Access.PolicyRef = "pol_new"
		must(s.T, s.store.ApproveIngressSlot(ctx, s.slot))
		b, err := s.Recheck(ctx, s.id, 3, "main")
		s.expect(b, err, domain.BindingMismatch, domain.ErrRouteMismatch)
		if s.serves() != "" {
			s.Errorf("serves %q", s.serves())
		}
	})
}

func TestIngressStoppedDuringAWrite(t *testing.T) {
	eachIngress(t, nil, func(s *ingressService) {
		ctx, cancel := context.WithCancel(s.Context())
		defer cancel()
		s.changes = []change{{AfterCall: 3, do: cancel}}
		b, err := s.Publish(ctx, s.id, 3, s.target("spr_3"))
		if b.State == domain.BindingBound || !errors.Is(err, context.Canceled) {
			s.Fatalf("%+v, %v", b, err)
		}
		s.mu.Lock() // the server may still be in the handler
		s.changes = nil
		s.mu.Unlock()
		s.restart()
		b, err = s.Publish(s.Context(), s.id, 3, s.target("spr_3"))
		s.expect(b, err, domain.BindingBound, nil)
		if s.serves() != "spr_3" {
			s.Errorf("serves %q", s.serves())
		}
	})
}
