// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"errors"
	"fmt"

	"github.com/Work-Fort/Starport/internal/domain"
)

const batch = 100

// Reconciler brings the runtime to the state that the queue asks for. It keeps
// nothing in memory: after a restart the queue says what is left to do.
type Reconciler struct {
	queue   domain.OperationQueue
	runtime domain.Runtime
}

// NewReconciler returns a Reconciler of queue against runtime.
func NewReconciler(queue domain.OperationQueue, runtime domain.Runtime) *Reconciler {
	return &Reconciler{queue: queue, runtime: runtime}
}

// Pass tries every pending operation once, up to a batch. An operation that
// fails stays pending and doesn't hold up the others.
func (r *Reconciler) Pass(ctx context.Context) error {
	ops, err := r.queue.PendingOperations(ctx, batch)
	if err != nil {
		return fmt.Errorf("pending operations: %w", err)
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
		errs = append(errs, fmt.Errorf("operation %s: %w", op.ID, err))
		if err := r.queue.RetryOperation(ctx, op.ID); err != nil && !errors.Is(err, domain.ErrStale) {
			errs = append(errs, fmt.Errorf("operation %s: record the attempt: %w", op.ID, err))
		}
	}
	return errors.Join(errs...)
}

func (r *Reconciler) reconcile(ctx context.Context, op domain.Operation) error {
	// The runtime may be there already, if we were stopped before recording it.
	seen, err := r.runtime.Observe(ctx, op.InstallationID)
	if err != nil {
		return fmt.Errorf("observe: %w", err)
	}
	if seen.Generation != op.Generation || seen.State != op.Desired {
		if seen, err = r.runtime.Apply(ctx, op); err != nil {
			return fmt.Errorf("apply: %w", err)
		}
		if seen.Generation != op.Generation || seen.State != op.Desired {
			return fmt.Errorf("the runtime is at generation %d, %q", seen.Generation, seen.State)
		}
	}
	return r.queue.CompleteOperation(ctx, op.ID, seen)
}
