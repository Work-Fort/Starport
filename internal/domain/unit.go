// SPDX-License-Identifier: Apache-2.0

package domain

import (
	"fmt"
	"time"
)

// Unit is one component of one generation of an installation: a VM that is never
// changed, only replaced. It is recorded before it is made, so that none is lost.
type Unit struct {
	InstallationID InstallationID
	Generation     int64
	Component      string
	Revision       RevisionID
	Name           string // unique in the runtime
	ResourceID     string // the runtime's ID, once it is known
	Health         UnitHealth
	SecretsMissing bool
	Restarts       int
	CreatedAt      time.Time
	StartedAt      time.Time // when it was started first; zero before
}

// UnitHealth is how a unit was when it was last looked at.
type UnitHealth string

// The healths.
const (
	UnitStarting  UnitHealth = "starting"
	UnitHealthy   UnitHealth = "healthy"
	UnitUnhealthy UnitHealth = "unhealthy"
	UnitDraining  UnitHealth = "draining"
	UnitStopped   UnitHealth = "stopped"
	UnitUnknown   UnitHealth = "unknown"
)

// Workload is what the runtime is asked to make. It has no secrets: those are only
// given to a start.
type Workload struct {
	Name           string
	Key            string // the runtime makes one resource for it, ever
	InstallationID InstallationID
	Generation     int64
	ProjectID      string
	NetworkID      string
	Image          string // "<host>/<repository>@sha256:<hex>"
	Component      Component
	// Peers are the names, and so the hosts on the network, of all units of the
	// same generation by component. A unit is told no others, so a front never
	// finds the backend of another revision.
	Peers map[string]string
	// Database is that of the installation, if it has one.
	Database *Database
}

// Resource is what the runtime says about a unit.
type Resource struct {
	ID             string
	Image          string
	NetworkID      string
	Running        bool
	Draining       bool
	Health         UnitHealth
	SecretsMissing bool
	Restarts       int
	Node           string             // where it runs
	Endpoints      map[string]Address // of its published ports, by name; HTTP or HTTPS
}

// Network is a private network of the runtime.
type Network struct{ ID, Name, CIDR string }

// Secret is the content of a secret or credential. It never prints, formats or
// marshals its bytes; Bytes returns them.
type Secret struct{ content []byte }

const redacted = "[redacted]"

// NewSecret returns a Secret with the content b.
func NewSecret(b []byte) Secret { return Secret{b} }

// Bytes returns the content.
func (s Secret) Bytes() []byte { return s.content }

// Format hides the content in every verb.
func (Secret) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte(redacted)) }

// MarshalText hides the content, also in JSON.
func (Secret) MarshalText() ([]byte, error) { return []byte(redacted), nil }

// Wipe overwrites the content.
func (s Secret) Wipe() { clear(s.content) }

// ResolvedFile is a secret file with its content, for one start.
type ResolvedFile struct {
	SecretFile
	Content Secret
}
