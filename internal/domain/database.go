// SPDX-License-Identifier: Apache-2.0

package domain

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// roleSyntax needs no quoting in SQL or in a shell.
var roleSyntax = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)

// engineVersions are the major versions that a release can ask for. 17 has no new
// images, but databases that have it keep running.
var engineVersions = []string{"17", "18", "19"}

// DatabaseID is the immutable ID of a managed database. It outlives revisions,
// restores and the installation.
type DatabaseID string

// BackupID is the immutable ID of a backup.
type BackupID string

// RetentionPolicy says what an uninstall does with the database.
type RetentionPolicy string

// RetentionRetain is the only policy: nothing in Starport deletes a database.
const RetentionRetain RetentionPolicy = "retain"

// DatabasePort is where PostgreSQL listens if nothing else is asked for.
const DatabasePort = 5432

// DatabaseSpec is the private PostgreSQL database that a release needs.
type DatabaseSpec struct {
	EngineVersion string          `json:"engine_version"`
	Image         ImageRef        `json:"image"`
	StorageGiB    int32           `json:"storage_gib"`
	Resources     Resources       `json:"resources"`
	Port          int32           `json:"port"`
	Role          string          `json:"role"`
	Credential    SecretVersion   `json:"credential"`
	Retention     RetentionPolicy `json:"retention"`
	Backup        BackupPolicy    `json:"backup_policy,omitzero"`
}

// readyPort is where the VM of a database says that it is ready.
const readyPort = 15432

// ReadyPort returns a port that PostgreSQL doesn't have.
func (d DatabaseSpec) ReadyPort() int32 {
	if d.Port == readyPort {
		return readyPort + 1
	}
	return readyPort
}

// BackupPolicy says when Starport makes a backup by itself. The zero value
// means never.
type BackupPolicy struct {
	IntervalHours int32 `json:"interval_hours"`
	KeepCount     int32 `json:"keep_count"`
}

// Due reports whether the policy wants a backup now. last is when the last one was
// made, or else when the database was.
func (p BackupPolicy) Due(last, now time.Time) bool {
	return p.IntervalHours > 0 && !now.Before(last.Add(time.Duration(p.IntervalHours)*time.Hour))
}

func (d DatabaseSpec) withDefaults() DatabaseSpec {
	if d.Port == 0 {
		d.Port = DatabasePort
	}
	if d.Retention == "" {
		d.Retention = RetentionRetain
	}
	return d
}

// Normalize fills in the defaults and refuses what can't be. A missing retention
// policy is RetentionRetain, and there is no other.
func (d DatabaseSpec) Normalize() (DatabaseSpec, error) {
	const field = "release.database"
	d = d.withDefaults()
	if err := d.Image.Check(field + ".image"); err != nil {
		return d, err
	}
	if err := d.Resources.check(field + ".resources"); err != nil {
		return d, err
	}
	for _, c := range []struct {
		field string
		ok    bool
	}{
		{"engine_version", slices.Contains(engineVersions, d.EngineVersion)},
		{"storage_gib", d.StorageGiB > 0},
		{"private_port", d.Port > 0 && d.Port <= 65535},
		{"role_name", roleSyntax.MatchString(d.Role) && d.Role != "postgres" && !strings.HasPrefix(d.Role, "pg_")},
		{"credential_ref_id", opaqueRE.MatchString(d.Credential.Ref)},
		{"credential_version", opaqueRE.MatchString(d.Credential.Version) && d.Credential.Version != "latest"},
		{"retention_policy", d.Retention == RetentionRetain},
		{"backup_policy", d.Backup == BackupPolicy{} || d.Backup.IntervalHours > 0 && d.Backup.KeepCount > 0},
	} {
		if !c.ok {
			return d, invalid(field+"."+c.field, "missing or not allowed")
		}
	}
	return d, nil
}

// DatabaseState is what a managed database does now.
type DatabaseState string

// The states of a database. The data is there in all but DatabaseProvisioning.
const (
	DatabaseProvisioning DatabaseState = "provisioning"
	DatabaseRunning      DatabaseState = "running"
	DatabaseStopped      DatabaseState = "stopped"
	DatabaseRetained     DatabaseState = "retained"
)

