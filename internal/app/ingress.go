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
	// prober looks at the certificates of apps. Without it none gets traffic whose slot
	// asks for one.
	prober domain.UpstreamProber
}

// NewIngress returns an Ingress.
func NewIngress(store domain.IngressStore, gateway domain.Gateway, nodes domain.Nodes) *Ingress {
	return &Ingress{store: store, gateway: gateway, nodes: nodes}
}

// Verify has the Ingress look at the certificates of apps with prober.
func (g *Ingress) Verify(prober domain.UpstreamProber) *Ingress {
	g.prober = prober
	return g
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
	return g.settle(ctx, slot, generation, target, targets, false)
}

// Restore is Publish for a target that is the only one that may be served, such as
// the old revision after its successor failed. If it doesn't fit the route, whatever
// else is served there is withdrawn as well.
func (g *Ingress) Restore(ctx context.Context, id domain.InstallationID, generation int64, target domain.IngressTarget) (domain.IngressBinding, error) {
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
	return g.settle(ctx, slot, generation, target, targets, true)
}

// Guard withdraws what a slot serves now if the route or the endpoint is no longer
// as approved, and moves no traffic otherwise. It returns nil if what is served fits,
// or if nothing is.
func (g *Ingress) Guard(ctx context.Context, id domain.InstallationID, generation int64, slotName string) error {
	slot, err := g.store.IngressSlot(ctx, id, slotName)
	if err != nil {
		return err
	}
	targets, active, err := g.store.IngressTargets(ctx, id, slot.Name)
	if err != nil || len(targets) == 0 {
		return err
	}
	if active == nil {
		active = &targets[0]
	}
	m := g.move(slot, generation, *active, targets)
	m.hold = true
	state, err := m.run(ctx)
	if state == domain.BindingBound {
		return nil // it is recorded as such by whoever moves the traffic
	}
	return g.record(ctx, m, state, err)
}

// Precheck reads route and endpoint, and refuses an intent that they don't fit
// whatever the address will be. So a rollout that can't get traffic ends before it
// changes anything.
func (g *Ingress) Precheck(ctx context.Context, id domain.InstallationID, in domain.IngressIntent) error {
	slot, err := g.store.IngressSlot(ctx, id, in.Slot)
	if err != nil {
		return err
	}
	m := g.move(slot, 0, domain.IngressTarget{}, nil)
	routes, err := g.gateway.Routes(ctx, slot.RouteID)
	if err != nil {
		_, err = m.unread("route", err)
		return fmt.Errorf("ingress slot %s: %w", slot.Name, err)
	}
	endpoint, err := g.gateway.Endpoint(ctx, slot.EndpointID)
	if err != nil {
		_, err = m.unread("endpoint", err)
		return fmt.Errorf("ingress slot %s: %w", slot.Name, err)
	}
	// Whether the hop is protected depends on the address, which isn't known yet.
	if _, ok := slot.CheckAll(in, routes, endpoint, domain.Address{Protocol: domain.ProtocolHTTPS}); !ok {
		return fmt.Errorf("ingress slot %s: %w", slot.Name, domain.ErrRouteMismatch)
	}
	return nil
}

// Withdraw makes sure that nothing of the installation is served through a slot, and
// then forgets what was. Only the endpoint matters for that. One that an operator has
// disabled serves nothing and stays as it is; it is remembered, since enabling it would
// serve again. After an error something may still be served.
func (g *Ingress) Withdraw(ctx context.Context, id domain.InstallationID, generation int64, slotName string) error {
	slot, err := g.store.IngressSlot(ctx, id, slotName)
	if err != nil {
		return err
	}
	targets, active, err := g.store.IngressTargets(ctx, id, slot.Name)
	if err != nil {
		return err
	}
	if active == nil {
		active = &domain.IngressTarget{Intent: domain.IngressIntent{Slot: slot.Name}}
		if len(targets) > 0 {
			active = &targets[0]
		}
	}
	m := g.move(slot, generation, *active, targets)
	for range maxRounds {
		done, err := m.leave(ctx)
		if err != nil {
			return fmt.Errorf("withdraw ingress slot %s: %w", slot.Name, err)
		}
		if done {
			return nil
		}
	}
	return fmt.Errorf("withdraw ingress slot %s: the endpoint keeps changing: %w", slot.Name, domain.ErrUnavailable)
}

