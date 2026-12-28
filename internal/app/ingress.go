// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/Work-Fort/Starport/internal/domain"
)

const (
	// maxRounds bounds how often an endpoint that keeps changing is read again.
	maxRounds     = 5
	settleTimeout = 5 * time.Second
)

// Ingress puts running revisions behind the routes that operators approved. It
// only ever changes Starport's own endpoint.
type Ingress struct {
	store   domain.IngressStore
	gateway domain.Gateway
	nodes   domain.Nodes
}

// NewIngress returns an Ingress.
func NewIngress(store domain.IngressStore, gateway domain.Gateway, nodes domain.Nodes) *Ingress {
	return &Ingress{store: store, gateway: gateway, nodes: nodes}
}

// Publish moves the traffic of a slot to target, for one generation of the
// installation. It has moved only if the binding returned is bound. If the route
// or the endpoint isn't as approved for what the endpoint serves now, that is
// withdrawn, and not replaced by anything else.
//
// The error says why the binding isn't bound: ErrRouteMismatch needs an operator,
// after ErrUnavailable the same call can be made again, and ErrStale means that a
// newer generation has to check the slot itself, even if nothing changed.
func (g *Ingress) Publish(ctx context.Context, id domain.InstallationID, generation int64, target domain.IngressTarget) (domain.IngressBinding, error) {
	target, err := target.Resolve()
	if err != nil {
		return domain.IngressBinding{}, err
	}
	slot, err := g.store.IngressSlot(ctx, id, target.Intent.Slot)
	if err != nil {
		return domain.IngressBinding{}, err
	}
	targets, _, err := g.store.IngressTargets(ctx, id, slot.Name)
	if err != nil {
		return domain.IngressBinding{}, err
	}
	return g.settle(ctx, slot, generation, target, targets)
}

// Recheck reads route and endpoint again for the revision that was bound last.
// It withdraws that revision if they are no longer as approved, and exposes it
// again once they are. So it also takes traffic back from a candidate that
// failed. Every generation has to call it or Publish. Without anything bound
// before it fails with ErrNotFound.
func (g *Ingress) Recheck(ctx context.Context, id domain.InstallationID, generation int64, slotName string) (domain.IngressBinding, error) {
	slot, err := g.store.IngressSlot(ctx, id, slotName)
	if err != nil {
		return domain.IngressBinding{}, err
	}
	targets, active, err := g.store.IngressTargets(ctx, id, slot.Name)
	if err != nil {
		return domain.IngressBinding{}, err
	}
	if active == nil {
		return domain.IngressBinding{}, fmt.Errorf("a bound revision of slot %s: %w", slot.Name, domain.ErrNotFound)
	}
	return g.settle(ctx, slot, generation, *active, targets)
}

// settle brings the endpoint to target, records the outcome and returns it.
func (g *Ingress) settle(ctx context.Context, slot domain.IngressSlot, generation int64, target domain.IngressTarget, known []domain.IngressTarget) (domain.IngressBinding, error) {
	m := &move{Ingress: g, slot: slot, target: target, known: known, binding: domain.IngressBinding{
		InstallationID: slot.InstallationID, Generation: generation, Intent: target.Intent,
		RouteID: slot.RouteID, EndpointID: slot.EndpointID, Host: slot.Host,
	}}
	state, err := m.run(ctx)
	m.binding.State = state
	switch state {
	case domain.BindingBound:
		m.binding.RevisionID = target.RevisionID
	case domain.BindingPending:
		m.binding.Verified = domain.Verified{}
	case domain.BindingUnavailable:
		m.binding.Verified, m.binding.VerifiedAt = domain.Verified{}, time.Time{}
		m.binding.RouteRevision, m.binding.EndpointRevision = 0, 0
	}
	if record := g.store.RecordBinding(ctx, m.binding, target); record != nil {
		if state == domain.BindingBound {
			// Without the record it isn't certain that this is still so.
			m.binding.State, m.binding.RevisionID, m.binding.Verified = domain.BindingPending, "", domain.Verified{}
		}
		err = errors.Join(err, fmt.Errorf("record the binding: %w", record))
	}
	if err != nil {
		err = fmt.Errorf("ingress slot %s: %w", slot.Name, err)
	}
	return m.binding, err
}

// move is one attempt to bring an endpoint to a target.
type move struct {
	*Ingress
	slot        domain.IngressSlot
	target      domain.IngressTarget
	known       []domain.IngressTarget
	binding     domain.IngressBinding
	nodeChecked bool
}

func (m *move) run(ctx context.Context) (domain.BindingState, error) {
	for range maxRounds {
		state, err := m.round(ctx)
		if state != "" {
			return state, err
		}
	}
	return domain.BindingUnavailable, fmt.Errorf("the endpoint keeps changing: %w", domain.ErrUnavailable)
}

