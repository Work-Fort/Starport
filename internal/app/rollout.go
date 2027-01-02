// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/Work-Fort/Starport/internal/domain"
)

// rollout is one attempt to bring an installation to a revision.
type rollout struct {
	*Deployer
	i          domain.Installation
	enrollment domain.Enrollment
	op         domain.Operation
	target     domain.Revision
	network    domain.Network
	database   *domain.Database // nil if the installation has none
}

// fence fails with ErrStale if the operation isn't wanted any more.
func (r *rollout) fence(ctx context.Context) error { return r.store.CheckOpen(ctx, r.op.ID) }

// run does the steps in order. Each looks first at what is there. Traffic moves only
// after all of the others, and until then what served before goes on.
func (r *rollout) run(ctx context.Context) error {
	release := r.target.Release
	if err := r.guard(ctx, r.i, r.enrollment); err != nil {
		return err
	}
	if err := r.allowed(); err != nil {
		return err
	}
	if r.op.Status != domain.OperationRunning { // while it only waits, this was done
		for _, in := range release.Ingress {
			if err := r.ingress.Precheck(ctx, r.i.ID, in); err != nil {
				return err
			}
		}
	}
	importing := len(r.op.Imports) > 0 && !r.op.Imported
	if importing {
		have, err := installed(ctx, r.store, r.i)
		if err != nil {
			return err
		}
		if err := r.imports.ensure(ctx, r.op, have, r.enrollment, r.fence); err != nil {
			return fmt.Errorf("import the images: %w", err)
		}
	}
	// Images are kept before anything runs. Without that nothing starts.
	fence := func() error { return r.fence(ctx) }
	if err := r.pinTarget(ctx, r.i, r.enrollment, release, r.op, fence); err != nil {
		return fmt.Errorf("pin the images: %w", err)
	}
	if importing { // only now does Factory keep them
		if err := r.store.MarkImported(ctx, r.op.ID); err != nil {
			return err
		}
	}
	if err := fence(); err != nil {
		return err
	}
	var err error
	if r.network, err = r.compute.EnsureNetwork(ctx, domain.Network{Name: networkName(r.i.ID), CIDR: r.enrollment.NetworkCIDR}); err != nil {
		return fmt.Errorf("private network: %w", err)
	}
	if err := r.ensureDatabase(ctx); err != nil {
		return err
	}
	units := make([]unit, len(release.Components))
	for n, c := range release.Components {
		if units[n], err = r.stage(ctx, c); err != nil {
			return fmt.Errorf("component %s: %w", c.Name, err)
		}
	}
	if err := r.prepareData(ctx); err != nil {
		return err
	}
	// All of them were made, so every address is known before the first one starts.
	seen := map[string]domain.Resource{}
	for _, u := range units {
		seen[u.c.Name] = u.seen
	}
	env, err := r.addresses(ctx, r.i, r.enrollment, seen)
	if err != nil {
		return err
	}
	// The key has to be there when the component starts.
	if err := r.prepareUpstream(ctx, units); err != nil {
		return err
	}
	var waiting error
	for _, u := range units {
		err := r.runUnit(ctx, u, env)
		if errors.Is(err, domain.ErrNotReady) {
			waiting = err // the others can start meanwhile
		} else if err != nil {
			return fmt.Errorf("component %s: %w", u.c.Name, err)
		}
	}
	if waiting != nil {
		return waiting
	}
	return r.moveTraffic(ctx)
}

// allowed checks again what an operator allows now.
func (r *rollout) allowed() error {
	release := r.target.Release
	if err := mayHaveSecrets(r.enrollment, release); err != nil {
		return err
	}
	for _, in := range release.Ingress {
		slot, ok := r.enrollment.Slot(in.Slot)
		if !ok {
			return fmt.Errorf("ingress slot %s isn't approved: %w", in.Slot, domain.ErrPermissionDenied)
		}
		if err := r.upstream.allowed(slot); err != nil {
			return err
		}
		if slot.ServerName != "" && !speaksHTTPS(release, in) {
			return fmt.Errorf("ingress slot %s needs a front port with https: %w", in.Slot, domain.ErrInvalid)
		}
	}
	if len(release.Ingress) > 0 && r.ingress == nil || release.Database != nil && r.worker == nil {
		return fmt.Errorf("the release needs what this Starport doesn't run: %w", domain.ErrUnavailable)
	}
	return nil
}

