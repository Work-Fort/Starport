// SPDX-License-Identifier: Apache-2.0

package domain

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"
)

// Visibility says who can reach an ingress.
type Visibility string

// The visibilities. An unspecified one means private.
const (
	VisibilityUnspecified     Visibility = ""
	VisibilityInternalPrivate Visibility = "internal_private"
	VisibilityExternalPublic  Visibility = "external_public"
)

// Resolve returns the visibility that v asks for. It never makes a public
// request private, or an unknown one anything.
func (v Visibility) Resolve() (Visibility, error) {
	switch v {
	case VisibilityUnspecified, VisibilityInternalPrivate:
		return VisibilityInternalPrivate, nil
	case VisibilityExternalPublic:
		return VisibilityExternalPublic, nil
	}
	return "", fmt.Errorf("visibility %q is %w", string(v), ErrInvalid)
}

// IngressIntent asks for traffic from an ingress slot to a port of a front
// component. It can't name a route, an endpoint, a host or an address: those
// come from the slot.
type IngressIntent struct {
	Slot       string     `json:"ingress_slot"`
	Component  string     `json:"front_component"`
	Port       string     `json:"front_port"`
	Visibility Visibility `json:"visibility,omitempty"`
	// AppNativeAuth: the app signs its users in itself, so the route must be open.
	// Otherwise the route must ask for a sign-in.
	AppNativeAuth        bool `json:"app_native_auth,omitempty"`
	ForwardAuthorization bool `json:"forward_authorization,omitempty"`
	PreserveHost         bool `json:"preserve_host,omitempty"`
	RequireProtectedHop  bool `json:"require_protected_upstream_hop,omitempty"`
}

// Resolve checks the intent and fills in its visibility.
func (i IngressIntent) Resolve() (IngressIntent, error) {
	for _, f := range []struct{ name, value string }{
		{"ingress slot", i.Slot}, {"front component", i.Component}, {"front port", i.Port},
	} {
		if f.value == "" {
			return i, fmt.Errorf("an empty %s is %w", f.name, ErrInvalid)
		}
	}
	if i.ForwardAuthorization && !i.AppNativeAuth {
		return i, fmt.Errorf("forwarding Authorization to an app without its own sign-in is %w", ErrInvalid)
	}
	var err error
	i.Visibility, err = i.Visibility.Resolve()
	return i, err
}

// Protocol is what a listener, a service or a port of a component speaks.
type Protocol string

// The protocols. A front port and a listener never have ProtocolTCP.
const (
	ProtocolHTTP  Protocol = "http"
	ProtocolHTTPS Protocol = "https"
	ProtocolTCP   Protocol = "tcp"
)

// BindScope is the kind of interface a listener is on. Any other value than
// the two below isn't known to be private.
type BindScope string

// The private scopes.
const (
	ScopeLoopback BindScope = "loopback"
	ScopePrivate  BindScope = "private"
)

// AccessMode is how a route admits callers.
type AccessMode string

// The access modes that an ingress slot may have.
const (
	AccessAuthenticated AccessMode = "authenticated"
	AccessOpen          AccessMode = "open"
)

// Listener is where a route takes traffic.
type Listener struct {
	Scope    BindScope `json:"scope"`
	Address  string    `json:"address"`
	Protocol Protocol  `json:"protocol"`
	Port     int       `json:"port"`
}

// Access is who a route admits.
type Access struct {
	Mode           AccessMode `json:"mode"`
	PolicyRef      string     `json:"policy_ref,omitempty"`
	RequiredRoleID string     `json:"required_role_id,omitempty"`
}

// IngressSlot is what an operator approved for one installation: the one route
// and endpoint that it may use, and how they must be set up. Nothing in it ever
// comes from a request.
type IngressSlot struct {
	InstallationID InstallationID `json:"-"`
	Name           string         `json:"name"`
	ProjectID      string         `json:"-"`               // that of the installation
	EndpointSource string         `json:"endpoint_source"` // who Starport is to Pylon
	RouteID        string         `json:"pylon_route_id"`
	EndpointID     string         `json:"pylon_endpoint_id"`
	Host           string         `json:"host"`
	// Visibility is the only one that an intent for the slot may have. Without one the
	// slot is private. A public slot has a private listener too: the public reaches it
	// through an edge proxy or a tunnel.
	Visibility Visibility `json:"visibility,omitempty"`
	Listener   Listener   `json:"listener"`
	Access     Access     `json:"access"`
	// ProxySources are the addresses that Pylon connects from. Nothing else may
	// reach a published port.
	ProxySources []string `json:"proxy_sources"`
	// UpstreamTLS is the certificate that Pylon must expect of the app.
	UpstreamTLS
}

