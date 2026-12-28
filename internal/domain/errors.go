// SPDX-License-Identifier: Apache-2.0

// Package domain holds Starport's core types and the ports that its adapters
// implement. It imports only the standard library.
package domain

import "errors"

// Sentinel errors. Adapters wrap them with %w; match them with errors.Is.
var (
	ErrInvalid             = errors.New("invalid")
	ErrNotFound            = errors.New("not found")
	ErrConflict            = errors.New("already exists")
	ErrIdempotencyMismatch = errors.New("the idempotency key was used for something else")
	// ErrStale means that the installation has moved on to a newer generation.
	ErrStale = errors.New("superseded by a newer generation")
	// ErrPermissionDenied means that no operator approved it.
	ErrPermissionDenied    = errors.New("not approved")
	ErrExposureUnsupported = errors.New("not supported")
	// ErrRouteMismatch means that Pylon's route or endpoint isn't what the
	// ingress slot and the intent require.
	ErrRouteMismatch = errors.New("the route or endpoint is not as approved")
	// ErrNodeExposed means that others than the proxy may reach a target, or that
	// its node doesn't publish it.
	ErrNodeExposed = errors.New("the node does not publish it to the proxy alone")
	// ErrUnavailable means that another service gave no answer to rely on. A
	// change that was asked for may have been made. Try again.
	ErrUnavailable = errors.New("unavailable")
	// ErrStaleRevision means that an endpoint was changed since it was read.
	ErrStaleRevision = errors.New("the endpoint has changed")
	// ErrRefused means that another service refused a change, and didn't make it.
	ErrRefused = errors.New("refused")
)
