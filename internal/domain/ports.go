// SPDX-License-Identifier: Apache-2.0

package domain

import (
	"context"
	"io"
	"time"
)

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
	// Grants returns all permissions in a project by installation. Those on the
	// whole project are under "".
	Grants(ctx context.Context, who Principal, project string) (map[InstallationID][]Permission, error)
	// Projects returns what who may do in each project where who may read something,
	// by project ID.
	Projects(ctx context.Context, who Principal) ([]ProjectAccess, error)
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
	// only then the rest. It fails with ErrUninstalled once someone asked to uninstall
	// the installation, and with ErrInProgress while a Task of it hasn't ended.
	Submit(ctx context.Context, c Change) (Operation, error)
	// Replay returns the operation that c made before, and ErrNotFound if its key
	// is new. If that was another request it returns the operation of that one with
	// ErrIdempotencyMismatch.
	Replay(ctx context.Context, c Change) (Operation, error)
	InstallationReader
	// Operation also returns a Task without an operation of its own as one.
	Operation(ctx context.Context, id OperationID) (Operation, error)
	Database(ctx context.Context, id InstallationID) (Database, error)
	// OpenTask returns the task that hasn't ended, or ErrNotFound.
	OpenTask(ctx context.Context, id InstallationID) (Task, error)
	JobRun(ctx context.Context, id JobRunID) (JobRun, error)
	// Advisories returns what is kept of a catalog's feed: nothing if there never was one.
	Advisories(ctx context.Context, source string) (KnownAdvisories, error)
	Bindings(ctx context.Context, id InstallationID) ([]IngressBinding, error)
	Lists
}

// Lists returns pages of up to limit entries that come after a cursor. The zero
// Cursor is the start.
type Lists interface {
	// Installations are by slug. ids narrows them down if it isn't nil.
	Installations(ctx context.Context, project string, ids []InstallationID, uninstalled bool, after Cursor, limit int) ([]Installation, error)
	// The others start with the newest.
	Revisions(ctx context.Context, id InstallationID, after Cursor, limit int) ([]Revision, error)
	Operations(ctx context.Context, id InstallationID, after Cursor, limit int) ([]Operation, error)
	Backups(ctx context.Context, id InstallationID, after Cursor, limit int) ([]Backup, error)
	JobRuns(ctx context.Context, id InstallationID, after Cursor, limit int) ([]JobRun, error)
}

// Cursor is the place of an entry in a list.
type Cursor struct {
	Number int64  `json:"n,omitempty"`
	Text   string `json:"t,omitempty"`
}

// InstallationReader reads installations and what belongs to them.
type InstallationReader interface {
	Installation(ctx context.Context, id InstallationID) (Installation, error)
	Revision(ctx context.Context, id RevisionID) (Revision, error)
	// LatestRevision returns the newest revision of an installation, or ErrNotFound.
	LatestRevision(ctx context.Context, id InstallationID) (Revision, error)
	// OpenOperation returns the operation that hasn't ended, or ErrNotFound.
	OpenOperation(ctx context.Context, id InstallationID) (Operation, error)
	Units(ctx context.Context, id InstallationID) ([]Unit, error)
	Pins(ctx context.Context, id InstallationID) ([]Pin, error)
}

// OperationQueue is what the reconciler works through.
type OperationQueue interface {
	// OpenOperations returns up to limit operations that haven't ended, those that
	// were left alone longest first. One waits for the restore or rotation that
	// raised its generation.
	OpenOperations(ctx context.Context, limit int) ([]Operation, error)
	// CompleteOperation records what was reached. It fails with ErrStale, and
	// changes nothing, if the operation has ended or reached is not what it asked
	// for.
	CompleteOperation(ctx context.Context, id OperationID, reached Observation) error
	// DeferOperation puts an open operation last. A failure blocks it and counts as
	// an attempt; without one it goes on running.
	DeferOperation(ctx context.Context, id OperationID, why FailureCode) error
	// FailOperation ends it. What ran before stays the active revision. field is what in
	// the request it is about, or empty.
	FailOperation(ctx context.Context, id OperationID, why FailureCode, field string) error
}

