// SPDX-License-Identifier: Apache-2.0

package container

import (
	"context"
	"fmt"

	"github.com/Work-Fort/Starport/internal/domain"
)

func unsupported(what string) error {
	return fmt.Errorf("the container runtime has no %s, only Nexus does: %w", what, domain.ErrInvalid)
}

// CheckRelease refuses a release that needs what only Nexus has.
func CheckRelease(r domain.Release) error {
	refuse := func(field, what string) error {
		return &domain.FieldError{Field: "release." + field, Problem: unsupported(what).Error(), Kind: domain.ErrInvalid}
	}
	switch {
	case r.Database != nil:
		return refuse("database", "managed databases")
	case r.Migration != nil:
		return refuse("pre_switch_job", "jobs")
	case len(r.Ingress) > 0:
		return refuse("ingress", "ingress")
	}
	return nil
}

// Databases implements domain.DatabaseRuntime by refusing everything.
type Databases struct{}

// Jobs implements domain.JobRuntime by refusing everything.
type Jobs struct{}

// CredentialDrives implements domain.CredentialDrives by refusing everything.
type CredentialDrives struct{}

var (
	_ domain.DatabaseRuntime  = Databases{}
	_ domain.JobRuntime       = Jobs{}
	_ domain.CredentialDrives = CredentialDrives{}

	errDatabases = unsupported("managed databases")
	errSnapshots = unsupported("snapshots")
	errJobs      = unsupported("jobs")
	errDrives    = unsupported("certificates for apps")
)

// CreateDrive implements domain.DatabaseRuntime.
func (Databases) CreateDrive(context.Context, domain.Drive) (string, error) { return "", errDatabases }

// Running implements domain.DatabaseRuntime.
func (Databases) Running(context.Context, domain.Instance) (bool, error) { return false, errDatabases }

// Host implements domain.DatabaseRuntime.
func (Databases) Host(context.Context, domain.Instance) (string, error) { return "", errDatabases }

// StartInstance implements domain.DatabaseRuntime.
func (Databases) StartInstance(context.Context, domain.Instance, domain.Secret) error {
	return errDatabases
}

// Check implements domain.DatabaseRuntime.
func (Databases) Check(context.Context, domain.Instance) error { return errDatabases }

// Fence implements domain.DatabaseRuntime.
func (Databases) Fence(context.Context, string, int64, string) error { return errDatabases }

// Snapshot implements domain.DatabaseRuntime.
func (Databases) Snapshot(context.Context, string, string) (domain.Snapshot, error) {
	return domain.Snapshot{}, errSnapshots
}

// DeleteSnapshot implements domain.DatabaseRuntime.
func (Databases) DeleteSnapshot(context.Context, string) error { return errSnapshots }

// Restore implements domain.DatabaseRuntime.
func (Databases) Restore(context.Context, string, string, domain.Drive) (string, error) {
	return "", errSnapshots
}

// Observe implements domain.JobRuntime.
func (Jobs) Observe(context.Context, domain.JobRunID) (domain.JobObservation, error) {
	return domain.JobObservation{}, errJobs
}

// Start implements domain.JobRuntime.
func (Jobs) Start(context.Context, domain.JobRun, domain.JobStart) error { return errJobs }

// Stop implements domain.JobRuntime.
func (Jobs) Stop(context.Context, domain.JobRunID) error { return errJobs }

// IssuerProfiles implements domain.CredentialDrives.
func (CredentialDrives) IssuerProfiles(context.Context, string) ([]string, error) {
	return nil, errDrives
}

// CreateCredentialDrive implements domain.CredentialDrives.
func (CredentialDrives) CreateCredentialDrive(context.Context, domain.UpstreamEnrollment) (string, error) {
	return "", errDrives
}

// EnrollCredential implements domain.CredentialDrives.
func (CredentialDrives) EnrollCredential(context.Context, domain.UpstreamEnrollment, domain.Secret) (domain.CredentialState, error) {
	return "", errDrives
}

// Credential implements domain.CredentialDrives.
func (CredentialDrives) Credential(context.Context, domain.UpstreamEnrollment) (domain.CredentialState, error) {
	return "", errDrives
}

// AttachCredential implements domain.CredentialDrives.
func (CredentialDrives) AttachCredential(context.Context, domain.UpstreamEnrollment) error {
	return errDrives
}

// DiscardCredential implements domain.CredentialDrives.
func (CredentialDrives) DiscardCredential(context.Context, domain.UpstreamEnrollment) error {
	return errDrives
}
