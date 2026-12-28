// SPDX-License-Identifier: Apache-2.0

package domain

import (
	"errors"
	"fmt"
	"slices"
	"time"
)

// JobRunID is the immutable ID of a job run.
type JobRunID string

// JobPurpose says why a job runs.
type JobPurpose string

// The purposes. Only a rollout runs a migration.
const (
	JobMigration   JobPurpose = "pre_switch_migration"
	JobBootstrap   JobPurpose = "ad_hoc_bootstrap"
	JobMaintenance JobPurpose = "ad_hoc_maintenance"
)

func (p JobPurpose) known() bool {
	return p == JobMigration || p == JobBootstrap || p == JobMaintenance
}

// AdHoc reports whether a person may ask for a job with this purpose.
func (p JobPurpose) AdHoc() bool { return p == JobBootstrap || p == JobMaintenance }

const maxJobSeconds = 3600

// JobSpec is a container that runs once, with the entrypoint of its image, on
// the private network. It can't ask for a command, a port or a restart.
type JobSpec struct {
	Name           string            `json:"name"`
	Image          ImageRef          `json:"image"`
	Resources      Resources         `json:"resources"`
	Env            map[string]string `json:"env,omitempty"`
	SecretFiles    []SecretFile      `json:"secret_files,omitempty"`
	MaxDurationSec int32             `json:"max_duration_sec"`
}

// Validate refuses incomplete and unbounded jobs. field is what the request
// calls the job.
func (j JobSpec) Validate(field string) error {
	if !nameRE.MatchString(j.Name) {
		return invalid(field+".name", wantName)
	}
	if err := j.Image.Check(field + ".image"); err != nil {
		return err
	}
	if err := j.Resources.check(field + ".resources"); err != nil {
		return err
	}
	if err := checkEnv(j.Env, field+".env"); err != nil {
		return err
	}
	if j.MaxDurationSec < 1 || j.MaxDurationSec > maxJobSeconds {
		return invalid(field+".max_duration_sec", "want 1 to %d", maxJobSeconds)
	}
	return checkSecretFiles(j.SecretFiles, field)
}

// JobApproval is an operator's approval to run one image for one purpose, on one
// network and with some secrets at most.
type JobApproval struct {
	Purpose JobPurpose      `json:"purpose"`
	Image   ImageRef        `json:"image"`
	Network string          `json:"network"`
	Secrets []SecretVersion `json:"secrets,omitempty"`
}

// Validate refuses incomplete approvals.
func (a JobApproval) Validate() error {
	if !a.Purpose.known() {
		return invalid("purpose", "missing or unknown")
	}
	if err := a.Image.Check("image"); err != nil {
		return err
	}
	if a.Network == "" {
		return invalid("network", "is required")
	}
	for _, s := range a.Secrets {
		if s.Ref == "" || s.Version == "" {
			return invalid("secrets", "want a ref_id and a version")
		}
	}
	return nil
}

// ApproveJob checks that one approval covers all of the job. The error is
// ErrPermissionDenied and names the image, the secret file or, for the network, the
// job itself, which is called field in the request.
func ApproveJob(approvals []JobApproval, purpose JobPurpose, network string, spec JobSpec, field string) error {
	why := denied(field+".image", "it isn't approved for this purpose")
	closest := 0
	for _, a := range approvals {
		if a.Purpose != purpose || a.Image != spec.Image {
			continue
		}
		if a.Network != network || network == "" {
			if closest == 0 {
				closest, why = 1, denied(field, "its image isn't approved for this network")
			}
			continue
		}
		missing := slices.IndexFunc(spec.SecretFiles, func(f SecretFile) bool { return !slices.Contains(a.Secrets, f.Secret()) })
		if missing < 0 {
			return nil
		}
		closest, why = 2, denied(fmt.Sprintf("%s.secret_files[%d]", field, missing), "its image isn't approved for this secret version")
	}
	return why
}

// JobState is how far a job is.
type JobState string

// The states of a job. JobUnknown may have run, wholly or in part. It is never
// taken for a failure that can be repeated.
const (
	JobPending   JobState = "pending"
	JobRunning   JobState = "running"
	JobSucceeded JobState = "succeeded"
	JobFailed    JobState = "failed"
	JobUnknown   JobState = "outcome_unknown"
)

