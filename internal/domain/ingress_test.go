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
		VisibilityExternalPublic:  {"", ErrExposureUnsupported},
		"from_the_future":         {"", ErrInvalid},
	} {
		if got, err := v.Resolve(); got != want.is || !errors.Is(err, want.err) {
			t.Errorf("%q: got %q, %v", v, got, err)
		}
	}
	if errors.Is(ErrExposureUnsupported, ErrInvalid) {
		t.Error("callers can't tell a public ingress from an unknown one")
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
		"role":     func(s *IngressSlot) { s.Access = Access{Mode: AccessAuthenticated, RequiredRoleID: "role_1"} },
	} {
		s := slot()
		change(&s)
		if err := s.Validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, spoil := range map[string]func(*IngressSlot){
		"no route":               func(s *IngressSlot) { s.RouteID = "" },
		"no endpoint":            func(s *IngressSlot) { s.EndpointID = "" },
		"no host":                func(s *IngressSlot) { s.Host = "" },
		"public address":         func(s *IngressSlot) { s.Listener.Address = "192.0.2.1" },
		"every address":          func(s *IngressSlot) { s.Listener.Address = "" },
		"unspecified address":    func(s *IngressSlot) { s.Listener.Address = "0.0.0.0" },
		"another way to write":   func(s *IngressSlot) { s.Listener.Address = "FD00::5" },
		"scope and address":      func(s *IngressSlot) { s.Listener.Scope = ScopeLoopback },
		"unknown scope":          func(s *IngressSlot) { s.Listener.Scope = "public" },
		"plain http":             func(s *IngressSlot) { s.Listener.Protocol = ProtocolHTTP },
		"no port":                func(s *IngressSlot) { s.Listener.Port = 0 },
		"open without policy":    func(s *IngressSlot) { s.Access.PolicyRef = "" },
		"no access mode":         func(s *IngressSlot) { s.Access = Access{} },
		"no proxy":               func(s *IngressSlot) { s.ProxySources = nil },
		"a network as the proxy": func(s *IngressSlot) { s.ProxySources = []string{"10.0.0.0/8"} },
		"everyone as the proxy":  func(s *IngressSlot) { s.ProxySources = []string{"0.0.0.0"} },
	} {
		s := slot()
		spoil(&s)
		if err := s.Validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: got %v", name, err)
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
