// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/Work-Fort/Starport/internal/domain"
)

// startGrace is how long a start whose answer was lost may still arrive. A job is
// told to start again only after that, and only if it never started.
const startGrace = 5 * time.Minute

// maxChecks is how often a restore tries to start and check its fresh drive.
const maxChecks = 5

// Worker brings databases, tasks and jobs to where they should be. It keeps
// nothing in memory: after a restart the store says what is left to do, and every
// call to a runtime can be repeated.
type Worker struct {
	store     TaskStores
	databases domain.DatabaseRuntime
	jobs      domain.JobRuntime
	secrets   domain.SecretResolver
	registry  domain.Registry
	now       func() time.Time
	// guard looks after the ingress of an installation while a task keeps the
	// reconciler from it.
	guard func(ctx context.Context, id domain.InstallationID) error
	// troubles has why the database of an installation isn't ready.
	troubles sync.Map
}

// trouble is the last error of one instance of a database.
type trouble struct {
	epoch int64
	err   error
}

// ready fails with ErrNotReady until the instance of d answers, or with what keeps it
// from that. Pass does the work.
func (w *Worker) ready(d domain.Database) error {
	if d.Writer == d.Epoch && d.Ready == d.Epoch {
		return nil
	}
	if t, ok := w.troubles.Load(d.InstallationID); ok && t.(trouble).epoch == d.Epoch {
		return fmt.Errorf("database: %w", t.(trouble).err)
	}
	return domain.ErrNotReady
}

// host returns where on its network the instance of d is that runs now. It is looked
// up each time: the next instance is elsewhere.
func (w *Worker) host(ctx context.Context, d domain.Database, on domain.Network) (string, error) {
	if err := w.ready(d); err != nil {
		return "", err
	}
	i := instance(d, d.Epoch)
	i.Network = on
	host, err := w.databases.Host(ctx, i)
	if errors.Is(err, domain.ErrStale) || errors.Is(err, domain.ErrSingleWriter) {
		return "", fmt.Errorf("the database is being replaced: %w", domain.ErrNotReady)
	}
	if err != nil {
		return "", fmt.Errorf("address of the database: %w", err)
	}
	return host, nil
}

// Runtimes is what a Worker acts on.
type Runtimes struct {
	Databases domain.DatabaseRuntime
	Jobs      domain.JobRuntime
	Secrets   domain.SecretResolver
	Registry  domain.Registry
	Now       func() time.Time // time.Now if nil
}

// NewWorker returns a Worker of store against r.
func NewWorker(store TaskStores, r Runtimes) *Worker {
	if r.Now == nil {
		r.Now = time.Now
	}
	return &Worker{store: store, databases: r.Databases, jobs: r.Jobs, secrets: r.Secrets, registry: r.Registry, now: r.Now}
}

