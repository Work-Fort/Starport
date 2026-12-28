// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"strings"
	"time"

	commonv1 "github.com/Work-Fort/Proto/gen/go/workfort/common/v1"
	starportv1 "github.com/Work-Fort/Proto/gen/go/workfort/starport/v1"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/Work-Fort/Starport/internal/app"
	"github.com/Work-Fort/Starport/internal/domain"
)

var (
	roles = map[starportv1.ComponentRole]domain.Role{
		starportv1.ComponentRole_COMPONENT_ROLE_FRONT:   domain.RoleFront,
		starportv1.ComponentRole_COMPONENT_ROLE_BACKEND: domain.RoleBackend,
		starportv1.ComponentRole_COMPONENT_ROLE_WORKER:  domain.RoleWorker,
		starportv1.ComponentRole_COMPONENT_ROLE_SIDECAR: domain.RoleSidecar,
	}
	protocols = map[starportv1.PortProtocol]domain.Protocol{
		starportv1.PortProtocol_PORT_PROTOCOL_HTTP:  domain.ProtocolHTTP,
		starportv1.PortProtocol_PORT_PROTOCOL_HTTPS: domain.ProtocolHTTPS,
		starportv1.PortProtocol_PORT_PROTOCOL_TCP:   domain.ProtocolTCP,
	}
	kinds = map[starportv1.OperationKind]domain.OperationKind{
		starportv1.OperationKind_OPERATION_KIND_DEPLOY:  domain.OperationDeploy,
		starportv1.OperationKind_OPERATION_KIND_ROLLOUT: domain.OperationRollout,
		starportv1.OperationKind_OPERATION_KIND_STOP:    domain.OperationStop,
		starportv1.OperationKind_OPERATION_KIND_START:   domain.OperationStart,

		starportv1.OperationKind_OPERATION_KIND_UNINSTALL:             domain.OperationUninstall,
		starportv1.OperationKind_OPERATION_KIND_DB_RESTORE:            domain.OperationRestore,
		starportv1.OperationKind_OPERATION_KIND_DB_ROTATE_CREDENTIALS: domain.OperationRotate,
	}
	states = map[domain.OperationStatus]starportv1.OperationState{
		domain.OperationPending:    starportv1.OperationState_OPERATION_STATE_PENDING,
		domain.OperationRunning:    starportv1.OperationState_OPERATION_STATE_RUNNING,
		domain.OperationBlocked:    starportv1.OperationState_OPERATION_STATE_BLOCKED,
		domain.OperationSucceeded:  starportv1.OperationState_OPERATION_STATE_SUCCEEDED,
		domain.OperationFailed:     starportv1.OperationState_OPERATION_STATE_FAILED,
		domain.OperationSuperseded: starportv1.OperationState_OPERATION_STATE_FAILED,
	}
	healths = map[domain.UnitHealth]starportv1.ComponentHealth{
		domain.UnitStarting:  starportv1.ComponentHealth_COMPONENT_HEALTH_STARTING,
		domain.UnitHealthy:   starportv1.ComponentHealth_COMPONENT_HEALTH_HEALTHY,
		domain.UnitUnhealthy: starportv1.ComponentHealth_COMPONENT_HEALTH_UNHEALTHY,
		domain.UnitDraining:  starportv1.ComponentHealth_COMPONENT_HEALTH_DRAINING,
		domain.UnitStopped:   starportv1.ComponentHealth_COMPONENT_HEALTH_STOPPED,
		domain.UnitUnknown:   starportv1.ComponentHealth_COMPONENT_HEALTH_UNKNOWN,
	}
	subjects = map[domain.PinSubject]starportv1.ImagePinSubject{
		domain.SubjectComponent: starportv1.ImagePinSubject_IMAGE_PIN_SUBJECT_COMPONENT,
		domain.SubjectDatabase:  starportv1.ImagePinSubject_IMAGE_PIN_SUBJECT_DATABASE,
		domain.SubjectJob:       starportv1.ImagePinSubject_IMAGE_PIN_SUBJECT_JOB,
		domain.SubjectAdHocJob:  starportv1.ImagePinSubject_IMAGE_PIN_SUBJECT_JOB,
	}
	// failures say why an operation is blocked or failed, in general terms.
	failures = map[domain.FailureCode]*starportv1.StarportError{
		domain.FailureDenied: {Code: starportv1.StarportErrorCode_STARPORT_ERROR_CODE_PERMISSION_DENIED,
			Message: "The installation lacks an approval, or Factory or Nexus refused it."},
		domain.FailureUnavailable: {Code: starportv1.StarportErrorCode_STARPORT_ERROR_CODE_UNAVAILABLE,
			Message: "Something that Starport needs can't be reached or isn't set up."},
		domain.FailureNotReady: {Code: starportv1.StarportErrorCode_STARPORT_ERROR_CODE_COMPONENT_NOT_READY,
			Message: "A component didn't become ready in time."},
		domain.FailureSecretsMissing: {Code: starportv1.StarportErrorCode_STARPORT_ERROR_CODE_SECRETS_MISSING,
			Message: "A secret version can't be resolved."},
		domain.FailureInvalid: {Code: starportv1.StarportErrorCode_STARPORT_ERROR_CODE_INVALID_ARGUMENT,
			Message: "An image isn't there, or Factory or Nexus doesn't accept the release."},
		domain.FailureSingleWriter: {Code: starportv1.StarportErrorCode_STARPORT_ERROR_CODE_SINGLE_WRITER_CONFLICT,
			Message: "Another instance may still write to the database's drive."},
		domain.FailureOutcomeUnknown: {Code: starportv1.StarportErrorCode_STARPORT_ERROR_CODE_MIGRATION_OUTCOME_UNKNOWN,
			Message: "It isn't known yet whether the migration succeeded."},
		domain.FailureNotAutomatic: {Code: starportv1.StarportErrorCode_STARPORT_ERROR_CODE_MIGRATION_NOT_AUTOMATIC,
			Message: "Starport doesn't run such a migration or upgrade."},
		domain.FailureJob: {Code: starportv1.StarportErrorCode_STARPORT_ERROR_CODE_JOB_FAILED,
			Message: "The job failed."},
		domain.FailureInternal: {Code: starportv1.StarportErrorCode_STARPORT_ERROR_CODE_INTERNAL, Message: "Internal error."},
	}
)

