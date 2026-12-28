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
)
