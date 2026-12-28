// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Work-Fort/Starport/internal/domain"
)

// lostCreate is how long a create whose answer was lost may still make its unit.
// It is longer than the runtime adapter waits for an answer.
const lostCreate = 2 * time.Minute

// Deployer implements domain.Runtime. It records each unit and pin before it makes
// it, and checks that the operation is still wanted before each change.
type Deployer struct {
	store    domain.RuntimeStore
	registry domain.Registry
	compute  domain.Compute
	secrets  domain.SecretResolver
	now      func() time.Time
}

var _ domain.Runtime = (*Deployer)(nil)

// NewDeployer returns a Deployer. now is the clock.
func NewDeployer(store domain.RuntimeStore, registry domain.Registry, compute domain.Compute, secrets domain.SecretResolver, now func() time.Time) *Deployer {
	return &Deployer{store: store, registry: registry, compute: compute, secrets: secrets, now: now}
}

// Apply implements domain.Runtime.
func (d *Deployer) Apply(ctx context.Context, op domain.Operation) (domain.Observation, error) {
	reached := domain.Observation{Generation: op.Generation, State: op.Desired}
	i, err := d.store.Installation(ctx, op.InstallationID)
	if err != nil {
		return domain.Observation{}, err
	}
	if op.Desired == domain.DesiredStopped {
		reached.ResourceID = i.Observed.ResourceID
		return reached, d.removeUnits(ctx, i.ID, func(domain.Unit) bool { return true })
	}
	e, err := enrolled(ctx, d.store, i)
	if err != nil {
		return domain.Observation{}, err
	}
	target, err := d.store.Revision(ctx, op.Revision)
	if err != nil {
		return domain.Observation{}, err
	}
	if target.InstallationID != i.ID {
		return domain.Observation{}, fmt.Errorf("revision %s is of another installation: %w", target.ID, domain.ErrPermissionDenied)
	}
	for _, c := range target.Release.Components {
		if err := mayHaveSecrets(e, c); err != nil {
			return domain.Observation{}, err
		}
	}
	// Images are kept before anything runs. Without that nothing starts.
	fence := func() error { return d.store.CheckOpen(ctx, op.ID) }
	if err := d.pinTarget(ctx, i, e, target.Release, op, fence); err != nil {
		return domain.Observation{}, fmt.Errorf("pin the images: %w", err)
	}
	if err := fence(); err != nil {
		return domain.Observation{}, err
	}
	network, err := d.compute.EnsureNetwork(ctx, domain.Network{Name: networkName(i.ID), CIDR: e.NetworkCIDR})
	if err != nil {
		return domain.Observation{}, fmt.Errorf("private network: %w", err)
	}
	reached.ResourceID = network.ID
	var waiting error
	for _, c := range target.Release.Components {
		err := d.runUnit(ctx, i, e, op, network, c, fence)
		if errors.Is(err, domain.ErrNotReady) {
			waiting = err // the others can start meanwhile
		} else if err != nil {
			return domain.Observation{}, fmt.Errorf("component %s: %w", c.Name, err)
		}
	}
	return reached, waiting
}

// enrolled returns what the operator allows the installation now.
func enrolled(ctx context.Context, store domain.EnrollmentReader, i domain.Installation) (domain.Enrollment, error) {
	e, err := store.Enrollment(ctx, i.EnrollmentID)
	if errors.Is(err, domain.ErrNotFound) || (err == nil && e.BoundTo != i.ID) {
		return e, fmt.Errorf("the installation isn't enrolled: %w", domain.ErrPermissionDenied)
	}
	return e, unavailable(err)
}

// mayHaveSecrets checks that the installation is still allowed every secret.
func mayHaveSecrets(e domain.Enrollment, c domain.Component) error {
	for _, f := range c.SecretFiles {
		if !slices.Contains(e.Secrets, f.Ref) {
			return fmt.Errorf("the installation may not have the secret for %s of %s: %w", f.Filename, c.Name, domain.ErrPermissionDenied)
		}
	}
	return nil
}

func (d *Deployer) pinTarget(ctx context.Context, i domain.Installation, e domain.Enrollment, target domain.Release, op domain.Operation, fence func() error) error {
	var active *domain.Release
	if i.ActiveRevision != "" {
		r, err := d.store.Revision(ctx, i.ActiveRevision)
		if err != nil {
			return err
		}
		active = &r.Release
	}
	held, err := d.store.Pins(ctx, i.ID)
	if err != nil {
		return err
	}
	settings, err := d.store.Settings(ctx)
	if err != nil {
		return err
	}
	plan := domain.PlanPins(active, target, held, d.now().Add(settings.RollbackWindow()))
	// The first attempt asks Factory about every pin. While it then waits for the
	// components it doesn't ask again for those it made.
	return d.applyPins(ctx, i.ID, e, plan, held, op.Status == domain.OperationRunning, fence)
}