// round reads route and endpoint, and makes one change at most that is based on
// nothing older. It returns no state if they have to be read again.
func (m *move) round(ctx context.Context) (domain.BindingState, error) {
	route, err := m.gateway.Route(ctx, m.slot.RouteID)
	if err != nil {
		return m.unread("route", err)
	}
	endpoint, err := m.gateway.Endpoint(ctx, m.slot.EndpointID)
	if err != nil {
		return m.unread("endpoint", err)
	}
	verified, fits := m.slot.Check(m.target.Intent, route, endpoint, m.target.Address)
	m.binding.Verified, m.binding.VerifiedAt = verified, time.Now().UTC().Truncate(time.Millisecond)
	m.binding.RouteRevision, m.binding.EndpointRevision = route.Revision, endpoint.Revision

	if !m.slot.Owns(endpoint) || endpoint.Disabled {
		// Not ours to change. An operator's disable stays, with what is behind it.
		return domain.BindingMismatch, fmt.Errorf("the endpoint is disabled or not Starport's: %w", domain.ErrRouteMismatch)
	}
	var serving *domain.IngressTarget
	if endpoint.Available {
		if serving = m.at(endpoint.Address); serving == nil {
			return domain.BindingMismatch, fmt.Errorf("the endpoint leads to something unknown: %w", domain.ErrRouteMismatch)
		}
		if _, ok := m.slot.Check(serving.Intent, route, endpoint, serving.Address); !ok {
			return m.withdraw(ctx, endpoint)
		}
	}
	// A change whose answer was lost, perhaps one of an older generation, may still
	// be made at this revision. Writing what is there already makes that stale.
	unsettled, err := m.store.UnsettledWrite(ctx, m.slot.InstallationID, m.slot.Name, endpoint.Revision)
	if err != nil {
		return domain.BindingPending, err
	}
	if unsettled {
		return m.change(ctx, endpoint, serving)
	}
	if !fits {
		// What is served now, if anything, fits the route. Only the target doesn't.
		return domain.BindingMismatch, fmt.Errorf("revision %s: %w", m.target.RevisionID, domain.ErrRouteMismatch)
	}
	if route.State != domain.RouteActive {
		return domain.BindingPending, fmt.Errorf("the route does not serve yet: %w", domain.ErrUnavailable)
	}
	if state, err := m.checkNode(ctx); err != nil {
		return state, err
	}
	if serving != nil && serving.Address == m.target.Address {
		return domain.BindingBound, nil
	}
	return m.change(ctx, endpoint, &m.target)
}

// change points the endpoint to something that fits, or to nothing. What comes
// of it shows only when both are read again.
func (m *move) change(ctx context.Context, endpoint domain.Endpoint, to *domain.IngressTarget) (domain.BindingState, error) {
	_, err := m.point(ctx, endpoint, to)
	switch {
	case err == nil, errors.Is(err, domain.ErrStaleRevision):
		return "", nil
	case errors.Is(err, domain.ErrRefused):
		return domain.BindingMismatch, errors.Join(domain.ErrRouteMismatch, err)
	case errors.Is(err, domain.ErrStale):
		return domain.BindingPending, err
	}
	return domain.BindingUnavailable, err
}

func (m *move) unread(what string, err error) (domain.BindingState, error) {
	if errors.Is(err, domain.ErrNotFound) {
		// It may only be hidden, so this proves nothing about what is served.
		return domain.BindingMismatch, fmt.Errorf("the %s: %w: %w", what, domain.ErrRouteMismatch, err)
	}
	return domain.BindingUnavailable, fmt.Errorf("read the %s: %w", what, err)
}

// at returns the target at an address, or nil if Starport didn't put it there.
func (m *move) at(address domain.Address) *domain.IngressTarget {
	if address == m.target.Address {
		return &m.target
	}
	i := slices.IndexFunc(m.known, func(t domain.IngressTarget) bool { return t.Address == address })
	if i < 0 {
		return nil
	}
	return &m.known[i]
}

// withdraw makes the endpoint lead nowhere. It never leads back to an older
// revision, which would be behind the same wrong route.
func (m *move) withdraw(ctx context.Context, endpoint domain.Endpoint) (domain.BindingState, error) {
	drift := fmt.Errorf("the served revision: %w", domain.ErrRouteMismatch)
	revision, err := m.point(ctx, endpoint, nil)
	switch {
	case err == nil:
		m.binding.EndpointRevision = revision
		return domain.BindingMismatch, drift
	case errors.Is(err, domain.ErrStaleRevision):
		return "", nil
	case errors.Is(err, domain.ErrStale), errors.Is(err, domain.ErrRefused):
		return domain.BindingMismatch, errors.Join(drift, fmt.Errorf("not withdrawn: %w", err))
	}
	return domain.BindingUnavailable, fmt.Errorf("not known to be withdrawn: %w", err)
}

// point changes the endpoint, if the generation is still the present one.
func (m *move) point(ctx context.Context, endpoint domain.Endpoint, target *domain.IngressTarget) (int64, error) {
	var to *domain.Address
	if target != nil {
		to = &target.Address
	}
	write, err := m.store.BeginEndpointWrite(ctx, domain.EndpointWrite{InstallationID: m.slot.InstallationID, Slot: m.slot.Name,
		Generation: m.binding.Generation, BaseRevision: endpoint.Revision}, target)
	if err != nil {
		return 0, err
	}
	revision, err := m.gateway.PointEndpoint(ctx, endpoint, to)
	if err == nil || errors.Is(err, domain.ErrStaleRevision) || errors.Is(err, domain.ErrRefused) {
		// The answer is final. If it can't be recorded, the write only looks
		// unsettled for longer, which costs another one at most.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
		defer cancel()
		_ = m.store.EndEndpointWrite(ctx, write)
	}
	return revision, err
}

// checkNode asks the target's node once per attempt who may reach the target.
func (m *move) checkNode(ctx context.Context) (domain.BindingState, error) {
	if m.nodeChecked {
		return "", nil
	}
	n, err := m.nodes.Publishing(ctx, m.target.Node)
	if errors.Is(err, domain.ErrUnavailable) {
		return domain.BindingUnavailable, fmt.Errorf("node %s: %w", m.target.Node, err)
	}
	if err != nil {
		return domain.BindingPending, fmt.Errorf("node %s: %w", m.target.Node, err)
	}
	if err := m.slot.CheckNode(m.target, n); err != nil {
		return domain.BindingPending, err
	}
	m.nodeChecked = true
	return "", nil
}