// leave is one round of Withdraw. It returns false if the endpoint has to be read
// again.
func (m *move) leave(ctx context.Context) (bool, error) {
	endpoint, err := m.gateway.Endpoint(ctx, m.slot.EndpointID)
	if err != nil {
		// Also if there is none: it may only be hidden, and serve.
		return false, fmt.Errorf("read the endpoint: %w", err)
	}
	id, name := m.slot.InstallationID, m.slot.Name
	m.binding.EndpointRevision = endpoint.Revision
	m.binding.VerifiedAt = time.Now().UTC().Truncate(time.Millisecond)
	ours := endpoint.Available && m.at(endpoint.Address) != nil
	if endpoint.Disabled {
		if len(m.known) == 0 {
			return true, m.store.ReleaseIngress(ctx, id, m.binding.Generation, name, endpoint.Revision)
		}
		m.binding.State = domain.BindingMismatch
		return true, m.store.RecordBinding(ctx, m.binding, m.target)
	}
	unsettled, err := m.store.UnsettledWrite(ctx, id, name, endpoint.Revision)
	if err != nil {
		return false, err
	}
	if !ours && (!unsettled || endpoint.Available) {
		return true, m.store.ReleaseIngress(ctx, id, m.binding.Generation, name, endpoint.Revision)
	}
	if !m.slot.Owns(endpoint) {
		return false, fmt.Errorf("the endpoint isn't Starport's any more: %w", domain.ErrRouteMismatch)
	}
	if _, err := m.point(ctx, endpoint, nil); err != nil && !errors.Is(err, domain.ErrStaleRevision) {
		return false, err
	}
	return false, nil
}

// withdrawn reports whether an error of Publish or Restore still means that nothing
// but what may be served is.
func withdrawn(err error) bool {
	if err == nil {
		return true
	}
	if errors.Is(err, domain.ErrUpstreamIdentity) {
		return true // see probe
	}
	for _, unsure := range []error{domain.ErrUnavailable, domain.ErrStale, domain.ErrRefused, domain.ErrNotFound} {
		if errors.Is(err, unsure) {
			return false
		}
	}
	return errors.Is(err, domain.ErrRouteMismatch)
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
	return g.settle(ctx, slot, generation, *active, targets, false)
}

// settle brings the endpoint to target, records the outcome and returns it.
func (g *Ingress) settle(ctx context.Context, slot domain.IngressSlot, generation int64, target domain.IngressTarget, known []domain.IngressTarget, only bool) (domain.IngressBinding, error) {
	m := g.move(slot, generation, target, known)
	m.only = only
	state, err := m.run(ctx)
	err = g.record(ctx, m, state, err)
	return m.binding, err
}

func (g *Ingress) move(slot domain.IngressSlot, generation int64, target domain.IngressTarget, known []domain.IngressTarget) *move {
	return &move{Ingress: g, slot: slot, target: target, known: known, binding: domain.IngressBinding{
		InstallationID: slot.InstallationID, Generation: generation, Intent: target.Intent,
		RouteID: slot.RouteID, EndpointID: slot.EndpointID, Host: slot.Host,
	}}
}

// record keeps what became of m.
func (g *Ingress) record(ctx context.Context, m *move, state domain.BindingState, err error) error {
	m.binding.State = state
	switch state {
	case domain.BindingBound:
		m.binding.RevisionID = m.target.RevisionID
	case domain.BindingPending:
		m.binding.Verified = domain.Verified{}
	case domain.BindingMismatch:
		// The trust of a route that doesn't fit is worth nothing.
		m.binding.Verified.UpstreamServerName, m.binding.Verified.UpstreamInternalCA = "", false
	case domain.BindingUnavailable:
		m.binding.Verified, m.binding.VerifiedAt = domain.Verified{}, time.Time{}
		m.binding.RouteRevision, m.binding.EndpointRevision = 0, 0
	}
	if record := g.store.RecordBinding(ctx, m.binding, m.target); record != nil {
		if state == domain.BindingBound {
			// Without the record it isn't certain that this is still so.
			m.binding.State, m.binding.RevisionID, m.binding.Verified = domain.BindingPending, "", domain.Verified{}
		}
		err = errors.Join(err, fmt.Errorf("record the binding: %w", record))
	}
	if err != nil {
		err = fmt.Errorf("ingress slot %s: %w", m.slot.Name, err)
	}
	return err
}