func (d *Deployer) applyPins(ctx context.Context, id domain.InstallationID, e domain.Enrollment, plan domain.PinPlan, held []domain.Pin, trust bool, fence func() error) error {
	for _, p := range plan.Keep {
		p.InstallationID = id
		if err := fence(); err != nil {
			return err
		}
		have := slices.IndexFunc(held, func(h domain.Pin) bool { return h.Same(p) && h.Image == p.Image && h.Revision > 0 })
		if trust && have >= 0 {
			p.Revision = held[have].Revision
		} else {
			if err := keepPin(ctx, d.store, d.registry, e, p); err != nil {
				return err
			}
			continue
		}
		if err := d.store.SavePin(ctx, p); err != nil {
			return err
		}
	}
	for _, p := range plan.Remove {
		if err := fence(); err != nil {
			return err
		}
		if err := d.registry.RemovePin(ctx, e, p); err != nil {
			return fmt.Errorf("remove %s: %w", p.PinName(""), err)
		}
		if err := d.store.RemovePin(ctx, p); err != nil {
			return err
		}
	}
	return nil
}

// keepPin records p, and has Factory keep its image.
func keepPin(ctx context.Context, store domain.PinStore, registry domain.Registry, e domain.Enrollment, p domain.Pin) error {
	p.Revision = 0
	if err := store.SavePin(ctx, p); err != nil {
		return err
	}
	revision, err := registry.EnsurePin(ctx, e, p)
	if err != nil {
		return fmt.Errorf("%s: %w", p.PinName(""), err)
	}
	p.Revision = revision
	return store.SavePin(ctx, p)
}

func short(parts ...any) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%q", parts))
	return hex.EncodeToString(sum[:6])
}

func networkName(id domain.InstallationID) string { return "starport-" + short(id) }

func unitName(id domain.InstallationID, generation int64, component string) string {
	return strings.TrimRight(fmt.Sprintf("starport-%s-%.40s", short(id, generation, component), component), "-")
}

// workloadKey identifies a unit with everything it is made from, also the versions
// of its secrets: Nexus doesn't compare those when a create is repeated.
func workloadKey(u domain.Unit, c domain.Component) (string, error) {
	document, err := json.Marshal(struct {
		Installation domain.InstallationID
		Generation   int64
		Revision     domain.RevisionID
		Component    domain.Component
	}{u.InstallationID, u.Generation, u.Revision, c})
	sum := sha256.Sum256(document)
	return "starport-" + hex.EncodeToString(sum[:]), err
}

// runUnit makes and starts one component, and fails with ErrNotReady until it
// works.
func (d *Deployer) runUnit(ctx context.Context, i domain.Installation, e domain.Enrollment, op domain.Operation, network domain.Network, c domain.Component, fence func() error) error {
	u, err := d.store.AddUnit(ctx, op.ID, domain.Unit{InstallationID: i.ID, Generation: op.Generation, Component: c.Name,
		Revision: op.Revision, Name: unitName(i.ID, op.Generation, c.Name)})
	if err != nil {
		return err
	}
	var r domain.Resource
	if u.ResourceID != "" {
		r, err = d.compute.Find(ctx, u)
	} else {
		r, err = d.create(ctx, i, e, u, network, c, fence)
	}
	if err != nil {
		return err
	}
	if !strings.HasSuffix(r.Image, "@"+c.Image.Digest) || r.NetworkID != network.ID {
		return fmt.Errorf("%s runs something else or elsewhere: %w", u.Name, domain.ErrConflict)
	}
	u.ResourceID = r.ID
	if err := d.save(ctx, &u, r); err != nil {
		return err
	}
	if u.StartedAt.IsZero() || r.SecretsMissing {
		if err := d.start(ctx, e, u, r, c, fence); err != nil {
			return err
		}
		return domain.ErrNotReady
	}
	if u.Health == domain.UnitHealthy {
		return nil
	}
	if d.now().After(u.StartedAt.Add(c.StartupTimeout())) {
		return domain.ErrStartupTimeout
	}
	return domain.ErrNotReady
}

