// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/Work-Fort/Starport/internal/domain"
)

// lostCreate is how long a create whose answer was lost may still make its unit.
// It is longer than the runtime adapter waits for an answer.
const lostCreate = 2 * time.Minute

// recoverEvery is the length of the periods in each of which one recovery of the same
// generation may be tried.
const recoverEvery = time.Hour

// Deployer implements domain.Runtime. It records each unit and pin before it makes
// it, and checks that the operation is still wanted before each change.
type Deployer struct {
	store    domain.RuntimeStore
	registry domain.Registry
	compute  domain.Compute
	secrets  domain.SecretResolver
	now      func() time.Time
	// worker runs the databases and migrations, and ingress moves the traffic.
	// Without them no release may need any.
	worker  *Worker
	ingress *Ingress
	// upstream gets apps their certificates. Without it no slot may need one.
	upstream *UpstreamTLS
	// imports copies images to Factory. Without it no operation may need that.
	imports *Importer
}

var _ domain.Runtime = (*Deployer)(nil)

// NewDeployer returns a Deployer. now is the clock.
func NewDeployer(store domain.RuntimeStore, registry domain.Registry, compute domain.Compute, secrets domain.SecretResolver, now func() time.Time) *Deployer {
	return &Deployer{store: store, registry: registry, compute: compute, secrets: secrets, now: now}
}

// With has the Deployer use worker for databases and migrations, and ingress for
// traffic. In turn worker has the Deployer look after the traffic during its tasks.
func (d *Deployer) With(worker *Worker, ingress *Ingress) *Deployer {
	d.worker, d.ingress = worker, ingress
	worker.guard = func(ctx context.Context, id domain.InstallationID) error {
		i, err := d.store.Installation(ctx, id)
		if err != nil {
			return err
		}
		e, err := enrolled(ctx, d.store, i)
		if err != nil {
			return err
		}
		return d.guard(ctx, i, e)
	}
	return d
}

// Enroll has the Deployer get apps their certificates with upstream.
func (d *Deployer) Enroll(upstream *UpstreamTLS) *Deployer {
	d.upstream = upstream
	return d
}

// Import has the Deployer copy images to Factory with m.
func (d *Deployer) Import(m *Importer) *Deployer {
	d.imports = m
	return d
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
		if i.Generation != op.Generation {
			return reached, domain.ErrStale
		}
		// Ports are only given up once nothing leads to them.
		if err := d.withdraw(ctx, i, nil); err != nil {
			return reached, err
		}
		if err := d.upstream.retire(ctx, i.ID, func(domain.UpstreamEnrollment) bool { return true }); err != nil {
			return reached, err
		}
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
	if i.Generation != op.Generation {
		return domain.Observation{}, domain.ErrStale
	}
	r := &rollout{Deployer: d, i: i, enrollment: e, op: op, target: target}
	if err := r.run(ctx); err != nil {
		return domain.Observation{}, err
	}
	reached.ResourceID = r.network.ID
	return reached, nil
}

// enrolled returns what the operator allows the installation now.
func enrolled(ctx context.Context, store domain.EnrollmentReader, i domain.Installation) (domain.Enrollment, error) {
	e, err := store.Enrollment(ctx, i.EnrollmentID)
	if errors.Is(err, domain.ErrNotFound) || (err == nil && e.BoundTo != i.ID) {
		return e, fmt.Errorf("the installation isn't enrolled: %w", domain.ErrPermissionDenied)
	}
	return e, unavailable(err)
}

// mayHaveSecrets checks that the installation is still allowed every secret of the
// components and of the database.
func mayHaveSecrets(e domain.Enrollment, r domain.Release) error {
	for _, c := range r.Components {
		if err := mayHaveFiles(e, c); err != nil {
			return err
		}
	}
	if r.Database != nil && !slices.Contains(e.Secrets, r.Database.Credential.Ref) {
		return fmt.Errorf("the installation may not have the password of its database: %w", domain.ErrPermissionDenied)
	}
	return nil
}

