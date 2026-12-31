// SPDX-License-Identifier: Apache-2.0

package peer

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"strings"

	pylonv1 "github.com/Work-Fort/Proto/gen/go/workfort/pylon/v1"
	"github.com/Work-Fort/Proto/wire"

	"github.com/Work-Fort/Starport/internal/domain"
)

// Pylon implements domain.Gateway. It has no way to change a route.
type Pylon struct {
	client *Client
	// readers are the instances that serve routes.
	readers []*Client
}

var _ domain.Gateway = (*Pylon)(nil)

// NewPylon returns the gateway that c calls. instances are all that serve routes, if
// that isn't c alone.
func NewPylon(c *Client, instances ...*Client) *Pylon {
	if len(instances) == 0 {
		instances = []*Client{c}
	}
	return &Pylon{client: c, readers: instances}
}

// Routes implements domain.Gateway.
func (p *Pylon) Routes(ctx context.Context, id string) (routes []domain.Route, err error) {
	for _, c := range p.readers {
		r, e := readRoute(ctx, c, id)
		if e != nil {
			err = errors.Join(err, e)
			continue
		}
		routes = append(routes, r)
	}
	return routes, err
}

func readRoute(ctx context.Context, c *Client, id string) (domain.Route, error) {
	var out pylonv1.GetRouteResponse
	status, refusal, err := c.call(ctx, http.MethodGet, nil, &out, "v1", "routes", id)
	if err != nil {
		return domain.Route{}, err
	}
	if status != http.StatusOK {
		var e pylonv1.RouteError
		_ = wire.Unmarshal(refusal, &e) // without a code it says nothing
		return domain.Route{}, unread(status, e.GetCode())
	}
	r := out.GetRoute()
	if r == nil {
		return domain.Route{}, unread(status, "")
	}
	l, upstream := r.GetListener(), r.GetUpstream().GetServiceEndpoint()
	route := domain.Route{
		ID: r.GetId(), ProjectID: r.GetProjectId(), EndpointID: upstream.GetEndpointId(),
		Host: l.GetMatch().GetHost(), PathPrefix: l.GetMatch().GetPathPrefix(),
		Listener: domain.Listener{
			Scope:    domain.BindScope(name(l.GetBind().GetScope().String(), "BIND_SCOPE_")),
			Address:  canonical(l.GetBind().GetAddress()),
			Protocol: protocol(l.GetProtocol()), Port: int(l.GetPort()),
		},
		Access: domain.Access{
			Mode:      domain.AccessMode(name(r.GetAccess().GetMode().String(), "ROUTE_ACCESS_MODE_")),
			PolicyRef: r.GetAccess().GetPolicyRef(), RequiredRoleID: r.GetAccess().GetRequiredRoleId(),
		},
		State:                domain.RouteState(name(r.GetStatus().GetState().String(), "ROUTE_STATE_")),
		ForwardAuthorization: r.GetAccess().GetForwardAuthorization(),
		PreserveHost:         upstream.GetPreserveHost(),
		UpstreamHTTPS:        upstream.GetProtocol() == pylonv1.RouteProtocol_ROUTE_PROTOCOL_HTTPS,
		UpstreamServerName:   upstream.GetTlsServerName(),
		UpstreamCASource:     caSource(upstream.GetTlsCaSource()),
		Revision:             r.GetRevision(),
	}
	if route.PathPrefix == "" {
		route.PathPrefix = "/"
	}
	if route.Listener.Protocol == domain.ProtocolHTTPS {
		if route.Listener.Port == 0 {
			route.Listener.Port = 443
		}
		if m := l.GetTlsMode(); m != pylonv1.TlsMode_TLS_MODE_UNSPECIFIED && m != pylonv1.TlsMode_TLS_MODE_TERMINATE {
			route.Listener.Protocol = "" // not HTTPS that Pylon terminates
		}
	}
	return route, nil
}

// CatalogSources implements domain.CatalogApprovals. Any refusal means that it isn't known
// what the Fort approves.
func (p *Pylon) CatalogSources(ctx context.Context) ([]domain.CatalogSource, error) {
	var out pylonv1.ListCatalogSourcesResponse
	status, _, err := p.client.call(ctx, http.MethodGet, nil, &out, "api", "catalog-sources")
	if err != nil {
		return nil, fmt.Errorf("catalog sources: %w", err)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("catalog sources: pylon answered %d: %w", status, domain.ErrUnavailable)
	}
	var sources []domain.CatalogSource
	for _, s := range out.GetCatalogSources() {
		sources = append(sources, domain.CatalogSource{ID: s.GetId(), URL: s.GetUrl()})
	}
	return sources, nil
}

