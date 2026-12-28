// SPDX-License-Identifier: Apache-2.0

package domain

import (
	"fmt"
	"time"
)

// InstallationID is the immutable ID of an installation.
type InstallationID string

// OperationID is the immutable ID of an operation.
type OperationID string

// DesiredState is what an installation should be doing.
type DesiredState string

// The desired states. Stopping keeps the installation's data.
const (
	DesiredRunning DesiredState = "running"
	DesiredStopped DesiredState = "stopped"
)

// Validate refuses anything but the states above.
func (d DesiredState) Validate() error {
	if d != DesiredRunning && d != DesiredStopped {
		return fmt.Errorf("desired state %q is %w", string(d), ErrInvalid)
	}
	return nil
}

// Installation is one application installed in a project.
type Installation struct {
	ID        InstallationID
	ProjectID string
	Name      string // unique in the project
	Desired   DesiredState
	// Generation counts the changes of the desired state, from 1.
	Generation int64
	// Observed is the last state that was reached. It is behind while its
	// Generation is lower than the installation's.
	Observed  Observation
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Observation is what the runtime says about an installation. The zero value
// means that the runtime has nothing for it.
type Observation struct {
	ResourceID string // the runtime's own ID
	Generation int64  // the generation that was applied last
	State      DesiredState
}

// OperationStatus says how far an operation is.
type OperationStatus string

// The operation statuses. Only a pending operation can change.
const (
	OperationPending    OperationStatus = "pending"
	OperationSucceeded  OperationStatus = "succeeded"
	OperationSuperseded OperationStatus = "superseded"
)

// Operation is the durable intent to bring an installation to one generation.
type Operation struct {
	ID             OperationID
	InstallationID InstallationID
	Generation     int64
	Desired        DesiredState
	Status         OperationStatus
	Attempts       int // how many failed
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// NewInstallation asks for an installation. Repeating it with the same
// IdempotencyKey in the same project returns what the first one made.
type NewInstallation struct {
	ProjectID      string
	Name           string
	Desired        DesiredState
	IdempotencyKey string
}

// Validate refuses incomplete requests.
func (n NewInstallation) Validate() error {
	for _, f := range []struct{ name, value string }{
		{"project ID", n.ProjectID}, {"name", n.Name}, {"idempotency key", n.IdempotencyKey},
	} {
		if f.value == "" {
			return fmt.Errorf("an empty %s is %w", f.name, ErrInvalid)
		}
	}
	return n.Desired.Validate()
}