func mayHaveFiles(e domain.Enrollment, c domain.Component) error {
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
	// components it doesn't ask again for those it made. An import comes before that attempt.
	asked := op.Status == domain.OperationRunning && (len(op.Imports) == 0 || op.Imported)
	return d.applyPins(ctx, i.ID, e, plan, held, asked, fence)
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

// Nexus takes names of up to 24 characters: a-z, 0-9 and, inside, hyphens.

func networkName(id domain.InstallationID) string { return "starport-" + short(id) }

func restoreNetworkName(id domain.InstallationID) string { return "sp-rst-" + short(id) }

func unitName(id domain.InstallationID, generation int64, component string) string {
	return strings.TrimRight(fmt.Sprintf("sp-%s-%.8s", short(id, generation, component), component), "-")
}

// unitOf returns the unit that serves component, under the name it was made with:
// earlier versions of Starport named units differently.
func (d *Deployer) unitOf(ctx context.Context, id domain.InstallationID, generation int64, revision domain.RevisionID, component string) (domain.Unit, error) {
	u := domain.Unit{InstallationID: id, Generation: generation, Component: component, Revision: revision, Name: unitName(id, generation, component)}
	units, err := d.store.Units(ctx, id)
	for _, made := range units {
		if made.Generation == generation && made.Component == component {
			u.Name = made.Name
		}
	}
	return u, err
}

// workloadKey identifies a unit with everything it is made from, also the versions
// of its secrets: Nexus doesn't compare those when a create is repeated.
func workloadKey(u domain.Unit, c domain.Component, env map[string]string) (string, error) {
	document, err := json.Marshal(struct {
		Installation domain.InstallationID
		Generation   int64
		Revision     domain.RevisionID
		Component    domain.Component
		Env          map[string]string `json:",omitempty"`
	}{u.InstallationID, u.Generation, u.Revision, c, env})
	sum := sha256.Sum256(document)
	return "starport-" + hex.EncodeToString(sum[:]), err
}

// unit is a component of a rollout and what the runtime has of it.
type unit struct {
	domain.Unit
	c    domain.Component
	seen domain.Resource
}

// stage makes one component without starting it, on the private network only.
func (r *rollout) stage(ctx context.Context, c domain.Component) (unit, error) {
	u, err := r.store.AddUnit(ctx, r.op.ID, domain.Unit{InstallationID: r.i.ID, Generation: r.op.Generation, Component: c.Name,
		Revision: r.target.ID, Name: unitName(r.i.ID, r.op.Generation, c.Name)})
	if err != nil {
		return unit{}, err
	}
	var seen domain.Resource
	if u.ResourceID != "" {
		seen, err = r.compute.Find(ctx, u)
	} else {
		seen, err = r.create(ctx, u, c)
	}
	if err != nil {
		return unit{}, err
	}
	if !strings.HasSuffix(seen.Image, "@"+c.Image.Digest) || seen.NetworkID != r.network.ID {
		return unit{}, fmt.Errorf("%s runs something else or elsewhere: %w", u.Name, domain.ErrConflict)
	}
	u.ResourceID = seen.ID
	return unit{u, c, seen}, r.save(ctx, &u, seen)
}

// runUnit starts one component with env, and fails with ErrNotReady until it works.
func (r *rollout) runUnit(ctx context.Context, u unit, env map[string]string) error {
	outdated, err := outdated(u.seen, env)
	if err != nil {
		return err
	}
	if u.StartedAt.IsZero() || u.seen.SecretsMissing || outdated {
		wanted := func() error {
			if err := r.compute.CheckNetwork(ctx, r.network); err != nil {
				return err
			}
			return r.fence(ctx)
		}
		if err := r.start(ctx, r.enrollment, u.Unit, u.seen, u.c, env, wanted); err != nil {
			return err
		}
		return domain.ErrNotReady
	}
	switch {
	case u.seen.Health == domain.UnitHealthy:
		return nil
	case r.now().After(u.StartedAt.Add(u.c.StartupTimeout())):
		return domain.ErrStartupTimeout
	}
	return domain.ErrNotReady
}

func (r *rollout) create(ctx context.Context, u domain.Unit, c domain.Component) (domain.Resource, error) {
	ref, err := r.registry.PullRef(ctx, r.enrollment, c.Image)
	if err != nil {
		return domain.Resource{}, fmt.Errorf("find the image: %w", err)
	}
	env := r.upstreamEnv(c)
	key, err := workloadKey(u, c, env)
	if err != nil {
		return domain.Resource{}, err
	}
	if err := r.fence(ctx); err != nil {
		return domain.Resource{}, err
	}
	return r.compute.Create(ctx, domain.Workload{Name: u.Name, Key: key, InstallationID: r.i.ID, Generation: u.Generation,
		ProjectID: r.i.ProjectID, Network: r.network, Image: ref, Component: c, Env: env})
}

func (d *Deployer) save(ctx context.Context, u *domain.Unit, r domain.Resource) error {
	u.Health, u.SecretsMissing, u.Restarts = r.Health, r.SecretsMissing, r.Restarts
	return d.store.SaveUnit(ctx, *u)
}

// addresses returns the variables that tell the units of one generation of i where
// they and the database are. seen has all of those units by component. It fails if any
// address is missing, since nothing finds the others by name.
func (d *Deployer) addresses(ctx context.Context, i domain.Installation, e domain.Enrollment, seen map[string]domain.Resource) (map[string]string, error) {
	on := domain.Network{Name: networkName(i.ID), CIDR: e.NetworkCIDR}
	a := domain.Addresses{Components: map[string]string{}}
	for component, r := range seen {
		host, err := on.Host(r.IP)
		if err != nil {
			return nil, fmt.Errorf("address of component %s: %w", component, err)
		}
		a.Components[component] = host
	}
	db, err := d.store.Database(ctx, i.ID)
	if errors.Is(err, domain.ErrNotFound) {
		return a.Env(), nil
	}
	if err != nil {
		return nil, err
	}
	if d.worker == nil {
		return nil, fmt.Errorf("the database has no address: %w", domain.ErrUnavailable)
	}
	a.Database = &db
	a.DatabaseHost, err = d.worker.host(ctx, db, networkOf(db, e))
	return a.Env(), err
}

// outdated reports whether r was told something else than env, such as the address
// of an instance of the database that was replaced. It fails if r runs and that
// can't be known.
func outdated(r domain.Resource, env map[string]string) (bool, error) {
	known, differs := false, false
	for k, v := range env {
		have, ok := r.Env[k]
		known = known || ok
		differs = differs || have != v
	}
	if r.Running && differs && !known {
		return false, fmt.Errorf("the runtime doesn't say what VM %s was told: %w", r.ID, domain.ErrUnavailable)
	}
	return differs, nil
}

// start starts a unit with env and its secrets, which only this start gets to see. One
// that runs without them is stopped first. wanted is asked last, right before the
// change.
func (d *Deployer) start(ctx context.Context, e domain.Enrollment, u domain.Unit, r domain.Resource, c domain.Component, env map[string]string, wanted func() error) error {
	if r.Draining {
		return domain.ErrNotReady
	}
	outdated, err := outdated(r, env)
	if err != nil {
		return err
	}
	if r.Running && !r.SecretsMissing && !outdated {
		// It was started, but we were stopped before recording it.
		u.StartedAt = d.now()
		return d.store.SaveUnit(ctx, u)
	}
	if err := mayHaveFiles(e, c); err != nil {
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
	// The runtime may be about to restart one that ended by itself. Only a stop keeps
	// it from running on with the env of before.
	if r.Running || outdated && r.Health == domain.UnitStopped {
		// It is as if it had never been started, so that it is once it has stopped.
		u.StartedAt = time.Time{}
		if err := d.store.SaveUnit(ctx, u); err != nil {
			return err
		}
		if err := d.compute.Stop(ctx, r.ID, c.DrainSec); err != nil {
			return err
		}
		if r.Running {
			return domain.ErrNotReady
		}
	}
	if outdated {
		if err := d.compute.SetEnv(ctx, r.ID, env); err != nil {
			return fmt.Errorf("tell it the addresses: %w", err)
		}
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
	// First of all, so that no certificate is given out for it any more.
	if err := d.upstream.retire(ctx, u.InstallationID, forUnit(u)); err != nil {
		return err
	}
	r, err := d.compute.Find(ctx, u)
	if errors.Is(err, domain.ErrNotFound) {
		if u.ResourceID == "" && d.now().Before(u.CreatedAt.Add(lostCreate)) {
			return domain.ErrNotReady // it may still appear
		}
		if err := d.upstream.discard(ctx, u); err != nil {
			return err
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
	if err := d.upstream.discard(ctx, u); err != nil {
		return err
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
	active, err := d.active(ctx, i)
	if err != nil {
		return err
	}
	safe, err := d.settleIngress(ctx, i, active)
	errs := []error{err}
	if safe { // nothing leads to the units that go
		errs = append(errs, ignore(d.removeUnits(ctx, id, func(u domain.Unit) bool { return !serves(u) }), domain.ErrNotReady))
	}
	units, err := d.store.Units(ctx, id)
	units = slices.DeleteFunc(units, func(u domain.Unit) bool { return !serves(u) })
	watched := d.watch(ctx, i, units, settled)
	if errors.Is(watched, domain.ErrStale) {
		return nil // the next generation looks at everything again
	}
	errs = append(errs, err, watched)
	errs = append(errs, d.settleDatabase(ctx, i, active), d.settlePins(ctx, i, active, settled))
	return ignore(errors.Join(errs...), domain.ErrStale)
}

// active returns the release that runs or would run again, or nil.
func (d *Deployer) active(ctx context.Context, i domain.Installation) (*domain.Release, error) {
	if i.ActiveRevision == "" || !i.UninstalledAt.IsZero() {
		return nil, nil
	}
	r, err := d.store.Revision(ctx, i.ActiveRevision)
	return &r.Release, err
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

// watch records how the active units are. One that has stopped is started again, one
// that lost its secrets gets the same versions again, and one that was told an address
// that has changed gets the present one, as long as that is allowed and the unit is
// wanted. If one is gone, all are replaced: see replaceLost.
func (d *Deployer) watch(ctx context.Context, i domain.Installation, units []domain.Unit, settled func() error) error {
	var errs []error
	seen := map[string]domain.Resource{}
	gone := false
	for n := range units {
		u := &units[n]
		r, err := d.compute.Find(ctx, *u)
		if err != nil {
			u.Health = domain.UnitUnknown
			if errors.Is(err, domain.ErrNotFound) {
				u.Health = domain.UnitStopped
				gone = gone || i.Wants(*u, false)
			}
			err = errors.Join(err, d.store.SaveUnit(ctx, *u))
		} else {
			seen[u.Component] = r
			err = d.save(ctx, u, r)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("component %s: %w", u.Component, err))
		}
	}
	if gone {
		return d.replaceLost(ctx, i, errors.Join(errs...), settled)
	}
	if len(errs) > 0 || len(units) == 0 {
		return errors.Join(errs...) // without all addresses none is started
	}
	e, err := enrolled(ctx, d.store, i)
	if err != nil {
		return err
	}
	env, err := d.addresses(ctx, i, e, seen)
	if err != nil {
		return ignore(err, domain.ErrNotReady)
	}
	wanted := func() error {
		if err := d.compute.CheckNetwork(ctx, domain.Network{ID: i.Observed.ResourceID, Name: networkName(i.ID), CIDR: e.NetworkCIDR}); err != nil {
			return err
		}
		return settled()
	}
	for _, u := range units {
		if err := d.revive(ctx, i, e, u, seen[u.Component], env, wanted); err != nil {
			errs = append(errs, fmt.Errorf("component %s: %w", u.Component, err))
		}
	}
	return errors.Join(errs...)
}

// replaceLost submits a start of the active revision, since a unit of it is gone. A new
// generation makes all units anew, and the traffic moves once they work. It returns
// ErrStale if the installation moves on, by this or something else. A recovery that
// failed is only repeated in another recoverEvery; until then it returns lost.
func (d *Deployer) replaceLost(ctx context.Context, i domain.Installation, lost error, settled func() error) error {
	if _, err := enrolled(ctx, d.store, i); err != nil {
		return errors.Join(lost, err)
	}
	if err := settled(); err != nil {
		return err
	}
	op, err := d.store.Submit(ctx, domain.Change{Kind: domain.OperationStart, Caller: "service:starport", ProjectID: i.ProjectID,
		Installation: i.ID, Expected: i.Generation,
		Key: fmt.Sprintf("recover-%d-%d", i.Observed.Generation, d.now().Unix()/int64(recoverEvery/time.Second))})
	switch {
	case err == nil:
		slog.Warn("a component is gone: start all anew", "installation", i.ID, "observed_generation", i.Observed.Generation,
			"operation", op.ID, "generation", op.Generation)
		return domain.ErrStale
	case errors.Is(err, domain.ErrStale), errors.Is(err, domain.ErrInProgress), errors.Is(err, domain.ErrUninstalled):
		return domain.ErrStale
	case errors.Is(err, domain.ErrIdempotencyMismatch):
		return lost // the one before raised the generation, and failed
	}
	return errors.Join(lost, fmt.Errorf("recover: %w", err))
}

// revive starts u again if it has stopped, or lacks its secrets or what env says.
func (d *Deployer) revive(ctx context.Context, i domain.Installation, e domain.Enrollment, u domain.Unit, r domain.Resource, env map[string]string, wanted func() error) error {
	outdated, err := outdated(r, env)
	if err != nil {
		return err
	}
	if r.Running && !r.SecretsMissing && !u.StartedAt.IsZero() && !outdated || !i.Wants(u, false) {
		return nil
	}
	c, err := d.component(ctx, u)
	if err != nil {
		return err
	}
	return ignore(d.start(ctx, e, u, r, c, env, wanted), domain.ErrNotReady)
}

// settlePins makes the pins fit the active revision, also after a failed rollout,
// and ends rollback windows. After an uninstall only the database keeps its pin.
func (d *Deployer) settlePins(ctx context.Context, i domain.Installation, active *domain.Release, settled func() error) error {
	held, err := d.store.Pins(ctx, i.ID)
	if err != nil {
		return err
	}
	plan := domain.SettlePins(active, held, d.now())
	if !i.UninstalledAt.IsZero() { // no job runs any more; only the database is kept
		for _, h := range held {
			if h.Subject == domain.SubjectAdHocJob {
				plan.Remove = append(plan.Remove, h)
			}
		}
	}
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