func speaksHTTPS(r domain.Release, in domain.IngressIntent) bool {
	return slices.ContainsFunc(r.Components, func(c domain.Component) bool {
		p, ok := c.PortNamed(in.Port)
		return c.Name == in.Component && ok && p.Protocol == domain.ProtocolHTTPS
	})
}

// enrolls returns the slots that c needs a certificate for.
func (r *rollout) enrolls(c domain.Component) (slots []domain.IngressSlot) {
	for _, in := range r.target.Release.Ingress {
		if slot, _ := r.enrollment.Slot(in.Slot); in.Component == c.Name && slot.Enrolls() {
			slots = append(slots, slot)
		}
	}
	return slots
}

// upstreamEnv tells c where its certificates are.
func (r *rollout) upstreamEnv(c domain.Component) map[string]string {
	var env map[string]string
	for _, slot := range r.enrolls(c) {
		if env == nil {
			env = map[string]string{}
		}
		env[domain.UpstreamTLSEnv(slot.Name)] = domain.UpstreamTLSPath(slot.Name)
	}
	return env
}

// prepareUpstream waits until every VM that needs a certificate has one. A drive can only
// be given to a VM that has never started, so later there is nothing left to do.
func (r *rollout) prepareUpstream(ctx context.Context, units []unit) error {
	var waiting error
	for _, u := range units {
		if !u.StartedAt.IsZero() || u.seen.Running {
			continue
		}
		for _, slot := range r.enrolls(u.c) {
			err := r.upstream.prepare(ctx, r.op.ID, u.Unit, u.seen, slot, func() error { return r.fence(ctx) })
			if errors.Is(err, domain.ErrNotReady) {
				waiting = err
			} else if err != nil {
				return fmt.Errorf("certificate of component %s: %w", u.c.Name, err)
			}
		}
	}
	return waiting
}

// ensureDatabase records what the release wants of the database, which the Worker
// then runs, and makes the network for its restores.
func (r *rollout) ensureDatabase(ctx context.Context) error {
	if spec := r.target.Release.Database; spec != nil {
		if r.enrollment.RestoreCIDR == "" {
			return fmt.Errorf("there is no network to check restores on: %w", domain.ErrPermissionDenied)
		}
		apart, err := r.compute.EnsureNetwork(ctx, domain.Network{Name: restoreNetworkName(r.i.ID), CIDR: r.enrollment.RestoreCIDR})
		if err != nil {
			return fmt.Errorf("network for restores: %w", err)
		}
		if err := r.fence(ctx); err != nil {
			return err
		}
		if _, err := r.store.EnsureDatabase(ctx, domain.NewDatabase{InstallationID: r.i.ID, Network: r.network.ID, Quarantine: apart.ID, Spec: *spec}); err != nil {
			return err
		}
	}
	d, err := r.store.Database(ctx, r.i.ID)
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	r.database = &d
	return err
}

// prepareData waits for the database, and then for the migration of the revision.
func (r *rollout) prepareData(ctx context.Context) error {
	if r.database == nil || r.worker == nil {
		return nil
	}
	if err := r.worker.ready(*r.database); err != nil {
		return err
	}
	job := r.target.Release.Migration
	if job == nil {
		return nil
	}
	action, err := r.worker.StepMigration(ctx, Migration{Kind: r.op.Kind, InstallationID: r.i.ID, Generation: r.op.Generation,
		Binding:       domain.MigrationBinding{RolloutID: r.op.ID, RevisionID: r.target.ID, DatabaseID: r.database.ID},
		Compatibility: r.target.Release.Compatibility, Job: *job})
	switch {
	case err != nil:
		return fmt.Errorf("migration: %w", err)
	case action != domain.MigrationSwitch:
		return domain.ErrNotReady
	}
	return nil
}