func keyOf[K, V comparable](m map[K]V, want V) (key K) {
	for k, v := range m {
		if v == want {
			return k
		}
	}
	return key
}

func fromImage(r *starportv1.ImageRef) domain.ImageRef {
	return domain.ImageRef{Repository: r.GetFactoryRepositoryId(), Digest: r.GetDigest()}
}

// fromRelease reads a release. What Starport can't do yet is refused: dropping it
// would run something else than was asked for.
func fromRelease(in *starportv1.ReleaseSpec) (*domain.Release, error) {
	if in == nil {
		return nil, nil
	}
	for _, f := range []struct {
		name string
		set  bool
	}{
		{"database", in.GetDatabase() != nil},
		{"ingress", len(in.GetIngress()) > 0},
		{"pre_switch_job", in.GetPreSwitchJob() != nil},
		{"migration_compatibility", in.GetMigrationCompatibility() != 0},
		{"schema_version", in.GetSchemaVersion() != ""},
	} {
		if f.set {
			return nil, &domain.FieldError{Field: "release." + f.name, Problem: "isn't supported yet", Kind: domain.ErrInvalid}
		}
	}
	out := &domain.Release{}
	if s := in.GetCatalogSource(); s != nil {
		out.Catalog = &domain.Catalog{ID: s.GetCatalogId(), Entry: s.GetEntryId(), Version: s.GetEntryVersion(), Digest: s.GetEntryDigest()}
	}
	for _, c := range in.GetComponents() {
		to := domain.Component{Name: c.GetName(), Role: roles[c.GetRole()], Image: fromImage(c.GetImage()), Cores: c.GetResources().GetCores(),
			MemoryMiB: c.GetResources().GetMemoryMib(), Env: c.GetEnv(), DrainSec: c.GetDrainTimeoutSec()}
		for _, p := range c.GetPorts() {
			to.Ports = append(to.Ports, domain.Port{Name: p.GetName(), Port: p.GetPort(), Protocol: protocols[p.GetProtocol()], Publishable: p.GetPublishable()})
		}
		if r := c.GetReadiness(); r != nil {
			to.Readiness = &domain.Readiness{Port: r.GetPortName(), Path: r.GetPath(), IntervalSec: r.GetIntervalSec(),
				TimeoutSec: r.GetTimeoutSec(), StartupTimeoutSec: r.GetStartupTimeoutSec()}
		}
		for _, f := range c.GetSecretFiles() {
			to.SecretFiles = append(to.SecretFiles, domain.SecretFile{Filename: f.GetFilename(), Ref: f.GetRefId(), Version: f.GetVersion(),
				Mode: f.GetMode(), UID: f.GetUid(), GID: f.GetGid()})
		}
		out.Components = append(out.Components, to)
	}
	return out, nil
}

