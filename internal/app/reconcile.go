// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/Work-Fort/Starport/internal/domain"
)

const batch = 100

// Reconciler brings the runtime to the state that the queue asks for. It keeps
// nothing that matters in memory: after a restart the queue says what is left to
// do.
type Reconciler struct {
	queue   domain.OperationQueue
	lister  domain.InstallationLister
	runtime domain.Runtime
}

// NewReconciler returns a Reconciler of queue and lister against runtime.
func NewReconciler(queue domain.OperationQueue, lister domain.InstallationLister, runtime domain.Runtime) *Reconciler {
	return &Reconciler{queue: queue, lister: lister, runtime: runtime}
}

// Run passes now and then every interval, until ctx ends.
func (r *Reconciler) Run(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := errors.Join(r.Pass(ctx), r.Maintain(ctx)); err != nil && ctx.Err() == nil {
			slog.Warn("reconcile", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Pass tries every open operation once, up to a batch. One that fails doesn't
// hold up the others.
func (r *Reconciler) Pass(ctx context.Context) error {
	ops, err := r.queue.OpenOperations(ctx, batch)
	if err != nil {
		return fmt.Errorf("open operations: %w", err)
	}
	var errs []error
	for _, op := range ops {
		err := r.reconcile(ctx, op)
		if ctx.Err() != nil {
			// Being stopped is no failure of the operation.
			return errors.Join(append(errs, ctx.Err())...)
		}
		if err == nil || errors.Is(err, domain.ErrStale) {
			continue // a newer operation has taken over
		}
		var record error
		switch code, final := judge(op, err); {
		case errors.Is(err, domain.ErrNotReady):
			record = r.queue.DeferOperation(ctx, op.ID, "")
		case final:
			errs = append(errs, fmt.Errorf("operation %s failed: %w", op.ID, err))
			var about *domain.FieldError
			field := ""
			if errors.As(err, &about) {
				field = about.Field
			}
			record = r.queue.FailOperation(ctx, op.ID, code, field)
		default:
			errs = append(errs, fmt.Errorf("operation %s: %w", op.ID, err))
			record = r.queue.DeferOperation(ctx, op.ID, code)
		}
		if record != nil && !errors.Is(record, domain.ErrStale) {
			errs = append(errs, fmt.Errorf("operation %s: record the attempt: %w", op.ID, record))
		}
	}
	return errors.Join(errs...)
}

// judge says why an operation can't go on, and whether trying again is pointless.
// A stop is always tried again: what runs must not be forgotten. So is a rotation,
// since the password was changed already.
func judge(op domain.Operation, err error) (code domain.FailureCode, final bool) {
	switch {
	case errors.Is(err, domain.ErrOutcomeUnknown):
		return domain.FailureOutcomeUnknown, false
	case errors.Is(err, domain.ErrSingleWriter):
		return domain.FailureSingleWriter, false
	case errors.Is(err, domain.ErrUnavailable), errors.Is(err, domain.ErrNodeExposed):
		return domain.FailureUnavailable, false
	case errors.Is(err, domain.ErrSecretsMissing):
		return domain.FailureSecretsMissing, false
	case errors.Is(err, domain.ErrInstallsPaused):
		code = domain.FailurePaused
	case errors.Is(err, domain.ErrPermissionDenied):
		code = domain.FailureDenied
	case errors.Is(err, domain.ErrStartupTimeout), errors.Is(err, domain.ErrUpstreamIdentity):
		code = domain.FailureNotReady
	case errors.Is(err, domain.ErrRouteMismatch):
		code = domain.FailureRoute
	case errors.Is(err, domain.ErrJobFailed):
		code = domain.FailureJob
	case errors.Is(err, domain.ErrNotAutomatic):
		code = domain.FailureNotAutomatic
	case errors.Is(err, domain.ErrInvalid), errors.Is(err, domain.ErrNotFound):
		code = domain.FailureInvalid
	case errors.Is(err, domain.ErrConflict):
		code = domain.FailureInternal
	default:
		return domain.FailureInternal, false
	}
	return code, op.Desired == domain.DesiredRunning && op.Kind != domain.OperationRotate
}

func (r *Reconciler) reconcile(ctx context.Context, op domain.Operation) error {
	seen, err := r.runtime.Apply(ctx, op)
	if err != nil {
		return fmt.Errorf("apply: %w", err)
	}
	if seen.Generation != op.Generation || seen.State != op.Desired {
		return fmt.Errorf("the runtime is at generation %d, %q", seen.Generation, seen.State)
	}
	return r.queue.CompleteOperation(ctx, op.ID, seen)
}

// Maintain looks after every installation without an open operation.
func (r *Reconciler) Maintain(ctx context.Context) error {
	var errs []error
	for after := domain.InstallationID(""); ; {
		ids, err := r.lister.SettledInstallations(ctx, after, batch)
		if err != nil {
			return errors.Join(append(errs, fmt.Errorf("settled installations: %w", err))...)
		}
		for _, id := range ids {
			if err := r.runtime.Maintain(ctx, id); err != nil {
				errs = append(errs, fmt.Errorf("installation %s: %w", id, err))
			}
			if ctx.Err() != nil {
				return errors.Join(append(errs, ctx.Err())...)
			}
		}
		if len(ids) < batch {
			return errors.Join(errs...)
		}
		after = ids[len(ids)-1]
	}
}