// carrierNAT is not public, and private overlay networks use it.
var carrierNAT = netip.MustParsePrefix("100.64.0.0/10")

// Exposes reports whether the slot is for intents with exactly this visibility. One that
// isn't known fits nothing, on either side.
func (s IngressSlot) Exposes(v Visibility) bool {
	approved, err := s.Visibility.Resolve()
	if err != nil {
		return false
	}
	asked, err := v.Resolve()
	return err == nil && asked == approved
}

// Validate refuses slots that aren't one exact private HTTPS listener.
func (s IngressSlot) Validate() error {
	for _, f := range []struct{ name, value string }{
		{"installation ID", string(s.InstallationID)}, {"slot name", s.Name}, {"project ID", s.ProjectID},
		{"endpoint source", s.EndpointSource}, {"route ID", s.RouteID}, {"endpoint ID", s.EndpointID}, {"host", s.Host},
	} {
		if f.value == "" {
			return fmt.Errorf("an empty %s is %w", f.name, ErrInvalid)
		}
	}
	if _, err := s.Visibility.Resolve(); err != nil {
		return err
	}
	if s.Listener.Protocol != ProtocolHTTPS || s.Listener.Port < 1 || s.Listener.Port > 65535 {
		return fmt.Errorf("a listener other than https on a port is %w", ErrInvalid)
	}
	ip, err := netip.ParseAddr(s.Listener.Address)
	private := err == nil && ip.Zone() == "" && !ip.Is4In6() && ip.String() == s.Listener.Address
	switch s.Listener.Scope {
	case ScopeLoopback:
		private = private && ip.IsLoopback()
	case ScopePrivate:
		private = private && (ip.IsPrivate() || carrierNAT.Contains(ip))
	default:
		private = false
	}
	if !private {
		return fmt.Errorf("a listener without a private address of its scope is %w", ErrInvalid)
	}
	switch {
	case s.Access.Mode == AccessOpen && s.Access.PolicyRef != "" && s.Access.RequiredRoleID == "":
	case s.Access.Mode == AccessAuthenticated && s.Access.PolicyRef == "":
	default:
		return fmt.Errorf("the access policy is %w", ErrInvalid)
	}
	if len(s.ProxySources) == 0 {
		return fmt.Errorf("a slot without proxy sources is %w", ErrInvalid)
	}
	for _, source := range s.ProxySources {
		if ip, err := netip.ParseAddr(source); err != nil || ip.Zone() != "" || ip.Is4In6() || ip.IsUnspecified() || ip.IsMulticast() || ip.String() != source {
			return fmt.Errorf("a proxy source that isn't one address is %w", ErrInvalid)
		}
	}
	return s.UpstreamTLS.Validate()
}

// Route is an operator's route as Pylon returned it.
type Route struct {
	ID                   string
	ProjectID            string
	EndpointID           string
	Host                 string
	PathPrefix           string
	Listener             Listener
	Access               Access
	State                RouteState
	ForwardAuthorization bool
	PreserveHost         bool
	// UpstreamHTTPS: Pylon speaks HTTPS to the endpoint whatever that says.
	UpstreamHTTPS bool
	// UpstreamServerName and UpstreamCASource are what Pylon verifies then. A source
	// that isn't known is none of the CASources.
	UpstreamServerName string
	UpstreamCASource   CASource
	Revision           int64
}

// RouteState is whether a route serves. Any other value than these two means
// that it doesn't.
type RouteState string

// The route states.
const (
	RouteActive  RouteState = "active"
	RoutePending RouteState = "pending"
)

// Endpoint is an entry of Pylon's endpoint registry as Pylon returned it.
type Endpoint struct {
	ID        string
	ProjectID string
	Source    string
	SourceRef string // the installation
	Address   Address
	Available bool
	Disabled  bool // by an operator
	Roles     []string
	Revision  int64 // not that of the route
}

// Address is where a service answers.
type Address struct {
	Protocol Protocol
	Host     string
	Port     int
}

// IngressTarget is a port of a running revision that an ingress may lead to.
type IngressTarget struct {
	RevisionID string
	Intent     IngressIntent
	Node       string // the node it runs on
	WorkloadID string // the node's own ID of what runs there
	Endpoint   string // the name of its published port
	Address    Address
}