// Ended reports whether the outcome is known.
func (s JobState) Ended() bool { return s == JobSucceeded || s == JobFailed }

// MigrationBinding is the identity of a migration. It runs at most once, ever.
type MigrationBinding struct {
	RolloutID  OperationID
	RevisionID RevisionID
	DatabaseID DatabaseID
}

// Validate refuses a binding with a part missing.
func (b MigrationBinding) Validate() error {
	if b.RolloutID == "" || b.RevisionID == "" || b.DatabaseID == "" {
		return invalid("migration", "want a rollout, a revision and a database")
	}
	return nil
}

// JobRun is one run of a job. It has no output of the job.
type JobRun struct {
	ID             JobRunID
	InstallationID InstallationID
	ProjectID      string
	Purpose        JobPurpose
	OperationID    OperationID      // of an ad hoc run
	Migration      MigrationBinding // of a migration
	Spec           JobSpec
	Network        string
	Generation     int64
	State          JobState
	ExitCode       *int32
	Code           FailureCode // with JobFailed and JobUnknown
	CreatedBy      Principal
	CreatedAt      time.Time
	StartedAt      time.Time // when it was last told to start
	FinishedAt     time.Time
}

// JobStart is what a job is started with.
type JobStart struct {
	Image   string // "<host>/<repository>@sha256:<hex>"
	Network Network
	Env     map[string]string // besides that of its JobSpec
	Files   []ResolvedFile
}

// JobPhase is what the runtime has of a job.
type JobPhase string

// The phases. JobGone means that there was one and what it did isn't known.
const (
	JobAbsent       JobPhase = "absent"
	JobNeverStarted JobPhase = "never_started"
	JobActive       JobPhase = "active"
	JobExited       JobPhase = "exited"
	JobGone         JobPhase = "gone"
)

// JobObservation is what the runtime says about a job.
type JobObservation struct {
	Phase    JobPhase
	ExitCode *int32 // nil if it isn't known
	Killed   bool   // it was made to end, so exit code 0 is no success either
}

// Compatibility says what a migration does to the data that is there.
type Compatibility string

// The declarations. Only a backward compatible migration runs by itself.
const (
	CompatibleBackward Compatibility = "compatible_backward"
	DestructiveNoBack  Compatibility = "destructive_no_rollback"
	MajorUpgrade       Compatibility = "major_db_upgrade"
)

// CheckAutomatic refuses migrations that never run by themselves.
func (c Compatibility) CheckAutomatic() error {
	switch c {
	case CompatibleBackward:
		return nil
	case DestructiveNoBack, MajorUpgrade:
		return &FieldError{Field: "release.migration_compatibility", Problem: "a person has to run this migration", Kind: ErrNotAutomatic}
	}
	return invalid("release.migration_compatibility", "missing or unknown")
}

// MigrationAction is what a rollout does next about its migration.
type MigrationAction string

// The actions. Traffic moves only with MigrationSwitch.
const (
	MigrationRun    MigrationAction = "run"
	MigrationWait   MigrationAction = "wait"
	MigrationSwitch MigrationAction = "switch"
	MigrationBlock  MigrationAction = "block"
	MigrationFail   MigrationAction = "fail"
)

// DecideMigration says what to do next. recorded is the run for exactly this
// binding, if there is one, and approval is what checking the approval now
// gave. The error says why with MigrationBlock and MigrationFail.
func DecideMigration(kind OperationKind, recorded *JobRun, approval error) (MigrationAction, error) {
	if kind != OperationDeploy && kind != OperationRollout {
		return MigrationSwitch, nil
	}
	if recorded != nil {
		switch recorded.State {
		case JobSucceeded:
			return MigrationSwitch, nil
		case JobFailed:
			if recorded.Code == FailureDenied {
				return MigrationFail, ErrPermissionDenied
			}
			return MigrationFail, ErrJobFailed
		case JobRunning:
			return MigrationWait, nil
		case JobPending: // it was never told to start
		default:
			return MigrationBlock, ErrOutcomeUnknown
		}
	}
	switch {
	case approval == nil:
		return MigrationRun, nil
	case errors.Is(approval, ErrPermissionDenied):
		return MigrationFail, approval
	}
	return MigrationBlock, errors.Join(ErrUnavailable, approval)
}
