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

		starportv1.OperationKind_OPERATION_KIND_ROLLBACK:              domain.OperationRollback,
		starportv1.OperationKind_OPERATION_KIND_DB_BACKUP:             domain.OperationBackup,
		starportv1.OperationKind_OPERATION_KIND_RUN_ONE_SHOT_JOB:      domain.OperationJob,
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
	visibilities = map[starportv1.ExposureVisibility]domain.Visibility{
		starportv1.ExposureVisibility_EXPOSURE_VISIBILITY_INTERNAL_PRIVATE: domain.VisibilityInternalPrivate,
		starportv1.ExposureVisibility_EXPOSURE_VISIBILITY_EXTERNAL_PUBLIC:  domain.VisibilityExternalPublic,
	}
	compatibilities = map[starportv1.MigrationCompatibility]domain.Compatibility{
		starportv1.MigrationCompatibility_MIGRATION_COMPATIBILITY_COMPATIBLE_BACKWARD:     domain.CompatibleBackward,
		starportv1.MigrationCompatibility_MIGRATION_COMPATIBILITY_DESTRUCTIVE_NO_ROLLBACK: domain.DestructiveNoBack,
		starportv1.MigrationCompatibility_MIGRATION_COMPATIBILITY_MAJOR_DB_UPGRADE:        domain.MajorUpgrade,
	}
	purposes = map[starportv1.OneShotJobPurpose]domain.JobPurpose{
		starportv1.OneShotJobPurpose_ONE_SHOT_JOB_PURPOSE_PRE_SWITCH_MIGRATION: domain.JobMigration,
		starportv1.OneShotJobPurpose_ONE_SHOT_JOB_PURPOSE_AD_HOC_BOOTSTRAP:     domain.JobBootstrap,
		starportv1.OneShotJobPurpose_ONE_SHOT_JOB_PURPOSE_AD_HOC_MAINTENANCE:   domain.JobMaintenance,
	}
	jobStates = map[domain.JobState]starportv1.OneShotJobState{
		domain.JobPending:   starportv1.OneShotJobState_ONE_SHOT_JOB_STATE_PENDING,
		domain.JobRunning:   starportv1.OneShotJobState_ONE_SHOT_JOB_STATE_RUNNING,
		domain.JobSucceeded: starportv1.OneShotJobState_ONE_SHOT_JOB_STATE_SUCCEEDED,
		domain.JobFailed:    starportv1.OneShotJobState_ONE_SHOT_JOB_STATE_FAILED,
		domain.JobUnknown:   starportv1.OneShotJobState_ONE_SHOT_JOB_STATE_OUTCOME_UNKNOWN,
	}
	databaseStates = map[domain.DatabaseState]starportv1.DatabaseState{
		domain.DatabaseProvisioning: starportv1.DatabaseState_DATABASE_STATE_PROVISIONING,
		domain.DatabaseRunning:      starportv1.DatabaseState_DATABASE_STATE_RUNNING,
		domain.DatabaseStopped:      starportv1.DatabaseState_DATABASE_STATE_STOPPED,
		domain.DatabaseRetained:     starportv1.DatabaseState_DATABASE_STATE_RETAINED,
	}
	backupStates = map[domain.BackupState]starportv1.DatabaseBackupState{
		domain.BackupRunning:   starportv1.DatabaseBackupState_DATABASE_BACKUP_STATE_RUNNING,
		domain.BackupCompleted: starportv1.DatabaseBackupState_DATABASE_BACKUP_STATE_COMPLETED,
		domain.BackupFailed:    starportv1.DatabaseBackupState_DATABASE_BACKUP_STATE_FAILED,
	}
	bindingStates = map[domain.BindingState]starportv1.IngressBindingState{
		domain.BindingPending:     starportv1.IngressBindingState_INGRESS_BINDING_STATE_PENDING,
		domain.BindingBound:       starportv1.IngressBindingState_INGRESS_BINDING_STATE_BOUND,
		domain.BindingMismatch:    starportv1.IngressBindingState_INGRESS_BINDING_STATE_MISMATCH,
		domain.BindingUnavailable: starportv1.IngressBindingState_INGRESS_BINDING_STATE_UNAVAILABLE,
	}
	// failures say why an operation is blocked or failed, in general terms.
	failures = map[domain.FailureCode]*starportv1.StarportError{
		domain.FailureDenied: {Code: starportv1.StarportErrorCode_STARPORT_ERROR_CODE_PERMISSION_DENIED,
			Message: "The installation lacks an approval, or Factory or Nexus refused it."},
		domain.FailurePaused: {Code: starportv1.StarportErrorCode_STARPORT_ERROR_CODE_PERMISSION_DENIED, Message: domain.ProblemInstallsPaused},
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
		domain.FailureRoute: {Code: starportv1.StarportErrorCode_STARPORT_ERROR_CODE_ROUTE_READBACK_MISMATCH,
			Message: "Pylon's route or endpoint isn't as approved. An operator has to look at it."},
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

// fromRelease reads a release. The domain refuses what is missing or wrong in it.
func fromRelease(in *starportv1.ReleaseSpec) *domain.Release {
	if in == nil {
		return nil
	}
	out := &domain.Release{Migration: fromJob(in.GetPreSwitchJob()), Compatibility: compatibilities[in.GetMigrationCompatibility()], SchemaVersion: in.GetSchemaVersion()}
	if s := in.GetCatalogSource(); s != nil {
		out.Catalog = &domain.Catalog{ID: s.GetCatalogId(), Entry: s.GetEntryId(), Version: s.GetEntryVersion(), Digest: s.GetEntryDigest()}
	}
	if d := in.GetDatabase(); d != nil {
		out.Database = &domain.DatabaseSpec{EngineVersion: d.GetEngineVersion(), Image: fromImage(d.GetImage()), StorageGiB: d.GetStorageGib(),
			Resources: fromResources(d.GetResources()), Port: d.GetPrivatePort(), Role: d.GetRoleName(),
			Credential: domain.SecretVersion{Ref: d.GetCredentialRefId(), Version: d.GetCredentialVersion()}, Retention: domain.RetentionRetain}
		if p := d.GetBackupPolicy(); p != nil {
			// An empty policy is none, but it was asked for: the domain refuses this one.
			out.Database.Backup = domain.BackupPolicy{IntervalHours: p.GetIntervalHours(), KeepCount: p.GetKeepCount()}
			if out.Database.Backup == (domain.BackupPolicy{}) {
				out.Database.Backup.KeepCount = -1
			}
		}
	}
	for _, i := range in.GetIngress() {
		out.Ingress = append(out.Ingress, domain.IngressIntent{Slot: i.GetIngressSlot(), Component: i.GetFrontComponent(), Port: i.GetFrontPort(),
			Visibility: visibilities[i.GetVisibility()], AppNativeAuth: i.GetAppNativeAuth(), ForwardAuthorization: i.GetForwardAuthorization(),
			PreserveHost: i.GetPreserveHost(), RequireProtectedHop: i.GetRequireProtectedUpstreamHop()})
	}
	for _, c := range in.GetComponents() {
		to := domain.Component{Name: c.GetName(), Role: roles[c.GetRole()], Image: fromImage(c.GetImage()), Cores: c.GetResources().GetCores(),
			MemoryMiB: c.GetResources().GetMemoryMib(), Env: c.GetEnv(), DrainSec: c.GetDrainTimeoutSec(), SecretFiles: fromFiles(c.GetSecretFiles())}
		for _, p := range c.GetPorts() {
			to.Ports = append(to.Ports, domain.Port{Name: p.GetName(), Port: p.GetPort(), Protocol: protocols[p.GetProtocol()], Publishable: p.GetPublishable()})
		}
		if r := c.GetReadiness(); r != nil {
			to.Readiness = &domain.Readiness{Port: r.GetPortName(), Path: r.GetPath(), IntervalSec: r.GetIntervalSec(),
				TimeoutSec: r.GetTimeoutSec(), StartupTimeoutSec: r.GetStartupTimeoutSec()}
		}
		out.Components = append(out.Components, to)
	}
	return out
}

func fromImports(in []*starportv1.CatalogArtifactImportIntent) (out []domain.ArtifactImport) {
	for _, a := range in {
		out = append(out, domain.ArtifactImport{Catalog: a.GetCatalogId(), Entry: a.GetEntryId(), Release: a.GetReleaseId(),
			EntryDigest: a.GetEntryDigest(), Platform: a.GetPlatform(), SourceIndex: a.GetSourceIndexDigest(),
			Image: domain.ImageRef{Repository: a.GetTargetImageRepoId(), Digest: a.GetPlatformManifestDigest()}})
	}
	return out
}

func fromResources(r *starportv1.ResourceLimits) domain.Resources {
	return domain.Resources{Cores: r.GetCores(), MemoryMiB: r.GetMemoryMib()}
}

func fromFiles(in []*starportv1.SecretFileRef) (out []domain.SecretFile) {
	for _, f := range in {
		out = append(out, domain.SecretFile{Filename: f.GetFilename(), Ref: f.GetRefId(), Version: f.GetVersion(),
			Mode: f.GetMode(), UID: f.GetUid(), GID: f.GetGid()})
	}
	return out
}

func fromJob(j *starportv1.OneShotJobSpec) *domain.JobSpec {
	if j == nil {
		return nil
	}
	return &domain.JobSpec{Name: j.GetName(), Image: fromImage(j.GetImage()), Resources: fromResources(j.GetResources()), Env: j.GetEnv(),
		SecretFiles: fromFiles(j.GetSecretFiles()), MaxDurationSec: j.GetMaxDurationSec()}
}

func toResources(r domain.Resources) *starportv1.ResourceLimits {
	return &starportv1.ResourceLimits{Cores: r.Cores, MemoryMib: r.MemoryMiB}
}

func toFiles(files []domain.SecretFile) (out []*starportv1.SecretFileRef) {
	for _, f := range files {
		out = append(out, &starportv1.SecretFileRef{Filename: f.Filename, RefId: f.Ref, Version: f.Version, Mode: f.Mode, Uid: f.UID, Gid: f.GID})
	}
	return out
}

func toJob(j domain.JobSpec) *starportv1.OneShotJobSpec {
	return &starportv1.OneShotJobSpec{Name: j.Name, Image: toImage(j.Image), Resources: toResources(j.Resources), Env: j.Env,
		SecretFiles: toFiles(j.SecretFiles), MaxDurationSec: j.MaxDurationSec}
}

func toPolicy(p domain.BackupPolicy) *starportv1.DatabaseBackupPolicy {
	if p == (domain.BackupPolicy{}) {
		return nil
	}
	return &starportv1.DatabaseBackupPolicy{IntervalHours: p.IntervalHours, KeepCount: p.KeepCount}
}

func toJobRun(r domain.JobRun) *starportv1.OneShotJobRun {
	out := &starportv1.OneShotJobRun{JobRunId: string(r.ID), InstallationId: string(r.InstallationID), ProjectId: r.ProjectID,
		Purpose: keyOf(purposes, r.Purpose), OperationId: string(r.OperationID), Spec: toJob(r.Spec), Generation: r.Generation,
		State: jobStates[r.State], ExitCode: r.ExitCode, Error: failures[r.Code], CreatedAt: toTime(r.CreatedAt),
		StartedAt: toTime(r.StartedAt), FinishedAt: toTime(r.FinishedAt)}
	if r.CreatedBy != "" {
		out.CreatedBy = toActor(r.CreatedBy)
	}
	if m := r.Migration; m != (domain.MigrationBinding{}) {
		out.Migration = &starportv1.MigrationBinding{RolloutOperationId: string(m.RolloutID), TargetRevisionId: string(m.RevisionID), DatabaseId: string(m.DatabaseID)}
	}
	return out
}

func toBackup(b domain.Backup) *starportv1.DatabaseBackup {
	out := &starportv1.DatabaseBackup{BackupId: string(b.ID), DatabaseId: string(b.DatabaseID), InstallationId: string(b.InstallationID),
		ProjectId: b.ProjectID, State: backupStates[b.State], EngineVersion: b.EngineVersion, RevisionId: string(b.RevisionID),
		SchemaVersion: b.SchemaVersion, SizeBytes: b.SizeBytes, CreatedAt: toTime(b.CreatedAt), CompletedAt: toTime(b.CompletedAt)}
	if !b.Scheduled {
		out.OperationId = string(b.OperationID)
	}
	return out
}

func toDatabase(s app.Status) *starportv1.ManagedDatabase {
	d := s.Database
	if d == nil {
		return nil
	}
	state := databaseStates[d.State]
	if s.Task != nil && s.Task.Kind == domain.OperationRestore {
		state = starportv1.DatabaseState_DATABASE_STATE_RESTORING
	}
	return &starportv1.ManagedDatabase{DatabaseId: string(d.ID), InstallationId: string(d.InstallationID), State: state,
		EngineVersion: d.Spec.EngineVersion, Image: toImage(d.Spec.Image), DriveRef: d.Drive, StorageGib: d.Spec.StorageGiB,
		Resources: toResources(d.Spec.Resources), PrivatePort: d.Spec.Port, RoleName: d.Spec.Role, CredentialRefId: d.Spec.Credential.Ref,
		CredentialVersion: d.Spec.Credential.Version, BackupPolicy: toPolicy(d.Spec.Backup),
		RetentionPolicy: starportv1.DatabaseRetentionPolicy_DATABASE_RETENTION_POLICY_RETAIN,
		LastBackupAt:    toTime(d.LastBackupAt), RetainedDriveRefs: d.RetainedDrives}
}

func toBinding(b domain.IngressBinding) *starportv1.IngressBinding {
	return &starportv1.IngressBinding{IngressSlot: b.Intent.Slot, FrontComponent: b.Intent.Component, FrontPort: b.Intent.Port,
		Visibility: keyOf(visibilities, b.Intent.Visibility), State: bindingStates[b.State], PylonRouteId: b.RouteID, PylonEndpointId: b.EndpointID,
		Host: b.Host, PylonRouteRevision: b.RouteRevision, PylonEndpointRevision: b.EndpointRevision, RevisionId: b.RevisionID,
		ForwardAuthorizationVerified: b.Verified.ForwardAuthorization, PreserveHostVerified: b.Verified.PreserveHost,
		ProtectedHopVerified: b.Verified.ProtectedHop, PrivateListenerVerified: b.Verified.PrivateListener,
		AccessPolicyVerified: b.Verified.AccessPolicy, VerifiedAt: toTime(b.VerifiedAt),
		UpstreamTlsServerName: b.Verified.UpstreamServerName, UpstreamTlsInternalCaConfigured: b.Verified.UpstreamInternalCA}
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
		State: states[o.Status], BackupId: string(o.BackupID), JobRunId: string(o.JobRunID), CreatedAt: toTime(o.CreatedAt), UpdatedAt: toTime(o.UpdatedAt), CreatedBy: toActor(o.CreatedBy)}
	if !o.Status.Open() {
		out.FinishedAt = toTime(o.UpdatedAt)
	}
	switch {
	case o.Status == domain.OperationSuperseded:
		out.Error = &starportv1.StarportError{Code: starportv1.StarportErrorCode_STARPORT_ERROR_CODE_STALE_GENERATION, Message: "The installation was stopped meanwhile."}
	case o.Failure != "":
		out.Error = failures[o.Failure]
		if known := out.Error; known != nil && o.FailureField != "" {
			out.Error = &starportv1.StarportError{Code: known.Code, Message: known.Message, Field: o.FailureField}
		}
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
		to.SecretFiles = toFiles(c.SecretFiles)
		out.Components = append(out.Components, to)
	}
	out.SchemaVersion, out.MigrationCompatibility = r.Release.SchemaVersion, keyOf(compatibilities, r.Release.Compatibility)
	if j := r.Release.Migration; j != nil {
		out.PreSwitchJob = toJob(*j)
	}
	if d := r.Release.Database; d != nil {
		out.Database = &starportv1.DatabaseRevisionSpec{EngineVersion: d.EngineVersion, Image: toImage(d.Image), StorageGib: d.StorageGiB,
			Resources: toResources(d.Resources), PrivatePort: d.Port, RoleName: d.Role, CredentialRefId: d.Credential.Ref,
			CredentialVersion: d.Credential.Version, BackupPolicy: toPolicy(d.Backup),
			RetentionPolicy: starportv1.DatabaseRetentionPolicy_DATABASE_RETENTION_POLICY_RETAIN}
	}
	for _, i := range r.Release.Ingress {
		out.Ingress = append(out.Ingress, &starportv1.IngressIntent{IngressSlot: i.Slot, FrontComponent: i.Component, FrontPort: i.Port,
			Visibility: keyOf(visibilities, i.Visibility), AppNativeAuth: i.AppNativeAuth, ForwardAuthorization: i.ForwardAuthorization,
			PreserveHost: i.PreserveHost, RequireProtectedUpstreamHop: i.RequireProtectedHop})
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
	out.UninstallRequested, out.ManagedDatabase, out.Ingress = i.UninstallRequested, toDatabase(s), each(s.Bindings, toBinding)
	if s.Open != nil && s.Open.Revision != i.ActiveRevision {
		out.PendingRevisionId = string(s.Open.Revision)
	}
	return out
}

func toStatus(s app.Status) *starportv1.InstallationStatus {
	i := s.Installation
	out := &starportv1.InstallationStatus{InstallationId: string(i.ID), ProjectId: i.ProjectID, Generation: i.Generation,
		ObservedGeneration: i.Observed.Generation, LifecycleState: lifecycle(s), DesiredState: toDesired(i.Desired)}
	out.Database, out.Ingress = toDatabase(s), each(s.Bindings, toBinding)
	if s.Task != nil {
		out.CurrentOperationId = string(s.Task.ID)
	}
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
