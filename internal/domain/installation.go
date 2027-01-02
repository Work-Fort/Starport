// SPDX-License-Identifier: Apache-2.0

package domain

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// InstallationID is the immutable ID of an installation.
type InstallationID string

// OperationID is the immutable ID of an operation.
type OperationID string

// RevisionID is the immutable ID of a revision.
type RevisionID string

// DesiredState is what an installation should be doing.
type DesiredState string

// The desired states. Stopping keeps the installation's data.
const (
	DesiredRunning DesiredState = "running"
	DesiredStopped DesiredState = "stopped"
)

// Installation is one application installed in a project.
type Installation struct {
	ID          InstallationID
	ProjectID   string
	Slug        string // unique in the project until it is uninstalled
	DisplayName string
	// EnrollmentID is what the operator allows the installation. It is bound when
	// the installation is created and never changes.
	EnrollmentID string
	Desired      DesiredState
	// Generation counts the changes of the desired state, from 1.
	Generation int64
	// ActiveRevision is the last revision that was reached, also while stopped.
	ActiveRevision RevisionID
	// Observed is the last state that was reached. It is behind while its
	// Generation is lower than the installation's, also after a failed rollout.
	Observed Observation
	// UninstallRequested never becomes false again. UninstalledAt is zero until
	// that is done.
	UninstallRequested bool
	UninstalledAt      time.Time

	CreatedAt time.Time
	UpdatedAt time.Time
	CreatedBy Principal
	UpdatedBy Principal
}

// Observation is what was reached for an installation. The zero value means that
// nothing was yet.
type Observation struct {
	ResourceID string // the runtime's own ID: the private network
	Generation int64  // the generation that was applied last
	State      DesiredState
}

// Wants reports whether the installation still wants a unit to run, so that its
// secrets may be resolved again. open says that an operation hasn't ended: what
// that one replaces isn't wanted any more.
func (i Installation) Wants(u Unit, open bool) bool {
	return !open && i.Desired == DesiredRunning && i.Observed.State == DesiredRunning &&
		u.Generation == i.Observed.Generation && u.Revision == i.ActiveRevision
}

// OperationKind is what an operation does.
type OperationKind string

// The kinds of operations.
const (
	OperationDeploy  OperationKind = "deploy"
	OperationRollout OperationKind = "rollout"
	OperationStop    OperationKind = "stop"
	OperationStart   OperationKind = "start"
	// OperationUninstall stops everything for good. The database is kept.
	OperationUninstall OperationKind = "uninstall"
	OperationRollback  OperationKind = "rollback"

	// These are the kinds of a Task. A restore or rotation also has an Operation,
	// which brings the components to the new generation after it.
	OperationBackup  OperationKind = "db_backup"
	OperationRestore OperationKind = "db_restore"
	OperationRotate  OperationKind = "db_rotate_credentials"
	OperationJob     OperationKind = "run_one_shot_job"
)

// OperationStatus says how far an operation is.
type OperationStatus string

// The operation statuses. The first three can change; the others are final.
const (
	OperationPending    OperationStatus = "pending"
	OperationRunning    OperationStatus = "running"
	OperationBlocked    OperationStatus = "blocked" // waits for what its Failure says
	OperationSucceeded  OperationStatus = "succeeded"
	OperationFailed     OperationStatus = "failed"
	OperationSuperseded OperationStatus = "superseded"
)

// Open reports whether the operation hasn't ended.
func (s OperationStatus) Open() bool {
	return s == OperationPending || s == OperationRunning || s == OperationBlocked
}

// FailureCode says why an operation is blocked or failed.
type FailureCode string

// The failure codes.
const (
	FailureDenied         FailureCode = "permission_denied"
	FailurePaused         FailureCode = "installs_paused"
	FailureUnavailable    FailureCode = "unavailable"
	FailureNotReady       FailureCode = "component_not_ready"
	FailureSecretsMissing FailureCode = "secrets_missing"
	FailureInvalid        FailureCode = "invalid"
	FailureInternal       FailureCode = "internal"
	FailureSingleWriter   FailureCode = "single_writer_conflict"
	FailureOutcomeUnknown FailureCode = "migration_outcome_unknown"
	FailureNotAutomatic   FailureCode = "migration_not_automatic"
	FailureJob            FailureCode = "job_failed"
	FailureRoute          FailureCode = "route_readback_mismatch"
)

// FailureOf returns the code for err. What it doesn't know is FailureInternal.
func FailureOf(err error) FailureCode {
	for _, c := range []struct {
		err  error
		code FailureCode
	}{
		{ErrInstallsPaused, FailurePaused}, // also an ErrPermissionDenied
		{ErrPermissionDenied, FailureDenied},
		{ErrSingleWriter, FailureSingleWriter},
		{ErrOutcomeUnknown, FailureOutcomeUnknown},
		{ErrSecretsMissing, FailureSecretsMissing},
		{ErrJobFailed, FailureJob},
		{ErrNotAutomatic, FailureNotAutomatic},
		{ErrUnavailable, FailureUnavailable},
		{ErrNodeExposed, FailureUnavailable},
		{ErrRouteMismatch, FailureRoute},
		{ErrStartupTimeout, FailureNotReady},
		{ErrUpstreamIdentity, FailureNotReady},
	} {
		if errors.Is(err, c.err) {
			return c.code
		}
	}
	return FailureInternal
}

