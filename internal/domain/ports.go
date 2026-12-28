// SPDX-License-Identifier: Apache-2.0

package domain

import "context"

// Pinger checks that a dependency answers.
type Pinger interface {
	Ping(ctx context.Context) error
}

// InstallationStore keeps what was asked for. Each change also records the
// operation that will bring it about, in the same transaction.
type InstallationStore interface {
	CreateInstallation(ctx context.Context, n NewInstallation) (Installation, Operation, error)
	Installation(ctx context.Context, id InstallationID) (Installation, error)
	// SetDesired moves the installation from generation expected to the next one
	// and supersedes the pending operation. It fails with ErrStale if the
	// installation is at another generation.
	SetDesired(ctx context.Context, id InstallationID, expected int64, desired DesiredState) (Operation, error)
}

// OperationQueue is what the reconciler works through.
type OperationQueue interface {
	// PendingOperations returns up to limit operations, those that were left
	// alone longest first.
	PendingOperations(ctx context.Context, limit int) ([]Operation, error)
	// CompleteOperation records what was reached. It fails with ErrStale, and
	// changes nothing, if the operation is no longer pending or reached is not
	// what it asked for.
	CompleteOperation(ctx context.Context, id OperationID, reached Observation) error
	// RetryOperation counts a failed attempt and puts the operation last.
	RetryOperation(ctx context.Context, id OperationID) error
}

// Runtime runs installations. It keys them by InstallationID, so that work
// which was cut off before its result was recorded can be found again.
type Runtime interface {
	// Observe returns the zero Observation if there is nothing yet.
	Observe(ctx context.Context, id InstallationID) (Observation, error)
	// Apply brings the installation to op's generation. Repeating it is
	// harmless. It fails with ErrStale if a newer generation was applied.
	Apply(ctx context.Context, op Operation) (Observation, error)
}