// Database is the managed database of an installation.
//
// Epoch counts its instances. An instance may only start after its epoch was
// claimed as the writer of Drive, and a claim is only given up once it is
// certain that the instance can't write any more. So there is never a second
// writer, whatever is lost in between.
type Database struct {
	ID             DatabaseID
	InstallationID InstallationID
	ProjectID      string
	State          DatabaseState
	Spec           DatabaseSpec // its credential is the one the SQL role has
	// Network is the private network of the installation. Quarantine is another
	// one that nothing else is on, where a restored database is made ready.
	Network       string
	Quarantine    string
	PreviousImage ImageRef
	Drive         string // empty until there is one
	Epoch         int64
	Writer        int64 // the epoch that may write to Drive; 0 for none
	Ready         int64 // the last epoch that had its credential set
	// Pending is the credential version that a rotation is setting. Once it is
	// there, the way is only forward.
	Pending        string
	Retired        []string // versions that never come back
	RetainedDrives []string // what restores replaced; never attached again
	LastBackupAt   time.Time
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// Credential is the version that the next instance sets.
func (d Database) Credential() SecretVersion {
	c := d.Spec.Credential
	if d.Pending != "" {
		c.Version = d.Pending
	}
	return c
}

// CheckRelease refuses a release that isn't for this database as it is: only a
// rotation changes the credential, and only a person the major version.
func (d Database) CheckRelease(next DatabaseSpec) error {
	const field = "release.database."
	switch {
	case next.EngineVersion != d.Spec.EngineVersion:
		return &FieldError{Field: field + "engine_version", Problem: "a major upgrade needs a person", Kind: ErrNotAutomatic}
	case next.Role != d.Spec.Role:
		return invalid(field+"role_name", "the database has another role")
	case next.Credential.Ref != d.Spec.Credential.Ref:
		return invalid(field+"credential_ref_id", "the database has another credential")
	case next.Credential.Version != d.Spec.Credential.Version:
		return invalid(field+"credential_version", "only a rotation changes it")
	case next.StorageGiB != d.Spec.StorageGiB: // v0.1 can't resize a drive
		return invalid(field+"storage_gib", "the size of a drive can't change yet")
	}
	return nil
}

// CheckSecretFiles refuses files of a component or job called field with another version of the database's
// password than the SQL role has.
func (d Database) CheckSecretFiles(files []SecretFile, field string) error {
	for i, f := range files {
		if f.Ref == d.Spec.Credential.Ref && f.Version != d.Spec.Credential.Version {
			return invalid(fmt.Sprintf("%s.secret_files[%d].version", field, i), "the database has another version of its password")
		}
	}
	return nil
}

// CheckRollback refuses a revision that knows another credential. target is
// nil if it had no database.
func (d Database) CheckRollback(target *DatabaseSpec, files []SecretFile) error {
	if target != nil && (target.Role != d.Spec.Role || target.Credential != d.Spec.Credential) ||
		d.CheckSecretFiles(files, "") != nil {
		return ErrRollbackBlocked
	}
	return nil
}

// CheckRotation refuses a version that the database has or had.
func (d Database) CheckRotation(version string) error {
	if version == "" || version == "latest" || version == d.Spec.Credential.Version || version == d.Pending || slices.Contains(d.Retired, version) {
		return invalid("credential_version", "want an exact version that the database never had")
	}
	return nil
}

// NewDatabase asks for the database of an installation.
type NewDatabase struct {
	InstallationID InstallationID
	Network        string
	Quarantine     string
	Spec           DatabaseSpec
}

// Backup is one backup of a database.
type Backup struct {
	ID             BackupID
	DatabaseID     DatabaseID
	InstallationID InstallationID
	ProjectID      string
	State          BackupState
	EngineVersion  string
	Drive          string // what it was made of
	Snapshot       string // the runtime's own ID
	SizeBytes      int64
	OperationID    OperationID
	RevisionID     RevisionID // that was active
	SchemaVersion  string     // of that revision
	Scheduled      bool       // made by the backup policy
	CreatedAt      time.Time
	CompletedAt    time.Time
}

// BackupState is how far a backup is.
type BackupState string

// The states of a backup. Only a completed one can be restored.
const (
	BackupRunning   BackupState = "running"
	BackupCompleted BackupState = "completed"
	BackupFailed    BackupState = "failed"
)

// Task is an operation on a database, or an ad hoc job. A backup and a job name
// the generation they were asked for and leave it; the others raise it.
type Task struct {
	ID             OperationID
	InstallationID InstallationID
	ProjectID      string
	Kind           OperationKind
	Generation     int64
	State          TaskState
	Code           FailureCode // with TaskBlocked and TaskFailed
	BackupID       BackupID    // what OperationBackup makes and OperationRestore reads
	JobRunID       JobRunID    // of OperationJob
	// Version is the credential version that OperationRotate sets.
	Version string
	// Target is the name of the fresh drive of OperationRestore, Drive the drive
	// itself, and Prepared says that it was checked and that nothing has it.
	Target         string
	Drive          string
	Prepared       bool
	IdempotencyKey string
	CreatedBy      Principal
	CreatedAt      time.Time
	UpdatedAt      time.Time
	FinishedAt     time.Time
}

// Operation returns a task that has no operation of its own as one.
func (t Task) Operation() Operation {
	status := map[TaskState]OperationStatus{TaskPending: OperationRunning, TaskBlocked: OperationBlocked,
		TaskSucceeded: OperationSucceeded, TaskFailed: OperationFailed}[t.State]
	return Operation{ID: t.ID, ProjectID: t.ProjectID, InstallationID: t.InstallationID, Kind: t.Kind, Generation: t.Generation,
		IdempotencyKey: t.IdempotencyKey, Status: status, Failure: t.Code, BackupID: t.BackupID, JobRunID: t.JobRunID,
		CreatedAt: t.CreatedAt, UpdatedAt: t.UpdatedAt, CreatedBy: t.CreatedBy}
}

// TaskState is how far a task is.
type TaskState string

// The states of a task. A blocked one goes on by itself.
const (
	TaskPending   TaskState = "pending"
	TaskBlocked   TaskState = "blocked"
	TaskSucceeded TaskState = "succeeded"
	TaskFailed    TaskState = "failed"
)

// NewTask asks for a task. Repeating it with the same IdempotencyKey by the same
// caller, for the same kind and installation, returns what the first one made.
type NewTask struct {
	InstallationID InstallationID
	Kind           OperationKind
	Expected       int64 // the generation it is based on
	IdempotencyKey string
	CreatedBy      Principal

	BackupID   BackupID   // OperationRestore
	Target     string     // OperationRestore
	StorageGiB int32      // OperationRestore; 0 for that of the present drive
	Version    string     // OperationRotate
	Purpose    JobPurpose // OperationJob
	Job        JobSpec    // OperationJob
	Scheduled  bool       `json:",omitempty"` // OperationBackup of the backup policy
}

// CheckKey refuses a request that can't be recognized when it is repeated.
func (n NewTask) CheckKey() error {
	if n.IdempotencyKey == "" || len(n.IdempotencyKey) > 128 {
		return invalid("idempotency_key", "want 1 to 128 characters")
	}
	if n.CreatedBy == "" {
		return invalid("caller", "is required")
	}
	return nil
}

// CheckExpected refuses a missing generation.
func (n NewTask) CheckExpected() error {
	if n.Expected <= 0 {
		return invalid("expected_generation", "is required")
	}
	return nil
}

// Validate refuses what is wrong whatever the state of the installation.
func (n NewTask) Validate() error {
	if err := n.CheckKey(); err != nil {
		return err
	}
	if err := n.CheckExpected(); err != nil {
		return err
	}
	switch n.Kind {
	case OperationBackup:
	case OperationRestore:
		if n.BackupID == "" {
			return invalid("backup_id", "is required")
		}
		if !nameRE.MatchString(n.Target) {
			return invalid("target_name", wantName)
		}
		if n.StorageGiB < 0 {
			return invalid("target_storage_gib", "want 0 or more")
		}
	case OperationRotate:
		if n.Version == "" || n.Version == "latest" {
			return invalid("credential_version", "want an exact version that the database never had")
		}
	case OperationJob:
		if !n.Purpose.AdHoc() {
			return invalid("purpose", "want a purpose of an ad hoc job")
		}
		return n.Job.Validate("job")
	default:
		return invalid("kind", "unknown")
	}
	return nil
}