func toTime(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}

func toActor(p domain.Principal) *commonv1.ActorRef {
	kind, id, _ := strings.Cut(string(p), ":")
	return &commonv1.ActorRef{Id: id, Kind: kind, Subject: id}
}

func toOperation(o domain.Operation) *starportv1.Operation {
	out := &starportv1.Operation{OperationId: string(o.ID), ProjectId: o.ProjectID, InstallationId: string(o.InstallationID),
		Kind: keyOf(kinds, o.Kind), Generation: o.Generation, TargetRevisionId: string(o.Revision), IdempotencyKey: o.IdempotencyKey,
		State: states[o.Status], CreatedAt: toTime(o.CreatedAt), UpdatedAt: toTime(o.UpdatedAt), CreatedBy: toActor(o.CreatedBy)}
	if !o.Status.Open() {
		out.FinishedAt = toTime(o.UpdatedAt)
	}
	switch {
	case o.Status == domain.OperationSuperseded:
		out.Error = &starportv1.StarportError{Code: starportv1.StarportErrorCode_STARPORT_ERROR_CODE_STALE_GENERATION, Message: "The installation was stopped meanwhile."}
	case o.Failure != "":
		out.Error = failures[o.Failure]
	}
	return out
}

func toRevision(r domain.Revision) *starportv1.ReleaseRevision {
	out := &starportv1.ReleaseRevision{RevisionId: string(r.ID), InstallationId: string(r.InstallationID), ProjectId: r.ProjectID,
		Sequence: r.Sequence, CreatedAt: toTime(r.CreatedAt), CreatedBy: toActor(r.CreatedBy)}
	if c := r.Release.Catalog; c != nil {
		out.CatalogSource = &starportv1.CatalogSourceRef{CatalogId: c.ID, EntryId: c.Entry, EntryVersion: c.Version, EntryDigest: c.Digest}
	}
	for _, c := range r.Release.Components {
		to := &starportv1.ComponentSpec{Name: c.Name, Role: keyOf(roles, c.Role), Image: toImage(c.Image), Env: c.Env, DrainTimeoutSec: c.DrainSec,
			Resources: &starportv1.ResourceLimits{Cores: c.Cores, MemoryMib: c.MemoryMiB}}
		for _, p := range c.Ports {
			to.Ports = append(to.Ports, &starportv1.ComponentPort{Name: p.Name, Port: p.Port, Protocol: keyOf(protocols, p.Protocol), Publishable: p.Publishable})
		}
		if p := c.Readiness; p != nil {
			to.Readiness = &starportv1.ReadinessProbe{PortName: p.Port, Path: p.Path, IntervalSec: p.IntervalSec, TimeoutSec: p.TimeoutSec,
				StartupTimeoutSec: p.StartupTimeoutSec}
		}
		for _, f := range c.SecretFiles {
			to.SecretFiles = append(to.SecretFiles, &starportv1.SecretFileRef{Filename: f.Filename, RefId: f.Ref, Version: f.Version,
				Mode: f.Mode, Uid: f.UID, Gid: f.GID})
		}
		out.Components = append(out.Components, to)
	}
	return out
}

func toImage(r domain.ImageRef) *starportv1.ImageRef {
	return &starportv1.ImageRef{FactoryRepositoryId: r.Repository, Digest: r.Digest}
}

