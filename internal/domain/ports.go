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

// IngressStore keeps what operators approved, what Starport put behind it, and
// what was found there.
type IngressStore interface {
	// IngressSlot fails with ErrPermissionDenied if no such slot was approved for
	// the installation.
	IngressSlot(ctx context.Context, id InstallationID, name string) (IngressSlot, error)
	// IngressBinding returns what was recorded last, or ErrNotFound.
	IngressBinding(ctx context.Context, id InstallationID, slot string) (IngressBinding, error)
	// IngressTargets returns everything that the slot's endpoint may lead to, as
	// far as Starport did it. active is the one that was bound last, or nil.
	IngressTargets(ctx context.Context, id InstallationID, slot string) (targets []IngressTarget, active *IngressTarget, err error)
	// UnsettledWrite reports whether an endpoint write that is based on revision
	// may still happen.
	UnsettledWrite(ctx context.Context, id InstallationID, slot string, revision int64) (bool, error)
	// BeginEndpointWrite records that w is about to be sent, and target, which is
	// nil for a withdrawal. It fails with ErrStale if the installation is at another
	// generation. w.ID is ignored, and returned.
	BeginEndpointWrite(ctx context.Context, w EndpointWrite, target *IngressTarget) (string, error)
	// EndEndpointWrite forgets a write that was answered.
	EndEndpointWrite(ctx context.Context, id string) error
	// RecordBinding keeps b. If it is bound, to t, then t becomes the active target
	// and the others are forgotten. It fails with ErrStale, and changes nothing, if the
	// installation is at another generation, or if b is bound while a write may
	// still change the endpoint.
	RecordBinding(ctx context.Context, b IngressBinding, t IngressTarget) error
}

// SlotApprover sets up ingress slots. It is for operators, never for requests.
type SlotApprover interface {
	// ApproveIngressSlot adds a slot or replaces it. The route and the endpoint of
	// a slot that has been used can't change, since the old one may still serve.
	ApproveIngressSlot(ctx context.Context, s IngressSlot) error
}

// Gateway is Pylon. Starport reads the operator's route and can't change it.
type Gateway interface {
	// Route and Endpoint fail with ErrNotFound if there is none, or it is hidden,
	// and with ErrUnavailable if nothing is known.
	Route(ctx context.Context, id string) (Route, error)
	Endpoint(ctx context.Context, id string) (Endpoint, error)
	// PointEndpoint makes the endpoint that was read as e lead to an address, and
	// returns its new revision. If to is nil it leads nowhere. It fails with
	// ErrStaleRevision or ErrRefused if nothing was changed. After any other error
	// the change may have been made, or may still be.
	PointEndpoint(ctx context.Context, e Endpoint, to *Address) (int64, error)
}

// Nodes says how each node publishes ports.
type Nodes interface {
	// Publishing asks the node itself. It fails with ErrUnavailable if it gives no
	// answer.
	Publishing(ctx context.Context, node string) (NodePublishing, error)
}
