// SPDX-License-Identifier: Apache-2.0

package domain

import (
	"errors"
	"testing"
)

func TestVisibility(t *testing.T) {
	for v, want := range map[Visibility]struct {
		is  Visibility
		err error
	}{
		VisibilityUnspecified:     {VisibilityInternalPrivate, nil},
		VisibilityInternalPrivate: {VisibilityInternalPrivate, nil},
		VisibilityExternalPublic:  {VisibilityExternalPublic, nil},
		"from_the_future":         {"", ErrInvalid},
	} {
		if got, err := v.Resolve(); got != want.is || !errors.Is(err, want.err) {
			t.Errorf("%q: got %q, %v", v, got, err)
		}
	}
	if errors.Is(ErrExposureUnsupported, ErrInvalid) {
		t.Error("callers can't tell a visibility that isn't approved from an unknown one")
	}
}

func TestIntent(t *testing.T) {
	good := IngressIntent{Slot: "main", Component: "web", Port: "http"}
	if got, err := good.Resolve(); err != nil || got.Visibility != VisibilityInternalPrivate {
		t.Errorf("%+v, %v", got, err)
	}
	for name, spoil := range map[string]func(*IngressIntent){
		"slot":       func(i *IngressIntent) { i.Slot = "" },
		"component":  func(i *IngressIntent) { i.Component = "" },
		"port":       func(i *IngressIntent) { i.Port = "" },
		"visibility": func(i *IngressIntent) { i.Visibility = "public" },
		"forwarding": func(i *IngressIntent) { i.ForwardAuthorization = true },
	} {
		i := good
		spoil(&i)
		if _, err := i.Resolve(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

func slot() IngressSlot {
	return IngressSlot{InstallationID: "ins_1", Name: "main", ProjectID: "prj_1", EndpointSource: "starport", RouteID: "rt_1", EndpointID: "ep_1",
		Host: "wiki.example.com", Listener: Listener{ScopePrivate, "10.0.0.5", ProtocolHTTPS, 443},
		Access: Access{Mode: AccessOpen, PolicyRef: "pol_1"}, ProxySources: []string{"10.0.0.5"}}
}

func TestSlotIsOnePrivateListener(t *testing.T) {
	for name, change := range map[string]func(*IngressSlot){
		"as it is": func(*IngressSlot) {},
		"overlay":  func(s *IngressSlot) { s.Listener.Address = "100.64.0.9" },
		"IPv6":     func(s *IngressSlot) { s.Listener.Address, s.ProxySources = "fd00::5", []string{"fd00::5"} },
		"loopback": func(s *IngressSlot) { s.Listener.Scope, s.Listener.Address = ScopeLoopback, "::1" },
		"public":   func(s *IngressSlot) { s.Visibility = VisibilityExternalPublic },
		"role":     func(s *IngressSlot) { s.Access = Access{Mode: AccessAuthenticated, RequiredRoleID: "role_1"} },
	} {
		s := slot()
		change(&s)
		if err := s.Validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, spoil := range map[string]func(*IngressSlot){
		"no route":                   func(s *IngressSlot) { s.RouteID = "" },
		"no endpoint":                func(s *IngressSlot) { s.EndpointID = "" },
		"unknown visibility":         func(s *IngressSlot) { s.Visibility = "public" },
		"public on a public address": func(s *IngressSlot) { s.Visibility, s.Listener.Address = VisibilityExternalPublic, "192.0.2.1" },
		"no host":                    func(s *IngressSlot) { s.Host = "" },
		"public address":             func(s *IngressSlot) { s.Listener.Address = "192.0.2.1" },
		"every address":              func(s *IngressSlot) { s.Listener.Address = "" },
		"unspecified address":        func(s *IngressSlot) { s.Listener.Address = "0.0.0.0" },
		"another way to write":       func(s *IngressSlot) { s.Listener.Address = "FD00::5" },
		"scope and address":          func(s *IngressSlot) { s.Listener.Scope = ScopeLoopback },
		"unknown scope":              func(s *IngressSlot) { s.Listener.Scope = "public" },
		"plain http":                 func(s *IngressSlot) { s.Listener.Protocol = ProtocolHTTP },
		"no port":                    func(s *IngressSlot) { s.Listener.Port = 0 },
		"open without policy":        func(s *IngressSlot) { s.Access.PolicyRef = "" },
		"no access mode":             func(s *IngressSlot) { s.Access = Access{} },
		"no proxy":                   func(s *IngressSlot) { s.ProxySources = nil },
		"a network as the proxy":     func(s *IngressSlot) { s.ProxySources = []string{"10.0.0.0/8"} },
		"everyone as the proxy":      func(s *IngressSlot) { s.ProxySources = []string{"0.0.0.0"} },
	} {
		s := slot()
		spoil(&s)
		if err := s.Validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

// TestVisibilityIsPartOfEveryCheck: both have to agree, and all else about a public slot is
// checked as it is for a private one.
func TestVisibilityIsPartOfEveryCheck(t *testing.T) {
	const private, public, unknown = VisibilityInternalPrivate, VisibilityExternalPublic, Visibility("from_the_future")
	to := Address{ProtocolHTTPS, "10.0.0.7", 30000}
	read := func(s IngressSlot) (Route, Endpoint) {
		return Route{ID: s.RouteID, ProjectID: s.ProjectID, EndpointID: s.EndpointID, Host: s.Host, PathPrefix: "/", Listener: s.Listener, Access: s.Access,
			State: RouteActive, PreserveHost: true}, Endpoint{ID: s.EndpointID, ProjectID: s.ProjectID, Source: s.EndpointSource,
			SourceRef: string(s.InstallationID), Address: to, Available: true}
	}
	for _, c := range []struct {
		approved, asked Visibility
		ok              bool
	}{
		{"", "", true}, {"", private, true}, {private, "", true}, {private, private, true}, {public, public, true},
		{"", public, false}, {private, public, false}, {public, "", false}, {public, private, false},
		{unknown, unknown, false}, {unknown, "", false}, {"", unknown, false}, {public, unknown, false}, {unknown, public, false},
	} {
		s := slot()
		s.Visibility = c.approved
		r, e := read(s)
		in := IngressIntent{Slot: "main", Visibility: c.asked, AppNativeAuth: true}
		if _, ok := s.Check(in, r, e, to); ok != c.ok {
			t.Errorf("Check: %q on a slot with %q: %t", c.asked, c.approved, ok)
		}
		if _, ok := s.CheckAll(in, []Route{r, r}, e, to); ok != c.ok {
			t.Errorf("CheckAll: %q on a slot with %q: %t", c.asked, c.approved, ok)
		}
	}
	for name, spoil := range map[string]func(*IngressSlot, *IngressIntent, *Route, *Address){
		"public listener": func(_ *IngressSlot, _ *IngressIntent, r *Route, _ *Address) { r.Listener.Scope = "public" },
		"plain http":      func(_ *IngressSlot, _ *IngressIntent, r *Route, _ *Address) { r.Listener.Protocol = ProtocolHTTP },
		"another host":    func(_ *IngressSlot, _ *IngressIntent, r *Route, _ *Address) { r.Host = "other.example.com" },
		"another policy":  func(_ *IngressSlot, _ *IngressIntent, r *Route, _ *Address) { r.Access.PolicyRef = "pol_2" },
		"no sign-in":      func(_ *IngressSlot, in *IngressIntent, _ *Route, _ *Address) { in.AppNativeAuth = false },
		"forwarding":      func(_ *IngressSlot, _ *IngressIntent, r *Route, _ *Address) { r.ForwardAuthorization = true },
		"host isn't preserved": func(_ *IngressSlot, in *IngressIntent, r *Route, _ *Address) {
			in.PreserveHost, r.PreserveHost = true, false
		},
		"hop in the clear": func(_ *IngressSlot, in *IngressIntent, _ *Route, to *Address) {
			in.RequireProtectedHop, to.Protocol = true, ProtocolHTTP
		},
		"certificate of the app": func(s *IngressSlot, _ *IngressIntent, _ *Route, _ *Address) {
			s.UpstreamTLS = UpstreamTLS{ServerName: "a.apps.example", CASource: CASourceSystem}
		},
	} {
		s, to := slot(), to
		s.Visibility = public
		r, e := read(s)
		in := IngressIntent{Slot: "main", Visibility: public, AppNativeAuth: true}
		spoil(&s, &in, &r, &to)
		if _, ok := s.Check(in, r, e, to); ok {
			t.Errorf("%s: a public ingress fits", name)
		}
	}
}

func TestTarget(t *testing.T) {
	good := IngressTarget{RevisionID: "spr_1", Node: "n", WorkloadID: "vm", Endpoint: "front",
		Intent: IngressIntent{Slot: "main", Component: "web", Port: "http"}, Address: Address{ProtocolHTTP, "::ffff:10.0.0.7", 80}}
	if got, err := good.Resolve(); err != nil || got.Address.Host != "10.0.0.7" {
		t.Errorf("%+v, %v", got, err)
	}
	for name, spoil := range map[string]func(*IngressTarget){
		"revision":  func(i *IngressTarget) { i.RevisionID = "" },
		"node":      func(i *IngressTarget) { i.Node = "" },
		"workload":  func(i *IngressTarget) { i.WorkloadID = "" },
		"host name": func(i *IngressTarget) { i.Address.Host = "localhost" },
		"any host":  func(i *IngressTarget) { i.Address.Host = "::" },
		"port":      func(i *IngressTarget) { i.Address.Port = 65536 },
		"protocol":  func(i *IngressTarget) { i.Address.Protocol = "tcp" },
	} {
		i := good
		spoil(&i)
		if _, err := i.Resolve(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

func TestNodeOnIPv6(t *testing.T) {
	s := slot()
	s.ProxySources = []string{"10.0.0.5", "fd00::5"}
	target := IngressTarget{WorkloadID: "vm", Endpoint: "front", Address: Address{ProtocolHTTPS, "fd00::7", 30000}}
	ports := []PublishedPort{{"vm", "front", "[fd00::7]:30000"}}
	for _, c := range []struct {
		sources []string
		ok      bool
	}{
		{[]string{"fd00::5"}, true},
		{[]string{"10.0.0.5/32", "fd00::5/128"}, true},
		{[]string{"10.0.0.5"}, false},
		{[]string{"fd00::5", "0.0.0.0/0"}, false},
		{[]string{"fd00::5", "::/0"}, false},
		{nil, false},
	} {
		if err := s.CheckNode(target, NodePublishing{AllowedSources: c.sources, Ports: ports}); (err == nil) != c.ok || err != nil && !errors.Is(err, ErrNodeExposed) {
			t.Errorf("%v: got %v", c.sources, err)
		}
	}
	if err := s.CheckNode(target, NodePublishing{AllowedSources: []string{"fd00::5"}, Ports: ports, Failed: true}); !errors.Is(err, ErrNodeExposed) {
		t.Errorf("a node that failed to apply its rules: %v", err)
	}
}