func (d *Deployer) create(ctx context.Context, i domain.Installation, e domain.Enrollment, u domain.Unit, network domain.Network, c domain.Component, fence func() error) (domain.Resource, error) {
	ref, err := d.registry.PullRef(ctx, e, c.Image)
	if err != nil {
		return domain.Resource{}, fmt.Errorf("find the image: %w", err)
	}
	key, err := workloadKey(u, c)
	if err != nil {
		return domain.Resource{}, err
	}
	if err := fence(); err != nil {
		return domain.Resource{}, err
	}
	return d.compute.Create(ctx, domain.Workload{Name: u.Name, Key: key, InstallationID: i.ID, Generation: u.Generation,
		ProjectID: i.ProjectID, NetworkID: network.ID, Image: ref, Component: c})
}

func (d *Deployer) save(ctx context.Context, u *domain.Unit, r domain.Resource) error {
	u.Health, u.SecretsMissing, u.Restarts = r.Health, r.SecretsMissing, r.Restarts
	return d.store.SaveUnit(ctx, *u)
}

// start starts a unit with its secrets, which only this start gets to see. One that
// runs without them is stopped first. wanted is asked last, right before the change.
func (d *Deployer) start(ctx context.Context, e domain.Enrollment, u domain.Unit, r domain.Resource, c domain.Component, wanted func() error) error {
	if r.Draining {
		return domain.ErrNotReady
	}
	if r.Running && !r.SecretsMissing {
		// It was started, but we were stopped before recording it.
		u.StartedAt = d.now()
		return d.store.SaveUnit(ctx, u)
	}
	if err := mayHaveSecrets(e, c); err != nil {
		return err
	}
	var files []domain.ResolvedFile
	defer func() {
		for _, f := range files {
			f.Content.Wipe()
		}
	}()
	for _, f := range c.SecretFiles {
		content, err := d.secrets.ResolveSecret(ctx, f.Ref, f.Version)
		if err != nil {
			return fmt.Errorf("secret file %s: %w", f.Filename, err)
		}
		files = append(files, domain.ResolvedFile{SecretFile: f, Content: content})
	}
	if err := wanted(); err != nil {
		return err
	}
	if r.Running {
		// It is as if it had never been started, so that it is once it has stopped.
		u.StartedAt = time.Time{}
		if err := d.store.SaveUnit(ctx, u); err != nil {
			return err
		}
		if err := d.compute.Stop(ctx, r.ID, c.DrainSec); err != nil {
			return err
		}
		return domain.ErrNotReady
	}
	if err := d.compute.Start(ctx, r.ID, files); err != nil {
		return fmt.Errorf("start: %w", err)
	}
	u.StartedAt, u.SecretsMissing = d.now(), false
	return d.store.SaveUnit(ctx, u)
}

// removeUnits removes the units that which picks. It fails with ErrNotReady until
// they are gone.
func (d *Deployer) removeUnits(ctx context.Context, id domain.InstallationID, which func(domain.Unit) bool) error {
	units, err := d.store.Units(ctx, id)
	if err != nil {
		return err
	}
	var errs []error
	waiting := false
	for _, u := range units {
		if !which(u) {
			continue
		}
		if err := d.removeUnit(ctx, u); errors.Is(err, domain.ErrNotReady) {
			waiting = true
		} else if err != nil {
			errs = append(errs, fmt.Errorf("remove %s: %w", u.Name, err))
		}
	}
	if len(errs) == 0 && waiting {
		return domain.ErrNotReady
	}
	return errors.Join(errs...)
}

func (d *Deployer) removeUnit(ctx context.Context, u domain.Unit) error {
	r, err := d.compute.Find(ctx, u)
	if errors.Is(err, domain.ErrNotFound) {
		if u.ResourceID == "" && d.now().Before(u.CreatedAt.Add(lostCreate)) {
			return domain.ErrNotReady // it may still appear
		}
		return d.store.RemoveUnit(ctx, u)
	}
	if err != nil {
		return err
	}
	u.ResourceID = r.ID
	if r.Running || r.Draining {
		r.Health = domain.UnitDraining
		if err := d.save(ctx, &u, r); err != nil {
			return err
		}
		if r.Draining {
			return domain.ErrNotReady
		}
		grace, err := d.drain(ctx, u)
		if err != nil {
			return err
		}
		if err := d.compute.Stop(ctx, r.ID, grace); err != nil {
			return err
		}
		return domain.ErrNotReady
	}
	if err := d.compute.Delete(ctx, r.ID); err != nil && !errors.Is(err, domain.ErrNotFound) {
		return err
	}
	return d.store.RemoveUnit(ctx, u)
}