// Operation is the durable intent to bring an installation to one generation.
type Operation struct {
	ID             OperationID
	ProjectID      string
	InstallationID InstallationID
	Kind           OperationKind
	Generation     int64
	Desired        DesiredState
	Revision       RevisionID // empty for a stop or uninstall
	IdempotencyKey string
	Status         OperationStatus
	Failure        FailureCode
	Attempts       int      // how many failed
	BackupID       BackupID // of a backup or restore
	JobRunID       JobRunID // of an ad hoc job
	// Imports are what to copy to Factory before anything else, and Imported says that
	// they are there and pinned.
	Imports  []ArtifactImport
	Imported bool
	// FailureField is what in the request Failure is about, if that is known.
	FailureField string
	CreatedAt    time.Time
	UpdatedAt    time.Time
	CreatedBy    Principal
}

// Principal is an authenticated caller: "user:<sub>" by a token of the main issuer,
// "oidc:<namespace>:<sub>" by one of an extra issuer, or "mtls:<name>" by a client
// certificate. A subject may have any characters, also colons, but what comes before it
// can't, so no two kinds or namespaces have a principal in common.
type Principal string

const (
	userPrefix = "user:"
	oidcPrefix = "oidc:"
	mtlsPrefix = "mtls:"
)

var namespaceRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// CheckNamespace refuses what can't be the namespace of an extra issuer.
func CheckNamespace(namespace string) error {
	if !namespaceRE.MatchString(namespace) {
		return fmt.Errorf("%w: a namespace has only a-z, 0-9 and '-', and doesn't begin with '-'", ErrInvalid)
	}
	return nil
}

// TokenPrincipal returns the principal of a token's subject. The namespace is that of
// an extra issuer, or empty for the main one.
func TokenPrincipal(namespace, subject string) (Principal, error) {
	if subject == "" {
		return "", fmt.Errorf("%w: a token needs a subject", ErrInvalid)
	}
	if namespace == "" {
		return Principal(userPrefix + subject), nil
	}
	if err := CheckNamespace(namespace); err != nil {
		return "", err
	}
	return Principal(oidcPrefix + namespace + ":" + subject), nil
}

// MTLSPrincipal returns the principal of a client certificate for name, which has
// to be one DNS label in lower case.
func MTLSPrincipal(name string) (Principal, error) {
	if !nameRE.MatchString(name) {
		return "", fmt.Errorf("%w: the name of a certificate is one DNS label in lower case", ErrInvalid)
	}
	return Principal(mtlsPrefix + name), nil
}

// grantable reports whether a caller can have this name.
func (p Principal) grantable() bool {
	if sub, ok := strings.CutPrefix(string(p), userPrefix); ok {
		return sub != ""
	}
	if name, ok := strings.CutPrefix(string(p), mtlsPrefix); ok {
		return nameRE.MatchString(name)
	}
	rest, ok := strings.CutPrefix(string(p), oidcPrefix)
	namespace, sub, _ := strings.Cut(rest, ":")
	return ok && CheckNamespace(namespace) == nil && sub != ""
}

// Change asks for a change of an installation. Whether the caller may do it was
// checked already.
type Change struct {
	Kind      OperationKind
	Caller    Principal
	ProjectID string
	// Installation is empty for a deploy, which has Slug, DisplayName and the
	// Enrollment instead.
	Installation InstallationID
	Slug         string
	DisplayName  string
	EnrollmentID string
	// Expected is the generation that the change is based on. A deploy has none.
	Expected int64
	Release  *Release         // with a deploy or rollout
	Imports  []ArtifactImport // with a deploy or rollout: what Factory doesn't have yet
	Revision RevisionID       // with a rollback: the one to go back to
	// Key makes the change happen once for the caller, kind and installation (or
	// project). Repeating it returns the operation that the first one made.
	Key string
}

// CheckKey refuses a change that can't be recognized when it is repeated.
func (c Change) CheckKey() error {
	if c.Key == "" || len(c.Key) > 128 {
		return invalid("idempotency_key", "want 1 to 128 characters")
	}
	return nil
}

// Check checks the rest of the request.
func (c Change) Check() error {
	switch c.Kind {
	case OperationDeploy:
		if !nameRE.MatchString(c.Slug) {
			return invalid("slug", wantName)
		}
		if c.DisplayName == "" || len(c.DisplayName) > 200 {
			return invalid("display_name", "want 1 to 200 characters")
		}
	case OperationRollback:
		if c.Revision == "" {
			return invalid("revision_id", "is required")
		}
	case OperationRollout, OperationStop, OperationStart, OperationUninstall:
	default:
		return fmt.Errorf("operation kind %q is %w", c.Kind, ErrInvalid)
	}
	if c.Kind == OperationDeploy || c.Kind == OperationRollout {
		if c.Release == nil {
			return invalid("release", "is required")
		}
		if err := c.Release.Check(); err != nil {
			return err
		}
		return checkImports(c.Imports, *c.Release)
	}
	return nil
}

// CheckExpected refuses a missing generation.
func (c Change) CheckExpected() error {
	if c.Kind != OperationDeploy && c.Expected < 1 {
		return invalid("expected_generation", "is required")
	}
	return nil
}