// Runtime runs installations.
type Runtime interface {
	// Apply brings the installation to op's generation. It looks at what is there
	// first, so repeating it after it was cut off makes nothing twice. It fails with
	// ErrStale if the operation has ended, and with ErrNotReady if it has to be
	// called again.
	Apply(ctx context.Context, op Operation) (Observation, error)
	// Maintain looks after an installation without an open operation: it removes
	// what is left over, gives units back the secrets they have lost, starts those
	// that have stopped, and submits a start if one is gone.
	Maintain(ctx context.Context, id InstallationID) error
}

// RuntimeStore keeps what the runtime made.
type RuntimeStore interface {
	InstallationReader
	EnrollmentReader
	SettingsReader
	// Submit is that of InstallationStore, for a start that replaces lost units.
	Submit(ctx context.Context, c Change) (Operation, error)
	Database(ctx context.Context, id InstallationID) (Database, error)
	EnsureDatabase(ctx context.Context, n NewDatabase) (Database, error)
	SlotsInUse(ctx context.Context, id InstallationID) ([]string, error)
	// CheckOpen fails with ErrStale if the operation has ended.
	CheckOpen(ctx context.Context, id OperationID) error
	// MarkImported records that the imports of an open operation are done.
	MarkImported(ctx context.Context, id OperationID) error
	// AddUnit records a unit, unless it is there, for an operation that must be
	// open. It returns the recorded one.
	AddUnit(ctx context.Context, op OperationID, u Unit) (Unit, error)
	// SaveUnit records what was found out about a unit.
	SaveUnit(ctx context.Context, u Unit) error
	RemoveUnit(ctx context.Context, u Unit) error
	PinStore
}