// component returns what a unit was made from.
func (d *Deployer) component(ctx context.Context, u domain.Unit) (domain.Component, error) {
	r, err := d.store.Revision(ctx, u.Revision)
	if err != nil {
		return domain.Component{}, err
	}
	for _, c := range r.Release.Components {
		if c.Name == u.Component {
			return c, nil
		}
	}
	return domain.Component{}, fmt.Errorf("component %s: %w", u.Component, domain.ErrNotFound)
}

func (d *Deployer) drain(ctx context.Context, u domain.Unit) (int32, error) {
	c, err := d.component(ctx, u)
	return c.DrainSec, err
}

// Maintain implements domain.Runtime.
func (d *Deployer) Maintain(ctx context.Context, id domain.InstallationID) error {
	i, err := d.store.Installation(ctx, id)
	if err != nil {
		return err
	}
	settled := func() error { return d.settled(ctx, i) }
	if err := settled(); err != nil {
		return ignore(err, domain.ErrStale)
	}
	serves := func(u domain.Unit) bool {
		return i.Observed.State == domain.DesiredRunning && u.Generation == i.Observed.Generation
	}
	errs := []error{ignore(d.removeUnits(ctx, id, func(u domain.Unit) bool { return !serves(u) }), domain.ErrNotReady)}
	units, err := d.store.Units(ctx, id)
	errs = append(errs, err)
	for _, u := range units {
		if serves(u) {
			if err := d.watch(ctx, i, u, settled); err != nil {
				errs = append(errs, fmt.Errorf("component %s: %w", u.Component, err))
			}
		}
	}
	errs = append(errs, d.settlePins(ctx, i, settled))
	return ignore(errors.Join(errs...), domain.ErrStale)
}

// settled fails with ErrStale if the installation has moved on or is about to.
func (d *Deployer) settled(ctx context.Context, i domain.Installation) error {
	switch _, err := d.store.OpenOperation(ctx, i.ID); {
	case err == nil:
		return domain.ErrStale
	case !errors.Is(err, domain.ErrNotFound):
		return err
	}
	now, err := d.store.Installation(ctx, i.ID)
	if err == nil && (now.Generation != i.Generation || now.Observed != i.Observed) {
		err = domain.ErrStale
	}
	return err
}

// watch records how an active unit is. If it lost its secrets it gets the same
// versions again, as long as they are allowed and the unit is wanted.
func (d *Deployer) watch(ctx context.Context, i domain.Installation, u domain.Unit, settled func() error) error {
	r, err := d.compute.Find(ctx, u)
	if err != nil {
		u.Health = domain.UnitUnknown
		if errors.Is(err, domain.ErrNotFound) {
			u.Health = domain.UnitStopped
		}
		return errors.Join(err, d.store.SaveUnit(ctx, u))
	}
	if err := d.save(ctx, &u, r); err != nil {
		return err
	}
	if (!r.SecretsMissing && !u.StartedAt.IsZero()) || !i.Wants(u, false) {
		return nil
	}
	e, err := enrolled(ctx, d.store, i)
	if err != nil {
		return err
	}
	c, err := d.component(ctx, u)
	if err != nil {
		return err
	}
	return ignore(d.start(ctx, e, u, r, c, settled), domain.ErrNotReady)
}

// settlePins makes the pins fit the active revision, also after a failed rollout,
// and ends rollback windows. After an uninstall only the database keeps its pin.
func (d *Deployer) settlePins(ctx context.Context, i domain.Installation, settled func() error) error {
	var active *domain.Release
	if i.ActiveRevision != "" && i.UninstalledAt.IsZero() {
		r, err := d.store.Revision(ctx, i.ActiveRevision)
		if err != nil {
			return err
		}
		active = &r.Release
	}
	held, err := d.store.Pins(ctx, i.ID)
	if err != nil {
		return err
	}
	plan := domain.SettlePins(active, held, d.now())
	if len(plan.Keep)+len(plan.Remove) == 0 {
		return nil
	}
	e, err := enrolled(ctx, d.store, i)
	if err != nil {
		return err
	}
	return d.applyPins(ctx, i.ID, e, plan, held, false, settled)
}

func ignore(err, target error) error {
	if errors.Is(err, target) {
		return nil
	}
	return err
}

// unavailable marks a failure to find something out, which is no refusal.
func unavailable(err error) error {
	if err == nil || errors.Is(err, domain.ErrUnavailable) {
		return err
	}
	return fmt.Errorf("%w: %w", domain.ErrUnavailable, err)
}