// Run passes now and then every interval, until ctx ends.
func (w *Worker) Run(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := w.Pass(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("databases and jobs", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Pass looks at everything once. What fails is tried again by the next pass and
// doesn't hold up the rest.
func (w *Worker) Pass(ctx context.Context) error {
	var errs []error
	databases, err := w.store.Databases(ctx)
	errs = append(errs, err)
	for _, d := range databases {
		err := w.converge(ctx, d.InstallationID)
		w.troubles.Delete(d.InstallationID)
		if err != nil && !errors.Is(err, domain.ErrStale) {
			errs = append(errs, fmt.Errorf("database %s: %w", d.ID, err))
			if ctx.Err() == nil {
				w.troubles.Store(d.InstallationID, trouble{d.Epoch, err})
			}
		} else if err := w.schedule(ctx, d); err != nil {
			errs = append(errs, fmt.Errorf("scheduled backup of %s: %w", d.ID, err))
		}
	}
	jobs, err := w.store.OpenJobs(ctx)
	errs = append(errs, err)
	for _, r := range jobs {
		if err := w.advanceJob(ctx, r); err != nil && !errors.Is(err, domain.ErrStale) {
			errs = append(errs, fmt.Errorf("job run %s: %w", r.ID, err))
			if r.OperationID != "" && ctx.Err() == nil {
				errs = append(errs, w.store.BlockTask(ctx, r.OperationID, waitingFor(err)))
			}
		}
	}
	tasks, err := w.store.OpenTasks(ctx, batch)
	errs = append(errs, err)
	for _, t := range tasks {
		if w.guard != nil && (t.Kind == domain.OperationRestore || t.Kind == domain.OperationRotate) {
			errs = append(errs, w.guard(ctx, t.InstallationID))
		}
		if err := w.advanceTask(ctx, t); err != nil && !errors.Is(err, domain.ErrStale) {
			errs = append(errs, fmt.Errorf("task %s: %w", t.ID, err))
		}
	}
	gone, err := w.store.Uninstalling(ctx)
	errs = append(errs, err)
	for _, id := range gone {
		errs = append(errs, w.store.FinishUninstall(ctx, id))
	}
	return errors.Join(errs...)
}

// instance returns an instance of d without its network, which is enough to find it.
func instance(d domain.Database, epoch int64) domain.Instance {
	return domain.Instance{Key: string(d.ID), Epoch: epoch, ProjectID: d.ProjectID, Drive: d.Drive, Spec: d.Spec}
}

// networkOf returns the network of the installation of d.
func networkOf(d domain.Database, e domain.Enrollment) domain.Network {
	return domain.Network{ID: d.Network, Name: networkName(d.InstallationID), CIDR: e.NetworkCIDR}
}

// enrollment returns what the operator allows an installation now.
func (w *Worker) enrollment(ctx context.Context, id domain.InstallationID) (domain.Enrollment, error) {
	i, err := w.store.Installation(ctx, id)
	if err != nil {
		return domain.Enrollment{}, err
	}
	return enrolled(ctx, w.store, i)
}

// resolve returns a secret that the installation may still have.
func (w *Worker) resolve(ctx context.Context, e domain.Enrollment, s domain.SecretVersion) (domain.Secret, error) {
	if !slices.Contains(e.Secrets, s.Ref) {
		return domain.Secret{}, fmt.Errorf("the installation may not have the secret: %w", domain.ErrPermissionDenied)
	}
	return w.secrets.ResolveSecret(ctx, s.Ref, s.Version)
}

// pin has Factory keep image as what is deployed, and before that previous, if there
// is one, to go back to. It returns how to pull image.
func (w *Worker) pin(ctx context.Context, e domain.Enrollment, p domain.Pin, previous domain.ImageRef) (string, error) {
	p.InstallationID = e.BoundTo
	if previous != (domain.ImageRef{}) && previous != p.Image {
		back := p
		back.Purpose, back.Image = domain.PinRollback, previous
		if err := keepPin(ctx, w.store, w.registry, e, back); err != nil {
			return "", fmt.Errorf("pin the image: %w", err)
		}
	}
	p.Purpose = domain.PinDeployed
	if err := keepPin(ctx, w.store, w.registry, e, p); err != nil {
		return "", fmt.Errorf("pin the image: %w", err)
	}
	ref, err := w.registry.PullRef(ctx, e, p.Image)
	if err != nil {
		return "", fmt.Errorf("find the image: %w", err)
	}
	return ref, nil
}

// converge runs the database if the installation should run, and stops it once
// the components have stopped.
func (w *Worker) converge(ctx context.Context, id domain.InstallationID) error {
	i, err := w.store.Installation(ctx, id)
	if err != nil {
		return err
	}
	d, err := w.store.Database(ctx, id)
	if err != nil {
		return err
	}
	run := i.Desired == domain.DesiredRunning
	idle := i.Observed.State == domain.DesiredStopped && i.Observed.Generation == i.Generation
	if !run && !idle {
		return nil // the components go first
	}
	if !run {
		state := domain.DatabaseStopped
		if i.UninstallRequested {
			state = domain.DatabaseRetained
		}
		if d.Writer == 0 && d.State == state {
			return nil
		}
		// A migration whose rollout was cut short may end: it has a time limit.
		if jobs, err := w.store.OpenJobs(ctx); err != nil || slices.ContainsFunc(jobs, func(r domain.JobRun) bool {
			return r.InstallationID == id && r.State == domain.JobRunning
		}) {
			return err
		}
		return w.release(ctx, d, state)
	}
	if d.Writer != 0 && d.Writer != d.Epoch {
		if err := w.release(ctx, d, d.State); err != nil {
			return err
		}
		if d, err = w.store.Database(ctx, id); err != nil {
			return err
		}
	}
	return w.start(ctx, d)
}

// schedule asks for a backup when the policy of d wants one, and removes those that
// are too many.
func (w *Worker) schedule(ctx context.Context, d domain.Database) error {
	last := d.CreatedAt
	if d.LastBackupAt.After(last) {
		last = d.LastBackupAt
	}
	if d.State != domain.DatabaseRunning || !d.Spec.Backup.Due(last, w.now()) {
		return nil
	}
	i, err := w.store.Installation(ctx, d.InstallationID)
	if err != nil {
		return err
	}
	surplus, err := w.store.Surplus(ctx, i.ID, int(d.Spec.Backup.KeepCount))
	if errors.Is(err, domain.ErrInProgress) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, b := range surplus {
		if err := w.databases.DeleteSnapshot(ctx, b.Snapshot); err != nil {
			return fmt.Errorf("remove backup %s: %w", b.ID, err)
		}
		if err := w.store.ForgetBackup(ctx, b.ID); err != nil {
			return err
		}
	}
	// One that failed is tried again in the next hour.
	_, err = w.store.CreateTask(ctx, domain.NewTask{InstallationID: i.ID, Kind: domain.OperationBackup, Expected: i.Generation,
		IdempotencyKey: fmt.Sprintf("scheduled-%d", w.now().Unix()/3600), CreatedBy: "service:starport", Scheduled: true})
	for _, later := range []error{domain.ErrInProgress, domain.ErrStale, domain.ErrNotReady, domain.ErrUninstalled, domain.ErrIdempotencyMismatch} {
		err = ignore(err, later)
	}
	return err
}

// release makes sure that nothing writes to the drive any more, and only then
// says so.
func (w *Worker) release(ctx context.Context, d domain.Database, state domain.DatabaseState) error {
	if d.Writer != 0 {
		if err := w.databases.Fence(ctx, string(d.ID), d.Writer, d.Drive); err != nil {
			return fmt.Errorf("fence instance %d: %w", d.Writer, err)
		}
	}
	return w.store.ReleaseWriter(ctx, d.ID, d.Writer, state)
}

func (w *Worker) start(ctx context.Context, d domain.Database) error {
	if d.Drive == "" {
		drive, err := w.databases.CreateDrive(ctx, domain.Drive{Key: string(d.ID), ProjectID: d.ProjectID, SizeGiB: d.Spec.StorageGiB})
		if err != nil {
			return fmt.Errorf("create drive: %w", err)
		}
		if err := w.store.SetDrive(ctx, d.ID, drive); err != nil {
			return err
		}
		d.Drive = drive
	}
	now := instance(d, d.Epoch)
	if d.Writer == d.Epoch && d.Ready == d.Epoch {
		running, err := w.databases.Running(ctx, now)
		if err != nil || running {
			return err
		}
	}
	e, err := w.enrollment(ctx, d.InstallationID)
	if err != nil {
		return err
	}
	now.Network = networkOf(d, e)
	credential := d.Credential()
	now.Version = credential.Version
	password, err := w.resolve(ctx, e, credential)
	if err != nil {
		return fmt.Errorf("password: %w", err)
	}
	defer password.Wipe()
	if now.Image, err = w.pin(ctx, e, domain.Pin{Subject: domain.SubjectDatabase, Image: d.Spec.Image}, d.PreviousImage); err != nil {
		return err
	}
	if err := w.store.ClaimWriter(ctx, d.ID, d.Epoch, d.Drive); err != nil {
		return err
	}
	err = w.databases.StartInstance(ctx, now, password)
	if errors.Is(err, domain.ErrStale) {
		// The instance is gone, or no use. The next pass starts a new one.
		slog.Warn("a database instance is replaced", "database", d.ID, "epoch", d.Epoch, "err", err)
		d.Writer = d.Epoch
		if kept := w.release(ctx, d, d.State); kept != nil {
			return fmt.Errorf("replace an instance: %w", kept)
		}
		return err
	}
	if err != nil {
		return fmt.Errorf("start: %w", err)
	}
	return w.store.MarkReady(ctx, d.ID, d.Epoch, credential.Version)
}

// advanceTask does the next steps of t. It ends t if there is nothing left to do
// or no way on, and otherwise records what t waits for.
func (w *Worker) advanceTask(ctx context.Context, t domain.Task) error {
	var err error
	switch t.Kind {
	case domain.OperationBackup:
		err = w.backup(ctx, t)
	case domain.OperationRestore:
		err = w.restore(ctx, t)
	case domain.OperationRotate:
		err = w.rotate(ctx, t)
	case domain.OperationJob:
		return w.followJob(ctx, t)
	default:
		err = fmt.Errorf("task kind %q: %w", t.Kind, domain.ErrInvalid)
	}
	switch {
	case ctx.Err() != nil:
		return ctx.Err() // being stopped says nothing about the task
	case err == nil, errors.Is(err, domain.ErrStale) && !errors.Is(err, domain.ErrUnhealthy):
		return err
	case errors.Is(err, domain.ErrUnhealthy), errors.Is(err, domain.ErrInvalid), errors.Is(err, domain.ErrNotFound):
		// Trying again won't help. The database wasn't touched by a backup, nor by a
		// restore that isn't prepared.
		now, lost := w.store.Task(ctx, t.ID)
		if lost != nil {
			return errors.Join(err, lost)
		}
		if t.Kind == domain.OperationBackup || t.Kind == domain.OperationRestore && !now.Prepared {
			return errors.Join(err, w.store.EndTask(ctx, t.ID, domain.TaskFailed, domain.FailureInternal))
		}
	}
	return errors.Join(err, w.store.BlockTask(ctx, t.ID, waitingFor(err)))
}

// waitingFor returns the code for an err after which it is tried again.
func waitingFor(err error) domain.FailureCode {
	if code := domain.FailureOf(err); code != domain.FailureInternal {
		return code
	}
	return domain.FailureUnavailable
}

func (w *Worker) backup(ctx context.Context, t domain.Task) error {
	b, err := w.store.Backup(ctx, t.BackupID)
	if err != nil {
		return err
	}
	made, err := w.databases.Snapshot(ctx, b.Drive, string(b.ID))
	if err != nil {
		return fmt.Errorf("snapshot: %w", err)
	}
	return w.store.CompleteBackup(ctx, t.ID, made)
}

func (w *Worker) rotate(ctx context.Context, t domain.Task) error {
	d, err := w.store.Database(ctx, t.InstallationID)
	if err != nil {
		return err
	}
	if d.Spec.Credential.Version != t.Version {
		if d.Pending != t.Version {
			// The present password goes on working until the new one is at hand.
			e, err := w.enrollment(ctx, d.InstallationID)
			if err != nil {
				return err
			}
			password, err := w.resolve(ctx, e, domain.SecretVersion{Ref: d.Spec.Credential.Ref, Version: t.Version})
			if err != nil {
				return fmt.Errorf("new password: %w", err)
			}
			password.Wipe()
			if err := w.store.StageCredential(ctx, t.ID); err != nil {
				return err
			}
		}
		if err := w.converge(ctx, t.InstallationID); err != nil {
			return err
		}
		if d, err = w.store.Database(ctx, t.InstallationID); err != nil {
			return err
		}
		if d.Spec.Credential.Version != t.Version {
			return fmt.Errorf("the role doesn't have the new password yet: %w", domain.ErrUnavailable)
		}
	}
	return w.store.EndTask(ctx, t.ID, domain.TaskSucceeded, "")
}

// restore reads the backup into a fresh drive, checks that on a network of its
// own, and only then takes the drive in use away from the database.
func (w *Worker) restore(ctx context.Context, t domain.Task) error {
	d, err := w.store.Database(ctx, t.InstallationID)
	if err != nil {
		return err
	}
	if d.Drive != t.Drive || t.Drive == "" {
		if err := w.prepare(ctx, d, &t); err != nil {
			return err
		}
		if d.Writer != 0 {
			if err := w.release(ctx, d, d.State); err != nil {
				return err
			}
		}
		if err := w.store.SwitchDrive(ctx, t.ID); err != nil {
			return err
		}
	}
	if err := w.converge(ctx, t.InstallationID); err != nil {
		return err
	}
	i, err := w.store.Installation(ctx, t.InstallationID)
	if err != nil {
		return err
	}
	if d, err = w.store.Database(ctx, t.InstallationID); err != nil {
		return err
	}
	if i.Desired == domain.DesiredRunning && (d.Writer != d.Epoch || d.Ready != d.Epoch) {
		return fmt.Errorf("the restored database doesn't run yet: %w", domain.ErrUnavailable)
	}
	return w.store.EndTask(ctx, t.ID, domain.TaskSucceeded, "")
}

func (w *Worker) prepare(ctx context.Context, d domain.Database, t *domain.Task) error {
	if t.Prepared {
		return nil
	}
	e, err := w.enrollment(ctx, d.InstallationID)
	if err != nil {
		return err
	}
	password, err := w.resolve(ctx, e, d.Spec.Credential)
	if err != nil {
		return fmt.Errorf("password: %w", err)
	}
	defer password.Wipe()
	image, err := w.pin(ctx, e, domain.Pin{Subject: domain.SubjectDatabase, Image: d.Spec.Image}, d.PreviousImage)
	if err != nil {
		return err
	}
	if t.Drive == "" {
		b, err := w.store.Backup(ctx, t.BackupID)
		if err != nil {
			return err
		}
		if b.DatabaseID != d.ID || b.State != domain.BackupCompleted {
			return fmt.Errorf("backup %s: %w", b.ID, domain.ErrPermissionDenied)
		}
		drive, err := w.databases.Restore(ctx, b.Snapshot, b.Drive, domain.Drive{Key: string(t.ID), ProjectID: d.ProjectID, SizeGiB: d.Spec.StorageGiB})
		if err != nil {
			return fmt.Errorf("restore to a fresh drive: %w", err)
		}
		if err := w.store.SetTaskDrive(ctx, t.ID, drive); err != nil {
			return err
		}
		t.Drive = drive
	}
	epoch, err := w.store.Preparing(ctx, t.ID)
	if err != nil {
		return err
	}
	if epoch > 0 { // an earlier try may still have the drive
		if err := w.databases.Fence(ctx, string(t.ID), epoch, t.Drive); err != nil {
			return fmt.Errorf("fence the last check: %w", err)
		}
	}
	if epoch, err = w.store.BeginPrepare(ctx, t.ID, epoch); err != nil {
		return err
	}
	apart := domain.Network{ID: d.Quarantine, Name: restoreNetworkName(d.InstallationID), CIDR: e.RestoreCIDR, Only: string(t.ID)}
	check := domain.Instance{Key: string(t.ID), Epoch: epoch, ProjectID: d.ProjectID, Network: apart, Drive: t.Drive, Image: image, Spec: d.Spec,
		Version: d.Spec.Credential.Version, Verify: true}
	// The backup can hold a retired password. This replaces it before the drive gets
	// onto the network of the installation.
	err = w.databases.StartInstance(ctx, check, password)
	if err == nil {
		err = w.databases.Check(ctx, check)
	}
	if fence := w.databases.Fence(ctx, string(t.ID), epoch, t.Drive); fence != nil {
		return fmt.Errorf("fence the check: %w", fence)
	}
	if err != nil {
		if epoch >= maxChecks && ctx.Err() == nil {
			err = errors.Join(domain.ErrUnhealthy, err)
		}
		return fmt.Errorf("check the fresh drive: %w", err)
	}
	return w.store.MarkPrepared(ctx, t.ID)
}
