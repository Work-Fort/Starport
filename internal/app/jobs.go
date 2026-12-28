// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Work-Fort/Starport/internal/domain"
)

// advanceJob finds out what a job did, and starts it if it never started.
func (w *Worker) advanceJob(ctx context.Context, r domain.JobRun) error {
	if r.State == domain.JobPending {
		return w.startJob(ctx, r, true)
	}
	seen, err := w.jobs.Observe(ctx, r.ID)
	if err != nil {
		return fmt.Errorf("observe: %w", err)
	}
	if seen.Phase == domain.JobActive {
		if w.now().Before(r.StartedAt.Add(time.Duration(r.Spec.MaxDurationSec) * time.Second)) {
			return nil
		}
		if err := w.jobs.Stop(ctx, r.ID); err != nil {
			return fmt.Errorf("stop: %w", err)
		}
		// It may have ended by itself just before: only what it says now counts.
		if seen, err = w.jobs.Observe(ctx, r.ID); err != nil {
			return fmt.Errorf("observe: %w", err)
		}
		if seen.Phase == domain.JobActive {
			return fmt.Errorf("it doesn't stop: %w", domain.ErrUnavailable)
		}
	}
	switch seen.Phase {
	case domain.JobExited:
		switch {
		case seen.Killed, seen.ExitCode != nil && *seen.ExitCode != 0:
			return w.store.EndJob(ctx, r.ID, domain.JobFailed, seen.ExitCode, domain.FailureJob)
		case seen.ExitCode != nil:
			return w.store.EndJob(ctx, r.ID, domain.JobSucceeded, seen.ExitCode, "")
		}
	case domain.JobNeverStarted, domain.JobAbsent:
		if r.State == domain.JobUnknown || w.now().Before(r.StartedAt.Add(startGrace)) {
			return nil
		}
		return w.startJob(ctx, r, seen.Phase == domain.JobNeverStarted)
	}
	return w.unknown(ctx, r)
}

func (w *Worker) unknown(ctx context.Context, r domain.JobRun) error {
	if r.State == domain.JobUnknown {
		return nil
	}
	return w.store.EndJob(ctx, r.ID, domain.JobUnknown, nil, domain.FailureOutcomeUnknown)
}

// startJob starts r if it is still approved. That r may have started is recorded
// first, so that a lost answer is never taken for a job that didn't run. fresh
// says that it is certain that r didn't run yet.
func (w *Worker) startJob(ctx context.Context, r domain.JobRun, fresh bool) error {
	refuse := func(err error) error {
		if !fresh {
			return errors.Join(err, w.unknown(ctx, r))
		}
		return errors.Join(err, w.store.EndJob(ctx, r.ID, domain.JobFailed, nil, domain.FailureOf(err)))
	}
	i, err := w.store.Installation(ctx, r.InstallationID)
	if err != nil {
		return err
	}
	if i.Generation != r.Generation {
		return refuse(fmt.Errorf("the installation has moved on: %w", domain.ErrJobFailed))
	}
	if r.Purpose == domain.JobMigration {
		// The approval may come back after the rollout has failed, for want of it.
		if err := w.store.CheckOpen(ctx, r.Migration.RolloutID); errors.Is(err, domain.ErrStale) {
			return refuse(fmt.Errorf("the rollout has ended: %w", domain.ErrJobFailed))
		} else if err != nil && !errors.Is(err, domain.ErrNotFound) {
			return err
		}
	}
	d, err := w.store.Database(ctx, r.InstallationID)
	if err != nil {
		return err
	}
	e, err := approved(ctx, w.store, i, r.Purpose, r.Network, r.Spec, "job")
	if err != nil {
		if errors.Is(err, domain.ErrPermissionDenied) {
			return refuse(err)
		}
		return err
	}
	if err := d.CheckSecretFiles(r.Spec.SecretFiles, "job"); err != nil {
		return refuse(fmt.Errorf("the password was changed: %w", domain.ErrSecretsMissing))
	}
	on := networkOf(d, e)
	host, err := w.host(ctx, d, on)
	if err != nil {
		return err
	}
	files := make([]domain.ResolvedFile, 0, len(r.Spec.SecretFiles))
	defer func() {
		for _, f := range files {
			f.Content.Wipe()
		}
	}()
	for _, f := range r.Spec.SecretFiles {
		content, err := w.resolve(ctx, e, f.Secret())
		if err != nil {
			return fmt.Errorf("secret file %s: %w", f.Filename, err)
		}
		files = append(files, domain.ResolvedFile{SecretFile: f, Content: content})
	}
	subject := domain.SubjectAdHocJob
	if r.Purpose == domain.JobMigration {
		subject = domain.SubjectJob
	}
	image, err := w.pin(ctx, e, domain.Pin{Subject: subject, Name: r.Spec.Name, Image: r.Spec.Image}, domain.ImageRef{})
	if err != nil {
		return err
	}
	if r, err = w.store.BeginJob(ctx, r); err != nil {
		return err
	}
	if err := w.jobs.Start(ctx, r, domain.JobStart{Image: image, Network: on, Files: files,
		Env: domain.Addresses{Database: &d, DatabaseHost: host}.Env()}); err != nil {
		if errors.Is(err, domain.ErrOutcomeUnknown) {
			return errors.Join(err, w.unknown(ctx, r))
		}
		return fmt.Errorf("start: %w", err) // the next pass looks what became of it
	}
	return nil
}