// moveTraffic points the slots of the release to its units, and withdraws the others.
func (r *rollout) moveTraffic(ctx context.Context) error {
	release := r.target.Release
	for _, in := range release.Ingress {
		u, err := r.unitOf(ctx, r.i.ID, r.op.Generation, r.target.ID, in.Component)
		if err != nil {
			return err
		}
		to, err := r.targetOf(ctx, r.enrollment, u, in)
		if err != nil {
			return err
		}
		if err := r.fence(ctx); err != nil {
			return err
		}
		if _, err := r.ingress.Publish(ctx, r.i.ID, r.op.Generation, to); err != nil {
			return err
		}
	}
	if err := r.withdraw(ctx, r.i, release.Ingress); err != nil {
		return err
	}
	if len(release.Ingress) == 0 {
		return nil
	}
	// The old units still run. If the new ones didn't stand the traffic, it goes back.
	units, err := r.store.Units(ctx, r.i.ID)
	if err != nil {
		return err
	}
	for _, u := range units {
		if u.Generation != r.op.Generation {
			continue
		}
		seen, err := r.compute.Find(ctx, u)
		if err != nil {
			return fmt.Errorf("component %s: %w", u.Component, err)
		}
		if err := r.save(ctx, &u, seen); err != nil {
			return err
		}
		if seen.Health == domain.UnitUnhealthy || seen.Health == domain.UnitStopped {
			return fmt.Errorf("component %s failed after the switch: %w", u.Component, domain.ErrStartupTimeout)
		}
	}
	return nil
}

// targetOf returns where the port of an intent is reached, as Nexus says. A unit without
// the certificate that its slot needs has no such place.
func (d *Deployer) targetOf(ctx context.Context, e domain.Enrollment, u domain.Unit, in domain.IngressIntent) (domain.IngressTarget, error) {
	slot, _ := e.Slot(in.Slot)
	if err := d.upstream.ready(ctx, u, slot); err != nil {
		return domain.IngressTarget{}, err
	}
	seen, err := d.compute.Find(ctx, u)
	if err != nil {
		return domain.IngressTarget{}, fmt.Errorf("component %s: %w", u.Component, err)
	}
	address, ok := seen.Endpoints[in.Port]
	if !ok || seen.Node == "" || !seen.Running {
		return domain.IngressTarget{}, fmt.Errorf("port %s of component %s has no address yet: %w", in.Port, u.Component, domain.ErrUnavailable)
	}
	return domain.IngressTarget{RevisionID: string(u.Revision), Intent: in, Node: seen.Node, WorkloadID: seen.ID, Endpoint: in.Port, Address: address}, nil
}

// guard withdraws what is served now if its route has drifted, or if its slot isn't
// approved any more.
func (d *Deployer) guard(ctx context.Context, i domain.Installation, e domain.Enrollment) error {
	slots, err := d.inUse(ctx, i.ID)
	for _, slot := range slots {
		if _, ok := e.Slot(slot); ok {
			err = errors.Join(err, d.ingress.Guard(ctx, i.ID, i.Generation, slot))
		} else {
			err = errors.Join(err, d.leave(ctx, i, slot))
		}
	}
	return err
}

// leave takes the traffic from a slot for good. Whether or not Pylon answers, what served
// there gets no more certificates.
func (d *Deployer) leave(ctx context.Context, i domain.Installation, slot string) error {
	return errors.Join(d.upstream.retire(ctx, i.ID, func(e domain.UpstreamEnrollment) bool { return e.Slot == slot }),
		d.ingress.Withdraw(ctx, i.ID, i.Generation, slot))
}