// move is one attempt to bring an endpoint to a target.
type move struct {
	*Ingress
	slot        domain.IngressSlot
	target      domain.IngressTarget
	known       []domain.IngressTarget
	binding     domain.IngressBinding
	nodeChecked bool
	hold        bool // move nothing
	only        bool // nothing but the target may be served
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
	routes, unread := m.gateway.Routes(ctx, m.slot.RouteID)
	if unread != nil && len(routes) == 0 {
		return m.unread("route", unread)
	}
	endpoint, err := m.gateway.Endpoint(ctx, m.slot.EndpointID)
	if err != nil {
		return m.unread("endpoint", err)
	}
	verified, fits := m.slot.CheckAll(m.target.Intent, routes, endpoint, m.target.Address)
	m.binding.Verified, m.binding.VerifiedAt = verified, time.Now().UTC().Truncate(time.Millisecond)
	m.binding.RouteRevision, m.binding.EndpointRevision = oldest(routes), endpoint.Revision

	if !m.slot.Owns(endpoint) || endpoint.Disabled {
		// Not ours to change. An operator's disable stays, with what is behind it.
		return domain.BindingMismatch, fmt.Errorf("the endpoint is disabled or not Starport's: %w", domain.ErrRouteMismatch)
	}
	var serving *domain.IngressTarget
	if endpoint.Available {
		if serving = m.at(endpoint.Address); serving == nil {
			return domain.BindingMismatch, fmt.Errorf("the endpoint leads to something unknown: %w", domain.ErrRouteMismatch)
		}
		if _, ok := m.slot.CheckAll(serving.Intent, routes, endpoint, serving.Address); !ok {
			return m.withdraw(ctx, endpoint)
		}
	}
	if unread != nil {
		// Those that answered fit what is served, but all of them have to.
		return m.unread("route", unread)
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
	if m.hold {
		return domain.BindingBound, nil
	}
	if !fits && m.only && serving != nil && serving.Address != m.target.Address {
		return m.withdraw(ctx, endpoint)
	}
	if !fits {
		// What is served now, if anything, fits the route. Only the target doesn't.
		return domain.BindingMismatch, fmt.Errorf("revision %s: %w", m.target.RevisionID, domain.ErrRouteMismatch)
	}
	if slices.ContainsFunc(routes, func(r domain.Route) bool { return r.State != domain.RouteActive }) {
		return domain.BindingPending, fmt.Errorf("the route does not serve yet: %w", domain.ErrUnavailable)
	}
	if state, err := m.checkNode(ctx); err != nil {
		return state, err
	}
	if serving != nil && serving.Address == m.target.Address {
		return domain.BindingBound, nil
	}
	// What the route says is no proof of what the app shows.
	if err := m.probe(ctx); err != nil {
		switch {
		case !errors.Is(err, domain.ErrUpstreamIdentity):
			return domain.BindingUnavailable, err
		case m.only && serving != nil:
			state, lost := m.withdraw(ctx, endpoint)
			if lost != nil {
				lost = errors.Join(lost, err)
			}
			return state, lost
		}
		return domain.BindingPending, err
	}
	return m.change(ctx, endpoint, &m.target)
}

// oldest returns the lowest revision that a Pylon has of the route.
func oldest(routes []domain.Route) int64 {
	revision := routes[0].Revision
	for _, r := range routes {
		revision = min(revision, r.Revision)
	}
	return revision
}

// probe connects to the target, and checks that it shows the certificate that Pylon will
// expect. If it fails with ErrUpstreamIdentity, no traffic goes to the target, and with
// only to nothing else either.
func (m *move) probe(ctx context.Context) error {
	if m.slot.ServerName == "" {
		return nil
	}
	if m.prober == nil {
		return fmt.Errorf("the certificate of the app can't be checked: %w", domain.ErrUnavailable)
	}
	return m.prober.ProbeUpstream(ctx, m.target.Address, m.slot.ServerName, m.slot.CASource)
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