// followJob ends the task of an ad hoc job with the job.
func (w *Worker) followJob(ctx context.Context, t domain.Task) error {
	r, err := w.store.JobRun(ctx, t.JobRunID)
	if err != nil {
		return err
	}
	switch r.State {
	case domain.JobSucceeded:
		return w.store.EndTask(ctx, t.ID, domain.TaskSucceeded, "")
	case domain.JobFailed:
		return w.store.EndTask(ctx, t.ID, domain.TaskFailed, r.Code)
	case domain.JobUnknown:
		if t.Code != domain.FailureOutcomeUnknown {
			return w.store.BlockTask(ctx, t.ID, domain.FailureOutcomeUnknown)
		}
	case domain.JobRunning:
		if t.Code != "" {
			return w.store.BlockTask(ctx, t.ID, "")
		}
	}
	return nil
}

// Migration is the pre-switch job of a rollout.
type Migration struct {
	Kind           domain.OperationKind
	InstallationID domain.InstallationID
	Generation     int64 // of the rollout
	Binding        domain.MigrationBinding
	Compatibility  domain.Compatibility
	Job            domain.JobSpec
}

// StepMigration says what a rollout may do next, and records the migration the
// first time. Traffic may move only if it returns domain.MigrationSwitch. It can
// be called as often as wanted, also after a restart: for one binding there is
// one run.
func (w *Worker) StepMigration(ctx context.Context, m Migration) (domain.MigrationAction, error) {
	if m.Kind != domain.OperationDeploy && m.Kind != domain.OperationRollout {
		return domain.DecideMigration(m.Kind, nil, nil)
	}
	const field = "release.pre_switch_job"
	if err := errors.Join(m.Compatibility.CheckAutomatic(), m.Binding.Validate(), m.Job.Validate(field)); err != nil {
		return domain.MigrationFail, err
	}
	d, err := w.store.Database(ctx, m.InstallationID)
	if err != nil {
		return domain.MigrationBlock, err
	}
	var recorded *domain.JobRun
	r, err := w.store.Migration(ctx, m.Binding)
	switch {
	case err == nil:
		recorded = &r
	case !errors.Is(err, domain.ErrNotFound):
		return domain.MigrationBlock, err
	}
	i, err := w.store.Installation(ctx, m.InstallationID)
	if err != nil {
		return domain.MigrationBlock, err
	}
	_, approval := approved(ctx, w.store, i, domain.JobMigration, d.Network, m.Job, field)
	action, err := domain.DecideMigration(m.Kind, recorded, approval)
	if action != domain.MigrationRun {
		return action, err
	}
	if recorded == nil {
		if r, err = w.store.RecordMigration(ctx, domain.JobRun{InstallationID: m.InstallationID, Migration: m.Binding, Spec: m.Job, Generation: m.Generation}); err != nil {
			return domain.MigrationBlock, err
		}
	}
	if err := w.startJob(ctx, r, true); err != nil {
		return domain.MigrationBlock, err
	}
	return domain.MigrationWait, nil
}