// inUse returns the slots that may lead to the installation.
func (d *Deployer) inUse(ctx context.Context, id domain.InstallationID) ([]string, error) {
	slots, err := d.store.SlotsInUse(ctx, id)
	if err == nil && len(slots) > 0 && d.ingress == nil {
		return nil, fmt.Errorf("the ingress can't be changed: %w", domain.ErrUnavailable)
	}
	return slots, err
}

// withdraw takes the traffic from every slot in use that isn't in keep.
func (d *Deployer) withdraw(ctx context.Context, i domain.Installation, keep []domain.IngressIntent) error {
	slots, err := d.inUse(ctx, i.ID)
	for _, slot := range slots {
		if !slices.ContainsFunc(keep, func(in domain.IngressIntent) bool { return in.Slot == slot }) {
			err = errors.Join(err, d.leave(ctx, i, slot))
		}
	}
	return err
}

// settleIngress has the slots lead to the active revision, or nowhere if it doesn't
// run. It returns false if something else may still be served.
func (d *Deployer) settleIngress(ctx context.Context, i domain.Installation, active *domain.Release) (safe bool, err error) {
	if active == nil || i.Observed.State != domain.DesiredRunning {
		err := d.withdraw(ctx, i, nil)
		return err == nil, err
	}
	e, err := enrolled(ctx, d.store, i)
	if err != nil {
		if errors.Is(err, domain.ErrPermissionDenied) {
			lost := d.withdraw(ctx, i, nil)
			return lost == nil, errors.Join(err, lost)
		}
		return false, err
	}
	safe = true
	var approved []domain.IngressIntent
	var errs []error
	for _, in := range active.Ingress {
		if _, ok := e.Slot(in.Slot); !ok {
			errs = append(errs, fmt.Errorf("ingress slot %s isn't approved: %w", in.Slot, domain.ErrPermissionDenied))
			continue
		}
		if d.ingress == nil {
			return false, fmt.Errorf("the ingress can't be changed: %w", domain.ErrUnavailable)
		}
		approved = append(approved, in)
		var to domain.IngressTarget
		u, err := d.unitOf(ctx, i.ID, i.Observed.Generation, i.ActiveRevision, in.Component)
		if err == nil {
			to, err = d.targetOf(ctx, e, u, in)
		}
		if errors.Is(err, domain.ErrNotFound) && i.Observed.Generation != i.Generation {
			// Its VM is gone, and a rollout since then failed. Nothing of either is to be
			// served, and what the rollout left can only go once that is certain.
			lost := d.ingress.Withdraw(ctx, i.ID, i.Generation, in.Slot)
			safe = safe && lost == nil
			errs = append(errs, err, lost)
			continue
		}
		if err != nil {
			// Without the address nothing can be moved, but drift is still found.
			safe = false
			errs = append(errs, err, d.ingress.Guard(ctx, i.ID, i.Generation, in.Slot))
			continue
		}
		_, err = d.ingress.Restore(ctx, i.ID, i.Generation, to)
		safe = safe && withdrawn(err)
		errs = append(errs, err)
	}
	if err := d.withdraw(ctx, i, approved); err != nil {
		safe = false
		errs = append(errs, err)
	}
	return safe, errors.Join(errs...)
}

// settleDatabase takes back what a failed rollout changed about the database. Its
// password only ever goes forward.
func (d *Deployer) settleDatabase(ctx context.Context, i domain.Installation, active *domain.Release) error {
	if active == nil || active.Database == nil || i.Observed.State != domain.DesiredRunning || i.Observed.Generation == i.Generation {
		return nil
	}
	have, err := d.store.Database(ctx, i.ID)
	if err != nil {
		return ignore(err, domain.ErrNotFound)
	}
	want := *active.Database
	want.Credential = have.Spec.Credential
	if want == have.Spec {
		return nil
	}
	_, err = d.store.EnsureDatabase(ctx, domain.NewDatabase{InstallationID: i.ID, Network: have.Network, Quarantine: have.Quarantine, Spec: want})
	return ignore(err, domain.ErrInProgress)
}