// PinStore keeps what Starport pinned, or is about to.
type PinStore interface {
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

// CatalogApprovals says which catalogs the Fort approves: Pylon does.
type CatalogApprovals interface {
	// CatalogSources returns those approved now. It fails with ErrUnavailable if that
	// can't be determined.
	CatalogSources(ctx context.Context) ([]CatalogSource, error)
}

// Catalogs reads catalogs and the public objects that they deliver. It fails with
// ErrUnavailable if that may work later.
type Catalogs interface {
	// Release returns the published release of an app, or ErrNotFound.
	Release(ctx context.Context, from CatalogSource, entry string) (CatalogRelease, error)
	// Paused reports whether new installs of an app are paused right now. It fails with
	// ErrNotFound if the catalog doesn't have the app.
	Paused(ctx context.Context, from CatalogSource, entry string) (bool, error)
	// Fetch gets a manifest or, with blob, another object below base. What it returns has
	// exactly the size and digest of d. It fails with ErrNotFound if there is no such
	// object, and with ErrInvalid if it is a different one.
	Fetch(ctx context.Context, base string, d Descriptor, blob bool) (Fetched, error)
}

// AdvisoryFeeds reads what catalogs say about the security of all that they ever published.
// What is installed is never sent: everyone gets the same file.
type AdvisoryFeeds interface {
	// Advisories returns the whole feed, or nil if it is still the one with etag. A failure
	// never means that there are no advisories; ErrNotFound is that the catalog has no feed.
	Advisories(ctx context.Context, from CatalogSource, etag string) (*AdvisoryFeed, error)
}

// AdvisoryStore keeps advisories, and who was warned about them.
type AdvisoryStore interface {
	InstallationReader
	// KnownAdvisories is Advisories of InstallationStore, but without the ETag if it is that
	// of another address.
	KnownAdvisories(ctx context.Context, from CatalogSource) (KnownAdvisories, error)
	// SaveAdvisories records that the catalog was asked at a time, and its feed unless that
	// is nil. An advisory older than the one that is kept changes nothing, and none goes.
	// Those of a catalog that moved to another address are replaced.
	SaveAdvisories(ctx context.Context, from CatalogSource, feed *AdvisoryFeed, at time.Time) error
	// AddAlert records an alert, and reports whether it is new.
	AddAlert(ctx context.Context, a Alert) (bool, error)
	// PresentInstallations returns up to limit installations that weren't uninstalled, whose
	// ID is above after, by ID.
	PresentInstallations(ctx context.Context, after InstallationID, limit int) ([]Installation, error)
}

// Fetched is an object that was checked. Whoever has it must remove it.
type Fetched interface {
	Open() (io.ReadCloser, error)
	Remove() error
}

// ImageStore is Factory, for the images that Starport brings there with the enrollment's
// push credential. ErrPermissionDenied means that it may not write to the repository, or
// that there is none.
type ImageStore interface {
	// CheckWritable changes nothing.
	CheckWritable(ctx context.Context, e Enrollment, repository string) error
	// HasBlob reports whether the repository has it.
	HasBlob(ctx context.Context, e Enrollment, repository string, d Descriptor) (bool, error)
	// Manifest and Blob return a small object by its digest, or ErrNotFound.
	Manifest(ctx context.Context, e Enrollment, image ImageRef) ([]byte, error)
	Blob(ctx context.Context, e Enrollment, repository string, d Descriptor) ([]byte, error)
	PushBlob(ctx context.Context, e Enrollment, repository string, d Descriptor, content io.Reader) error
	// PushManifest pushes these very bytes, after all blobs.
	PushManifest(ctx context.Context, e Enrollment, image ImageRef, mediaType string, raw []byte) error
}

// Compute runs components: Nexus, or a local container engine.
type Compute interface {
	// EnsureNetwork returns the network, and makes it if needed. One of that name
	// that CheckNetwork would refuse is never taken.
	EnsureNetwork(ctx context.Context, n Network) (Network, error)
	// CheckNetwork fails with ErrPermissionDenied unless the network is exactly n,
	// closed to everything outside, and has no members but those of n.
	CheckNetwork(ctx context.Context, n Network) error
	// Create makes the workload once per key, without starting it.
	Create(ctx context.Context, w Workload) (Resource, error)
	// Find returns the resource with a name if it belongs to the unit, and
	// ErrNotFound if there is none.
	Find(ctx context.Context, u Unit) (Resource, error)
	// SetEnv sets these variables and keeps the others. The next start uses them.
	SetEnv(ctx context.Context, id string, env map[string]string) error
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
	// SlotsInUse returns the names of the slots whose endpoint may lead to the
	// installation, as far as Starport did it.
	SlotsInUse(ctx context.Context, id InstallationID) ([]string, error)
	// ReleaseIngress forgets targets, writes and binding of a slot. The endpoint was
	// read at revision and leads to none of them. It fails with ErrStale if the
	// installation is at another generation or a write may still change that.
	ReleaseIngress(ctx context.Context, id InstallationID, generation int64, slot string, revision int64) error
}

// SlotApprover sets up ingress slots. It is for operators, never for requests.
type SlotApprover interface {
	// ApproveIngressSlot adds a slot or replaces it. The route and the endpoint of
	// a slot that has been used can't change, since the old one may still serve.
	ApproveIngressSlot(ctx context.Context, s IngressSlot) error
}

// Gateway is Pylon. Starport reads the operator's route and can't change it.
type Gateway interface {
	// Routes returns the route as each Pylon that serves it knows it. If some of them
	// can't say, it returns those of the others with the error. It and Endpoint fail
	// with ErrNotFound if there is none, or it is hidden, and with ErrUnavailable if
	// nothing is known.
	Routes(ctx context.Context, id string) ([]Route, error)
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

// UninstallStore ends an uninstall. Submit records the wish, and it is never taken
// back.
type UninstallStore interface {
	// Uninstalling returns the installations that aren't uninstalled yet, though
	// everything of them has stopped.
	Uninstalling(ctx context.Context) ([]InstallationID, error)
	// FinishUninstall frees the slug of the installation. Its database stays.
	FinishUninstall(ctx context.Context, id InstallationID) error
}

// DatabaseStore keeps the managed databases, and who may write to their drives.
type DatabaseStore interface {
	// EnsureDatabase makes the database of an installation, or brings its image,
	// resources and port to what n says. The rest can't change.
	EnsureDatabase(ctx context.Context, n NewDatabase) (Database, error)
	Database(ctx context.Context, id InstallationID) (Database, error)
	// Databases returns all that aren't left behind by an uninstall.
	Databases(ctx context.Context) ([]Database, error)
	// SetDrive records the first drive.
	SetDrive(ctx context.Context, id DatabaseID, drive string) error
	// ClaimWriter lets the instance of epoch write to drive. It fails with
	// ErrSingleWriter while another one may, and with ErrStale if either isn't
	// the database's any more.
	ClaimWriter(ctx context.Context, id DatabaseID, epoch int64, drive string) error
	// ReleaseWriter says that the instance of epoch can't write any more. The
	// database goes on to a new epoch, and to state.
	ReleaseWriter(ctx context.Context, id DatabaseID, epoch int64, state DatabaseState) error
	// MarkReady says that epoch runs, with version as the password of the role. The
	// version before is retired for good.
	MarkReady(ctx context.Context, id DatabaseID, epoch int64, version string) error
}

// TaskStore keeps the tasks. CreateTask records the task, and what it raises or
// makes, in one transaction.
type TaskStore interface {
	CreateTask(ctx context.Context, n NewTask) (Task, error)
	Task(ctx context.Context, id OperationID) (Task, error)
	// OpenTasks returns the tasks that haven't ended, the oldest first.
	OpenTasks(ctx context.Context, limit int) ([]Task, error)
	// EndTask ends a task: with TaskSucceeded and no code, or with TaskFailed.
	EndTask(ctx context.Context, id OperationID, state TaskState, code FailureCode) error
	// BlockTask says what a task waits for. Without a code it doesn't any more.
	BlockTask(ctx context.Context, id OperationID, code FailureCode) error

	Backup(ctx context.Context, id BackupID) (Backup, error)
	// CompleteBackup ends a OperationBackup task and its backup with success.
	CompleteBackup(ctx context.Context, id OperationID, s Snapshot) error

	// SetTaskDrive records the fresh drive of a restore.
	SetTaskDrive(ctx context.Context, id OperationID, drive string) error
	// BeginPrepare raises the epoch of the instance that checks the fresh drive
	// from last. It fails with ErrStale if it isn't last.
	BeginPrepare(ctx context.Context, id OperationID, last int64) (int64, error)
	// Preparing returns the epoch of that instance, 0 if there was none.
	Preparing(ctx context.Context, id OperationID) (int64, error)
	// MarkPrepared says that the fresh drive was checked and nothing has it.
	MarkPrepared(ctx context.Context, id OperationID) error
	// SwitchDrive makes the prepared drive that of the database, and retains the
	// one before. It fails with ErrSingleWriter while anything may write to that.
	SwitchDrive(ctx context.Context, id OperationID) error
	// StageCredential has the next instance set the version of a rotation.
	StageCredential(ctx context.Context, id OperationID) error

	// Surplus marks the oldest completed backups of the policy beyond keep as failed,
	// and returns all whose snapshot has yet to be removed. ForgetBackup ends that.
	Surplus(ctx context.Context, id InstallationID, keep int) ([]Backup, error)
	ForgetBackup(ctx context.Context, id BackupID) error
}

// JobStore keeps the runs of jobs.
type JobStore interface {
	JobRun(ctx context.Context, id JobRunID) (JobRun, error)
	// OpenJobs returns the runs whose outcome isn't known.
	OpenJobs(ctx context.Context) ([]JobRun, error)
	// RecordMigration makes the run for r.Migration, or returns the one there is.
	RecordMigration(ctx context.Context, r JobRun) (JobRun, error)
	// Migration returns the run for exactly b, or ErrNotFound.
	Migration(ctx context.Context, b MigrationBinding) (JobRun, error)
	// BeginJob records that r is about to be told to start. It fails with ErrStale
	// if r isn't as it was read, so that only one can go on.
	BeginJob(ctx context.Context, r JobRun) (JobRun, error)
	// EndJob records the outcome, or that it is unknown. A known one is final.
	EndJob(ctx context.Context, id JobRunID, state JobState, exitCode *int32, code FailureCode) error
}

// Approvals is what operators have approved. ErrUnavailable means that it isn't
// known now.
type Approvals interface {
	JobApprovals(ctx context.Context, id InstallationID) ([]JobApproval, error)
}

// Drive describes a drive to make. Key is its identity: with the same Key there
// is never a second one.
type Drive struct {
	Key       string
	ProjectID string
	SizeGiB   int32
}

// Snapshot is a read-only copy of a drive. It outlives the drive.
type Snapshot struct {
	ID        string
	SizeBytes int64
}

// Instance is one running server for a database. It has one address, on Network,
// which another Epoch doesn't keep.
type Instance struct {
	Key       string
	Epoch     int64
	ProjectID string
	Network   Network
	Drive     string
	Image     string // "<host>/<repository>@sha256:<hex>"
	Spec      DatabaseSpec
	// Version is that of the password which the instance starts with. It may be newer
	// than the one of Spec.
	Version string
	// Verify is for a restored drive: the instance gives the role its password, reads
	// the whole database and ends. It never listens on the network.
	Verify bool
}

// DatabaseRuntime runs PostgreSQL. Repeating any of its calls is harmless.
type DatabaseRuntime interface {
	CreateDrive(ctx context.Context, d Drive) (string, error)
	// Running reports whether exactly this instance runs and answers.
	Running(ctx context.Context, i Instance) (bool, error)
	// Host returns where on its network exactly this instance is. It fails with
	// ErrUnavailable if there is none or it has no address.
	Host(ctx context.Context, i Instance) (string, error)
	// StartInstance starts i, which gives password to the SQL role before anything can
	// connect. The role is made if it isn't there, and never has more rights than an
	// app needs. It returns when i answers, or with Verify as soon as i was started.
	//
	// An instance of an earlier epoch is fenced first, so i has to be the recorded
	// writer. It fails with ErrSingleWriter if something else has the drive, with
	// ErrStale if i has ended or is gone, or if Key belongs to another epoch, and with
	// ErrInvalid if the runtime might start i again by itself.
	StartInstance(ctx context.Context, i Instance, password Secret) error
	// Check waits until i, which was started with Verify, has read what the database
	// holds. It fails with ErrUnhealthy unless i says that it could.
	Check(ctx context.Context, i Instance) error
	// Fence returns nil only if it is certain that nothing can write to the drive.
	// It removes the instance with this key and epoch, and nothing else.
	Fence(ctx context.Context, key string, epoch int64, drive string) error
	// Snapshot copies a drive as it is at one moment. name is its identity.
	Snapshot(ctx context.Context, drive, name string) (Snapshot, error)
	// DeleteSnapshot removes one, if it is there.
	DeleteSnapshot(ctx context.Context, id string) error
	// Restore makes a fresh drive of a snapshot of the drive source.
	Restore(ctx context.Context, snapshot, source string, d Drive) (string, error)
}

// JobRuntime runs jobs, by the ID of their run. They are never restarted.
type JobRuntime interface {
	Observe(ctx context.Context, id JobRunID) (JobObservation, error)
	// Start runs r. It fails with ErrOutcomeUnknown if there was one with this ID already and
	// it isn't known what it did. It never starts one that has started.
	Start(ctx context.Context, r JobRun, with JobStart) error
	Stop(ctx context.Context, id JobRunID) error
}