// Resolve checks the target and its intent. The address is an IP address, so
// that it means the same to everyone, and is written in one way only.
func (t IngressTarget) Resolve() (IngressTarget, error) {
	for _, f := range []struct{ name, value string }{
		{"revision ID", t.RevisionID}, {"node", t.Node}, {"workload ID", t.WorkloadID}, {"endpoint name", t.Endpoint},
	} {
		if f.value == "" {
			return t, fmt.Errorf("an empty %s is %w", f.name, ErrInvalid)
		}
	}
	ip, err := netip.ParseAddr(t.Address.Host)
	if err != nil || ip.Zone() != "" || ip.IsUnspecified() || ip.IsMulticast() || t.Address.Port < 1 || t.Address.Port > 65535 ||
		(t.Address.Protocol != ProtocolHTTP && t.Address.Protocol != ProtocolHTTPS) {
		return t, fmt.Errorf("the address of revision %s is %w", t.RevisionID, ErrInvalid)
	}
	t.Address.Host = ip.Unmap().String()
	t.Intent, err = t.Intent.Resolve()
	return t, err
}

// Verified says what was found as required when route and endpoint were read.
type Verified struct {
	PrivateListener      bool
	AccessPolicy         bool
	ForwardAuthorization bool
	PreserveHost         bool
	ProtectedHop         bool
	// The next two are only what the route is configured with, not that an app showed
	// such a certificate.
	UpstreamServerName string `json:",omitempty"`
	UpstreamInternalCA bool   `json:",omitempty"`
}

// CheckAll is Check for the route as each Pylon that serves it returned it. All of them
// have to fit, and only what all have counts as verified.
func (s IngressSlot) CheckAll(in IngressIntent, routes []Route, e Endpoint, to Address) (Verified, bool) {
	if len(routes) == 0 {
		return Verified{}, false
	}
	all, fits := s.Check(in, routes[0], e, to)
	for _, r := range routes[1:] {
		v, ok := s.Check(in, r, e, to)
		fits = fits && ok
		all.PrivateListener = all.PrivateListener && v.PrivateListener
		all.AccessPolicy = all.AccessPolicy && v.AccessPolicy
		all.ForwardAuthorization = all.ForwardAuthorization && v.ForwardAuthorization
		all.PreserveHost = all.PreserveHost && v.PreserveHost
		all.ProtectedHop = all.ProtectedHop && v.ProtectedHop
		all.UpstreamInternalCA = all.UpstreamInternalCA && v.UpstreamInternalCA
		if all.UpstreamServerName != v.UpstreamServerName {
			all.UpstreamServerName = ""
		}
	}
	return all, fits
}

// Owns reports whether e is the slot's endpoint, and Starport's to change.
func (s IngressSlot) Owns(e Endpoint) bool {
	return e.ID == s.EndpointID && e.ProjectID == s.ProjectID && e.Source == s.EndpointSource && e.SourceRef == string(s.InstallationID)
}

// Check compares what was read with what the slot and the intent require, for
// an endpoint at address to. The route may still be pending.
func (s IngressSlot) Check(in IngressIntent, r Route, e Endpoint, to Address) (Verified, bool) {
	l := r.Listener
	v := Verified{
		// Private is what the listener is, not what the access mode says.
		PrivateListener:      l == s.Listener && l.Protocol == ProtocolHTTPS && (l.Scope == ScopeLoopback || l.Scope == ScopePrivate),
		AccessPolicy:         r.Access == s.Access && (r.Access.Mode == AccessOpen) == in.AppNativeAuth,
		ForwardAuthorization: r.ForwardAuthorization,
		PreserveHost:         r.PreserveHost,
		// A private address alone doesn't protect anything.
		ProtectedHop:       r.UpstreamHTTPS || to.Protocol == ProtocolHTTPS || to.Host == "127.0.0.1" || to.Host == "::1",
		UpstreamServerName: r.UpstreamServerName,
		UpstreamInternalCA: r.UpstreamCASource == CASourceInternal,
	}
	// Pylon only verifies the app if the route itself says HTTPS.
	identity := s.ServerName == "" || r.UpstreamServerName == s.ServerName && r.UpstreamCASource == s.CASource &&
		r.UpstreamHTTPS && to.Protocol == ProtocolHTTPS
	ok := s.Exposes(in.Visibility) && s.Owns(e) && !e.Disabled &&
		r.ID == s.RouteID && r.ProjectID == s.ProjectID && r.EndpointID == s.EndpointID && r.Host == s.Host && r.PathPrefix == "/" &&
		(r.State == RouteActive || r.State == RoutePending) &&
		v.PrivateListener && v.AccessPolicy && identity &&
		v.ForwardAuthorization == in.ForwardAuthorization &&
		(v.PreserveHost || !in.PreserveHost) &&
		(v.ProtectedHop || !in.RequireProtectedHop && !in.ForwardAuthorization)
	return v, ok
}

