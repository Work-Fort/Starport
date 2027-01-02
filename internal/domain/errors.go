// SPDX-License-Identifier: Apache-2.0

// Package domain holds Starport's core types and the ports that its adapters
// implement. It imports only the standard library.
package domain

import (
	"errors"
	"fmt"
)

// Sentinel errors. Adapters wrap them with %w; match them with errors.Is.
var (
	ErrInvalid             = errors.New("invalid")
	ErrNotFound            = errors.New("not found")
	ErrConflict            = errors.New("already exists")
	ErrIdempotencyMismatch = errors.New("the idempotency key was used for something else")
	// ErrStale means that the installation has moved on to a newer generation.
	ErrStale = errors.New("superseded by a newer generation")
	// ErrPermissionDenied means that a permission or an operator's approval is missing.
	ErrPermissionDenied    = errors.New("permission denied")
	ErrExposureUnsupported = errors.New("not supported")
	// ErrRouteMismatch means that Pylon's route or endpoint isn't what the
	// ingress slot and the intent require.
	ErrRouteMismatch = errors.New("the route or endpoint is not as approved")
	// ErrNodeExposed means that others than the proxy may reach a target, or that
	// its node doesn't publish it.
	ErrNodeExposed = errors.New("the node does not publish it to the proxy alone")
	// ErrUnavailable means that something can't be determined or reached now. It
	// is never the answer to a known lack of permission. A change that was asked
	// for may have been made. Try again.
	ErrUnavailable = errors.New("unavailable")
	// ErrStaleRevision means that an endpoint was changed since it was read.
	ErrStaleRevision = errors.New("the endpoint has changed")
	// ErrRefused means that another service refused a change, and didn't make it.
	ErrRefused = errors.New("refused")
	// ErrInProgress means that another operation hasn't ended.
	ErrInProgress      = errors.New("another operation is in progress")
	ErrUnauthenticated = errors.New("no valid identity")
	// ErrNotReady means that a component is still starting or stopping.
	ErrNotReady = errors.New("not ready yet")
	// ErrStartupTimeout means that a component took too long to become ready.
	ErrStartupTimeout = errors.New("a component didn't become ready in time")
	// ErrSecretsMissing means that a secret version can't be resolved.
	ErrSecretsMissing = errors.New("a secret version can't be resolved")
	// ErrUninstalled means that the installation is gone for good, or going.
	ErrUninstalled = errors.New("uninstalled")
	// ErrSingleWriter means that something else may still write to a drive.
	ErrSingleWriter = errors.New("another writer may still have the drive")
	// ErrOutcomeUnknown means that something may have happened, wholly or in part.
	ErrOutcomeUnknown = errors.New("the outcome is unknown")
	// ErrNotAutomatic means that a migration needs a person.
	ErrNotAutomatic = errors.New("not run automatically")
	// ErrJobFailed means that a job ended without success.
	ErrJobFailed = errors.New("the job failed")
	// ErrRollbackBlocked means that there is no way back to a revision.
	ErrRollbackBlocked = errors.New("rollback blocked")
	// ErrUpstreamIdentity means that an app doesn't show the certificate it has to.
	ErrUpstreamIdentity = errors.New("the app doesn't show the right certificate")
	// ErrUnhealthy means that a restored database didn't pass its check.
	ErrUnhealthy = errors.New("the restored database failed its check")
)

// FieldError is an error about one field of a request.
type FieldError struct {
	Field, Problem string
	Kind           error // such as ErrInvalid or ErrPermissionDenied
}

func (e *FieldError) Error() string { return e.Field + ": " + e.Problem }

// Unwrap returns the kind.
func (e *FieldError) Unwrap() error { return e.Kind }

func invalid(field, format string, args ...any) error {
	return &FieldError{Field: field, Problem: fmt.Sprintf(format, args...), Kind: ErrInvalid}
}

func denied(field, problem string) error {
	return &FieldError{Field: field, Problem: problem, Kind: ErrPermissionDenied}
}

// ProblemInstallsPaused is what people are told about ErrInstallsPaused. The words are those
// of the web UI.
const ProblemInstallsPaused = "A serious problem was found in this version. Installing is paused until the problem is fixed."

// ErrInstallsPaused is the ErrPermissionDenied of an app whose catalog pauses new installs.
var ErrInstallsPaused = fmt.Errorf("new installs are paused: %w", ErrPermissionDenied)

// StaleGenerationError is the ErrStale of a request based on an old generation.
type StaleGenerationError struct{ Current int64 }

func (e *StaleGenerationError) Error() string {
	return fmt.Sprintf("the installation is at generation %d", e.Current)
}

// Is makes it an ErrStale.
func (e *StaleGenerationError) Is(target error) bool { return target == ErrStale }

// InProgressError is an ErrInProgress that names the operation.
type InProgressError struct{ Operation OperationID }

func (e *InProgressError) Error() string {
	return fmt.Sprintf("operation %s hasn't ended", e.Operation)
}

// Is makes it an ErrInProgress.
func (e *InProgressError) Is(target error) bool { return target == ErrInProgress }