// Endpoint implements domain.Gateway.
func (p *Pylon) Endpoint(ctx context.Context, id string) (domain.Endpoint, error) {
	var out pylonv1.GetEndpointResponse
	status, refusal, err := p.client.call(ctx, http.MethodGet, nil, &out, "v1", "endpoints", id)
	if err != nil {
		return domain.Endpoint{}, err
	}
	if status != http.StatusOK {
		return domain.Endpoint{}, unread(status, endpointCode(refusal))
	}
	e := out.GetEndpoint()
	if e == nil {
		return domain.Endpoint{}, unread(status, "")
	}
	return domain.Endpoint{
		ID: e.GetEndpointId(), ProjectID: e.GetProjectId(), Source: e.GetSource(), SourceRef: e.GetSourceRef(),
		Address: domain.Address{Protocol: protocol(e.GetProtocol()), Host: canonical(e.GetAddress().GetHost()), Port: int(e.GetAddress().GetPort())},
		// A state that isn't known may well serve.
		Available: e.GetState() != pylonv1.EndpointState_ENDPOINT_STATE_STOPPED && e.GetState() != pylonv1.EndpointState_ENDPOINT_STATE_MISSING,
		Disabled:  e.GetDisabled(), Roles: e.GetRoles(), Revision: e.GetRevision(),
	}, nil
}

// PointEndpoint implements domain.Gateway.
func (p *Pylon) PointEndpoint(ctx context.Context, e domain.Endpoint, to *domain.Address) (int64, error) {
	entry := &pylonv1.EndpointEntry{Roles: e.Roles, State: pylonv1.EndpointState_ENDPOINT_STATE_STOPPED}
	speaks := e.Address.Protocol
	if to != nil {
		speaks = to.Protocol
		entry.State = pylonv1.EndpointState_ENDPOINT_STATE_AVAILABLE
		entry.Address = &pylonv1.EndpointAddress{Host: to.Host, Port: uint32(to.Port)} //nolint:gosec // the domain bounds it
	}
	entry.Protocol = pylonv1.RouteProtocol(pylonv1.RouteProtocol_value["ROUTE_PROTOCOL_"+strings.ToUpper(string(speaks))])
	var out pylonv1.UpdateEndpointResponse
	status, refusal, err := p.client.call(ctx, http.MethodPatch,
		&pylonv1.UpdateEndpointRequest{EndpointId: e.ID, Endpoint: entry, BaseRevision: e.Revision}, &out, "v1", "endpoints", e.ID)
	if err != nil {
		return 0, err
	}
	if status == http.StatusOK {
		return out.GetEndpoint().GetRevision(), nil
	}
	code := endpointCode(refusal)
	switch {
	case status == http.StatusConflict && code == "stale_revision":
		return 0, domain.ErrStaleRevision
	case status >= 400 && status < 500 && code != "":
		return 0, fmt.Errorf("pylon answered %d: %w", status, domain.ErrRefused)
	}
	// Pylon may have stored the change before it failed, and anything without a
	// code didn't come from its endpoint registry.
	return 0, fmt.Errorf("pylon answered %d: %w", status, domain.ErrUnavailable)
}

func endpointCode(refusal []byte) string {
	var e pylonv1.EndpointError
	_ = wire.Unmarshal(refusal, &e) // without a code it says nothing
	return e.GetCode()
}

// unread is for an answer without a route or endpoint. Only Pylon's own code says
// that there is none.
func unread(status int, code string) error {
	if status == http.StatusNotFound && code == "not_found" {
		return fmt.Errorf("in pylon: %w", domain.ErrNotFound)
	}
	return fmt.Errorf("pylon answered %d: %w", status, domain.ErrUnavailable)
}

// name shortens the name of an enum value. An unspecified one has the name
// "unspecified", which is none that the domain knows: Pylon stores its defaults,
// and wire drops values that are newer than this program.
func name(value, prefix string) string { return strings.ToLower(strings.TrimPrefix(value, prefix)) }

func caSource(s pylonv1.UpstreamCASource) domain.CASource {
	if s == pylonv1.UpstreamCASource_UPSTREAM_CA_SOURCE_UNSPECIFIED {
		return domain.CASourceUnspecified
	}
	return domain.CASource(name(s.String(), "UPSTREAM_CA_SOURCE_"))
}

func protocol(p pylonv1.RouteProtocol) domain.Protocol {
	return domain.Protocol(name(p.String(), "ROUTE_PROTOCOL_"))
}

// canonical writes an IP address in the one way that the domain compares.
func canonical(host string) string {
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.Unmap().String()
	}
	return host
}