func toDesired(d domain.DesiredState) starportv1.InstallationDesiredState {
	if d == domain.DesiredStopped {
		return starportv1.InstallationDesiredState_INSTALLATION_DESIRED_STATE_STOPPED
	}
	return starportv1.InstallationDesiredState_INSTALLATION_DESIRED_STATE_RUNNING
}

func lifecycle(s app.Status) starportv1.InstallationLifecycleState {
	i := s.Installation
	switch {
	case !i.UninstalledAt.IsZero():
		return starportv1.InstallationLifecycleState_INSTALLATION_LIFECYCLE_STATE_UNINSTALLED
	case i.UninstallRequested:
		return starportv1.InstallationLifecycleState_INSTALLATION_LIFECYCLE_STATE_UNINSTALLING
	case s.Open != nil && s.Open.Kind == domain.OperationStop:
		return starportv1.InstallationLifecycleState_INSTALLATION_LIFECYCLE_STATE_STOPPING
	case i.Observed.State == domain.DesiredRunning:
		return starportv1.InstallationLifecycleState_INSTALLATION_LIFECYCLE_STATE_RUNNING
	case s.Open != nil && i.ActiveRevision == "":
		return starportv1.InstallationLifecycleState_INSTALLATION_LIFECYCLE_STATE_INSTALLING
	case s.Open == nil && i.Desired == domain.DesiredRunning:
		return starportv1.InstallationLifecycleState_INSTALLATION_LIFECYCLE_STATE_FAILED
	}
	return starportv1.InstallationLifecycleState_INSTALLATION_LIFECYCLE_STATE_STOPPED
}

func toInstallation(s app.Status) *starportv1.Installation {
	i := s.Installation
	out := &starportv1.Installation{InstallationId: string(i.ID), ProjectId: i.ProjectID, Slug: i.Slug, DisplayName: i.DisplayName,
		LifecycleState: lifecycle(s), DesiredState: toDesired(i.Desired), Generation: i.Generation, ActiveRevisionId: string(i.ActiveRevision),
		LastHealthyRevisionId: string(i.ActiveRevision), NetworkRef: i.Observed.ResourceID,
		CreatedAt: toTime(i.CreatedAt), UpdatedAt: toTime(i.UpdatedAt), UninstalledAt: toTime(i.UninstalledAt), CreatedBy: toActor(i.CreatedBy), UpdatedBy: toActor(i.UpdatedBy)}
	if s.Open != nil && s.Open.Revision != i.ActiveRevision {
		out.PendingRevisionId = string(s.Open.Revision)
	}
	return out
}

func toStatus(s app.Status) *starportv1.InstallationStatus {
	i := s.Installation
	out := &starportv1.InstallationStatus{InstallationId: string(i.ID), ProjectId: i.ProjectID, Generation: i.Generation,
		ObservedGeneration: i.Observed.Generation, LifecycleState: lifecycle(s), DesiredState: toDesired(i.Desired)}
	if s.Open != nil {
		out.CurrentOperationId = string(s.Open.ID)
	}
	for _, u := range s.Units {
		out.Components = append(out.Components, &starportv1.ComponentStatus{Name: u.Component, RevisionId: string(u.Revision),
			Health: healths[u.Health], SecretsMissing: u.SecretsMissing, Restarts: int32(min(u.Restarts, 1<<30))})
	}
	for _, p := range s.Pins {
		to := &starportv1.PinStatus{Subject: subjects[p.Subject], Name: p.Name, Purpose: starportv1.ImagePinPurpose_IMAGE_PIN_PURPOSE_DEPLOYED,
			Image: toImage(p.Image), PinName: p.PinName(s.Enrollment.PinPrefix), PinRevision: p.Revision,
			State: starportv1.ImagePinState_IMAGE_PIN_STATE_PINNED, KeepUntil: toTime(p.KeepUntil)}
		if p.Purpose == domain.PinRollback {
			to.Purpose = starportv1.ImagePinPurpose_IMAGE_PIN_PURPOSE_ROLLBACK
		}
		if p.Revision == 0 {
			to.State = starportv1.ImagePinState_IMAGE_PIN_STATE_PENDING
		}
		out.Pins = append(out.Pins, to)
	}
	return out
}
