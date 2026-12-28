// SPDX-License-Identifier: Apache-2.0

package domain

import (
	"fmt"
	"maps"
	"net/netip"
	"strconv"
	"strings"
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
// given to a start. Nor does it say where the other parts of the installation are:
// that is known, and set, once all of them were made.
type Workload struct {
	Name           string
	Key            string // the runtime makes one resource for it, ever
	InstallationID InstallationID
	Generation     int64
	ProjectID      string
	Network        Network
	Image          string // "<host>/<repository>@sha256:<hex>"
	Component      Component
	// Env are variables that Starport adds to those of the component.
	Env map[string]string
}

// Resource is what the runtime says about a unit.
type Resource struct {
	ID             string
	Image          string
	NetworkID      string
	IP             string // on its network, as the runtime says; see Network.Host
	Env            map[string]string
	Running        bool
	Draining       bool
	Health         UnitHealth
	SecretsMissing bool
	Restarts       int
	Node           string             // where it runs
	Endpoints      map[string]Address // of its published ports, by name; HTTP or HTTPS
}

// Network is a private network of the runtime. Its members reach each other and
// nothing else, and trust each other, so only what Starport made for it may be on it.
type Network struct {
	ID, Name, CIDR string
	// Only is the key of the one Instance that may be on it. Without it, all that
	// Starport made for the network may.
	Only string
}

// Host returns ip as the host of a member of n. Names don't resolve there, so
// without a usable address it fails with ErrUnavailable.
func (n Network) Host(ip string) (string, error) {
	block, err := netip.ParsePrefix(n.CIDR)
	if err != nil {
		return "", fmt.Errorf("network %s has no block: %w", n.Name, ErrUnavailable)
	}
	at, err := netip.ParseAddr(ip)
	if err != nil || !block.Contains(at) || at == block.Masked().Addr() {
		return "", fmt.Errorf("%q is no address on network %s: %w", ip, n.Name, ErrUnavailable)
	}
	return at.String(), nil
}

// Addresses says where the parts of an installation are on its network.
type Addresses struct {
	// Components are the hosts of all units of one generation. A unit is told no
	// others, so a front never finds the backend of another revision.
	Components map[string]string
	// Database is that of the installation, if it has one, and DatabaseHost where
	// its present instance is.
	Database     *Database
	DatabaseHost string
}

// Env returns the variables that tell a component or job the addresses.
func (a Addresses) Env() map[string]string {
	out := map[string]string{}
	for component, host := range a.Components {
		out["STARPORT_HOST_"+strings.ToUpper(strings.ReplaceAll(component, "-", "_"))] = host
	}
	if d := a.Database; d != nil {
		maps.Copy(out, map[string]string{"STARPORT_DATABASE_HOST": a.DatabaseHost, "STARPORT_DATABASE_PORT": strconv.Itoa(int(d.Spec.Port)),
			"STARPORT_DATABASE_NAME": d.Spec.Role, "STARPORT_DATABASE_USER": d.Spec.Role})
	}
	return out
}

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