// NodePublishing is how a node publishes ports, as that node itself says.
type NodePublishing struct {
	// AllowedSources are addresses or prefixes. The node drops all others, and a
	// family without an entry entirely.
	AllowedSources []string
	Ports          []PublishedPort
	Failed         bool // the node couldn't apply its settings
}

// PublishedPort is a port of a workload on an address of the node.
type PublishedPort struct {
	WorkloadID string
	Endpoint   string
	Address    string // host and port
}

// CheckNode refuses a target unless its own node publishes it, to the slot's
// proxy sources and nobody else on IPv4 and IPv6.
func (s IngressSlot) CheckNode(t IngressTarget, n NodePublishing) error {
	if n.Failed {
		return fmt.Errorf("node %s has not applied its settings: %w", t.Node, ErrNodeExposed)
	}
	host, err := netip.ParseAddr(t.Address.Host)
	if err != nil {
		return fmt.Errorf("the address of revision %s is %w", t.RevisionID, ErrInvalid)
	}
	at := netip.AddrPortFrom(host.Unmap(), uint16(t.Address.Port)) //nolint:gosec // Resolve bounds it
	if !slices.ContainsFunc(n.Ports, func(p PublishedPort) bool {
		a, err := netip.ParseAddrPort(p.Address)
		return err == nil && p.WorkloadID == t.WorkloadID && p.Endpoint == t.Endpoint && netip.AddrPortFrom(a.Addr().Unmap(), a.Port()) == at
	}) {
		return fmt.Errorf("node %s does not publish revision %s at its address: %w", t.Node, t.RevisionID, ErrNodeExposed)
	}
	reachable := false
	for _, source := range n.AllowedSources {
		ip, ok := single(source)
		if !ok || !slices.Contains(s.ProxySources, ip.String()) {
			return fmt.Errorf("node %s admits others than the proxy: %w", t.Node, ErrNodeExposed)
		}
		reachable = reachable || ip.Is4() == at.Addr().Is4()
	}
	if !reachable {
		return fmt.Errorf("node %s does not admit the proxy: %w", t.Node, ErrNodeExposed)
	}
	return nil
}

// single returns the address that source stands for, if it is only one.
func single(source string) (netip.Addr, bool) {
	if !strings.Contains(source, "/") {
		ip, err := netip.ParseAddr(source)
		return ip.Unmap(), err == nil
	}
	p, err := netip.ParsePrefix(source)
	return p.Addr().Unmap(), err == nil && p.IsSingleIP()
}

// BindingState says whether an ingress works as intended.
type BindingState string

// The binding states. Mismatch doesn't prove that the traffic was withdrawn, and
// unavailable means that nothing is known.
const (
	BindingPending     BindingState = "pending"
	BindingBound       BindingState = "bound"
	BindingMismatch    BindingState = "mismatch"
	BindingUnavailable BindingState = "unavailable"
)

// IngressBinding is what was found for one ingress slot. RouteID, EndpointID and
// Host are always those of the slot, never what was found instead.
type IngressBinding struct {
	InstallationID InstallationID
	Generation     int64 // of the installation, when it was checked
	Intent         IngressIntent
	State          BindingState
	RouteID        string
	EndpointID     string
	Host           string
	RevisionID     string // only if bound
	Verified       Verified
	// The revisions that were read, 0 if they weren't.
	RouteRevision    int64
	EndpointRevision int64
	VerifiedAt       time.Time
}

// EndpointWrite is a change of an endpoint that Pylon may still make: it is
// recorded before the request, and removed once the answer is known.
//
// Pylon refuses it as soon as the endpoint is no longer at BaseRevision, but
// knows nothing of generations. So a later generation, which reads the endpoint
// at that revision, can't rely on what it read until it has made a change itself.
type EndpointWrite struct {
	ID             string
	InstallationID InstallationID
	Slot           string
	Generation     int64
	BaseRevision   int64
}
