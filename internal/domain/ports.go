// SPDX-License-Identifier: Apache-2.0

package domain

import "context"

// Pinger checks that a dependency answers.
type Pinger interface {
	Ping(ctx context.Context) error
}

// TokenVerifier tells who sent a bearer token. It fails with ErrUnauthenticated,
// or with ErrUnavailable if that can't be determined now.
type TokenVerifier interface {
	Verify(token string) (Principal, error)
}

// Authority says what a principal may do.
type Authority interface {
	// Permissions returns those on the project, and with an installation of that
	// project also those on it.
	Permissions(ctx context.Context, who Principal, project string, id InstallationID) ([]Permission, error)
	// MayUseSecret reports whether who may give the secret to an installation.
	MayUseSecret(ctx context.Context, who Principal, ref string) (bool, error)
}

// EnrollmentReader reads what operators allow.
type EnrollmentReader interface {
	Enrollment(ctx context.Context, id string) (Enrollment, error)
	// OpenEnrollment returns the one for a project and slug that a new installation
	// would get.
	OpenEnrollment(ctx context.Context, project, slug string) (Enrollment, error)
}

// SettingsReader reads the settings. It fails with ErrUnavailable if there are none.
type SettingsReader interface {
	Settings(ctx context.Context) (Settings, error)
}

// InstallationStore keeps what was asked for.
type InstallationStore interface {
	// Submit records a change: its operation, generation, revision and idempotency
	// key, all or none. It looks for the key first, then checks the generation, and
	// only then the rest.
	Submit(ctx context.Context, c Change) (Operation, error)
	// Replay returns the operation that c made before, and ErrNotFound if its key
	// is new. It fails with ErrIdempotencyMismatch if that was another request.
	Replay(ctx context.Context, c Change) (Operation, error)
	InstallationReader
	Operation(ctx context.Context, id OperationID) (Operation, error)
}

// InstallationReader reads installations and what belongs to them.
type InstallationReader interface {
	Installation(ctx context.Context, id InstallationID) (Installation, error)
	Revision(ctx context.Context, id RevisionID) (Revision, error)
	// OpenOperation returns the operation that hasn't ended, or ErrNotFound.
	OpenOperation(ctx context.Context, id InstallationID) (Operation, error)
	Units(ctx context.Context, id InstallationID) ([]Unit, error)
	Pins(ctx context.Context, id InstallationID) ([]Pin, error)
}

// OperationQueue is what the reconciler works through.
type OperationQueue interface {
	// OpenOperations returns up to limit operations that haven't ended, those that
	// were left alone longest first.
	OpenOperations(ctx context.Context, limit int) ([]Operation, error)
	// CompleteOperation records what was reached. It fails with ErrStale, and
	// changes nothing, if the operation has ended or reached is not what it asked
	// for.
	CompleteOperation(ctx context.Context, id OperationID, reached Observation) error
	// DeferOperation puts an open operation last. A failure blocks it and counts as
	// an attempt; without one it goes on running.
	DeferOperation(ctx context.Context, id OperationID, why FailureCode) error
	// FailOperation ends it. What ran before stays the active revision.
	FailOperation(ctx context.Context, id OperationID, why FailureCode) error
}

// Runtime runs installations.
type Runtime interface {
	// Apply brings the installation to op's generation. It looks at what is there
	// first, so repeating it after it was cut off makes nothing twice. It fails with
	// ErrStale if the operation has ended, and with ErrNotReady if it has to be
	// called again.
	Apply(ctx context.Context, op Operation) (Observation, error)
	// Maintain looks after an installation without an open operation: it removes
	// what is left over, and gives units back the secrets they have lost.
	Maintain(ctx context.Context, id InstallationID) error
}

// RuntimeStore keeps what the runtime made.
type RuntimeStore interface {
	InstallationReader
	EnrollmentReader
	SettingsReader
	// CheckOpen fails with ErrStale if the operation has ended.
	CheckOpen(ctx context.Context, id OperationID) error
	// AddUnit records a unit, unless it is there, for an operation that must be
	// open. It returns the recorded one.
	AddUnit(ctx context.Context, op OperationID, u Unit) (Unit, error)
	// SaveUnit records what was found out about a unit.
	SaveUnit(ctx context.Context, u Unit) error
	RemoveUnit(ctx context.Context, u Unit) error
	SavePin(ctx context.Context, p Pin) error
	RemovePin(ctx context.Context, p Pin) error
}

// InstallationLister finds what to maintain.
type InstallationLister interface {
	// SettledInstallations returns up to limit installations without an open
	// operation whose ID is above after, by ID.
	SettledInstallations(ctx context.Context, after InstallationID, limit int) ([]InstallationID, error)
}

// Registry is Factory. It reads with the enrollment's pull credential, and changes
// pins only with its pin credential and below its prefix. A credential that lacks
// registry:pin is ErrPermissionDenied: there is no other way to pin.
type Registry interface {
	// PullRef returns how to pull the image by its digest.
	PullRef(ctx context.Context, e Enrollment, image ImageRef) (string, error)
	// EnsurePin creates or moves the pin and returns its revision.
	EnsurePin(ctx context.Context, e Enrollment, p Pin) (int64, error)
	// RemovePin deletes the pin, if it is there.
	RemovePin(ctx context.Context, e Enrollment, p Pin) error
}

// Compute is Nexus.
type Compute interface {
	// EnsureNetwork returns the network, and makes it if needed. One of that name
	// that isn't as isolated or has another block is ErrConflict.
	EnsureNetwork(ctx context.Context, n Network) (Network, error)
	// Create makes the workload once per key, without starting it.
	Create(ctx context.Context, w Workload) (Resource, error)
	// Find returns the resource with a name if it belongs to the unit, and
	// ErrNotFound if there is none.
	Find(ctx context.Context, u Unit) (Resource, error)
	// Start starts it with these secret files and no others.
	Start(ctx context.Context, id string, files []ResolvedFile) error
	Stop(ctx context.Context, id string, graceSec int32) error
	Delete(ctx context.Context, id string) error
}

// SecretResolver returns the content of an immutable secret version. It fails with
// ErrSecretsMissing if there is none.
type SecretResolver interface {
	ResolveSecret(ctx context.Context, ref, version string) (Secret, error)
}

// CredentialSource returns Starport's own credentials by name.
type CredentialSource interface {
	Credential(ctx context.Context, name string) (Secret, error)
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
