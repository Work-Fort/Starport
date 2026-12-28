// SPDX-License-Identifier: Apache-2.0

package domain

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Permission is what a grant allows.
type Permission string

// The permissions. Admin includes write, and write includes read. None of them
// includes PermissionRunJob, and it includes none.
const (
	PermissionRead   Permission = "starport:read"
	PermissionWrite  Permission = "starport:write"
	PermissionAdmin  Permission = "starport:admin"
	PermissionRunJob Permission = "starport:run_job"
)

var ranks = []Permission{PermissionRead, PermissionWrite, PermissionAdmin}

// Includes reports whether p allows what other does.
func (p Permission) Includes(other Permission) bool {
	if p == PermissionRunJob {
		return other == PermissionRunJob
	}
	have, want := slices.Index(ranks, p), slices.Index(ranks, other)
	return have >= 0 && want >= 0 && have >= want
}

// Grant gives a principal a permission on a project, or on one installation of it.
type Grant struct {
	Principal    Principal      `json:"principal"`
	ProjectID    string         `json:"project_id"`
	Installation InstallationID `json:"installation_id,omitempty"` // empty: the whole project
	Permission   Permission     `json:"permission"`
}

// SecretGrant lets a principal give a secret to an installation.
type SecretGrant struct {
	Principal Principal `json:"principal"`
	Ref       string    `json:"ref_id"`
}

// Enrollment is what an operator allows one installation. It is made for a project
// and slug, and bound to the first installation that is created there.
type Enrollment struct {
	ID        string         `json:"id"`
	ProjectID string         `json:"project_id"`
	Slug      string         `json:"slug"`
	BoundTo   InstallationID `json:"-"`
	// PinPrefix is that of the installation's registry:pin grants in Factory. No
	// two enrollments have overlapping ones.
	PinPrefix string `json:"pin_prefix"`
	// PinCredential and PullCredential are names of credentials, not credentials.
	// The first only has registry:pin and belongs to this enrollment alone; the
	// other only has registry:read.
	PinCredential  string `json:"pin_credential"`
	PullCredential string `json:"pull_credential"`
	// NetworkCIDR is the IPv4 block of the installation's private network.
	NetworkCIDR string `json:"network_cidr"`
	// Secrets are the IDs of the secrets that the installation may have.
	Secrets []string `json:"secrets,omitempty"`
}

// Settings say where the services are that Starport uses.
type Settings struct {
	FactoryURL string `json:"factory_url"`
	// RegistryHost is the host, with a port if it has one, that images are pulled
	// from. An answer of Factory that names another is refused.
	RegistryHost string `json:"registry_host"`
	NexusURL     string `json:"nexus_url"`
	// NexusCredential is the name of a credential.
	NexusCredential string `json:"nexus_credential"`
	// RollbackWindowHours is how long the image of a removed component is kept.
	RollbackWindowHours int `json:"rollback_window_hours"`
}

// RollbackWindow returns the window, 7 days if it isn't set.
func (s Settings) RollbackWindow() time.Duration {
	if s.RollbackWindowHours == 0 {
		return 7 * 24 * time.Hour
	}
	return time.Duration(s.RollbackWindowHours) * time.Hour
}

// Operator is a document of what an operator allows. Applying it replaces the
// settings if it has them, all grants if it has any member for them, and the
// enrollments that it names.
type Operator struct {
	Settings     *Settings     `json:"settings,omitempty"`
	Grants       []Grant       `json:"grants,omitempty"`
	SecretGrants []SecretGrant `json:"secret_grants,omitempty"`
	Enrollments  []Enrollment  `json:"enrollments,omitempty"`
}

var (
	pinPrefixRE    = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,38}[._-]$`)
	registryHostRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?(:[0-9]{1,5})?$`)
)

// Check checks the document by itself.
func (o Operator) Check() error {
	if s := o.Settings; s != nil {
		for name, raw := range map[string]string{"factory_url": s.FactoryURL, "nexus_url": s.NexusURL} {
			if err := CheckURL(raw); err != nil {
				return invalid("settings."+name, "%v", err)
			}
		}
		if !registryHostRE.MatchString(s.RegistryHost) {
			return invalid("settings.registry_host", "want a host name")
		}
		if !opaqueRE.MatchString(s.NexusCredential) {
			return invalid("settings.nexus_credential", "want the name of a credential")
		}
		if s.RollbackWindowHours < 0 {
			return invalid("settings.rollback_window_hours", "want 0 or more")
		}
	}
	for i, g := range o.Grants {
		if g.Principal == "" || g.ProjectID == "" || (g.Permission != PermissionRunJob && !slices.Contains(ranks, g.Permission)) {
			return invalid(fmt.Sprintf("grants[%d]", i), "want a principal, a project_id and a known permission")
		}
	}
	for i, g := range o.SecretGrants {
		if g.Principal == "" || !opaqueRE.MatchString(g.Ref) {
			return invalid(fmt.Sprintf("secret_grants[%d]", i), "want a principal and a ref_id")
		}
	}
	for i, e := range o.Enrollments {
		if err := e.check(fmt.Sprintf("enrollments[%d]", i)); err != nil {
			return err
		}
	}
	return nil
}

func (e Enrollment) check(field string) error {
	switch {
	case !opaqueRE.MatchString(e.ID):
		return invalid(field+".id", "want an ID")
	case e.ProjectID == "":
		return invalid(field+".project_id", "is required")
	case !nameRE.MatchString(e.Slug):
		return invalid(field+".slug", wantName)
	case !pinPrefixRE.MatchString(e.PinPrefix):
		return invalid(field+".pin_prefix", "want 2 to 40 of a-z, 0-9, '.', '_' and '-', ending with one of the last three")
	case !opaqueRE.MatchString(e.PinCredential):
		return invalid(field+".pin_credential", "want the name of a credential")
	case !opaqueRE.MatchString(e.PullCredential):
		return invalid(field+".pull_credential", "want the name of a credential")
	case e.PinCredential == e.PullCredential:
		return invalid(field+".pull_credential", "must not be the credential that writes pins")
	}
	block, err := netip.ParsePrefix(e.NetworkCIDR)
	if err != nil || !block.Addr().Is4() || !block.Addr().IsPrivate() || block != block.Masked() || block.Bits() < 16 || block.Bits() > 28 {
		return invalid(field+".network_cidr", "want a private IPv4 block of /16 to /28")
	}
	for _, ref := range e.Secrets {
		if !opaqueRE.MatchString(ref) {
			return invalid(field+".secrets", "want IDs of secrets")
		}
	}
	return nil
}

// Overlap says what two enrollments share that has to be apart, or returns nil.
func (e Enrollment) Overlap(o Enrollment) error {
	if e.ID == o.ID {
		return nil
	}
	a, errA := netip.ParsePrefix(e.NetworkCIDR)
	b, errB := netip.ParsePrefix(o.NetworkCIDR)
	switch {
	case strings.HasPrefix(e.PinPrefix, o.PinPrefix) || strings.HasPrefix(o.PinPrefix, e.PinPrefix):
		return invalid("pin_prefix", "%s and %s overlap", e.ID, o.ID)
	case e.PinCredential == o.PinCredential || e.PinCredential == o.PullCredential || e.PullCredential == o.PinCredential:
		return invalid("pin_credential", "%s and %s share one", e.ID, o.ID)
	case errA != nil || errB != nil || a.Overlaps(b):
		return invalid("network_cidr", "%s and %s overlap", e.ID, o.ID)
	}
	return nil
}

// CheckURL wants HTTPS, since credentials are sent there. Only a loopback address
// may do without.
func CheckURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("want an https:// URL without a user or query")
	}
	addr, err := netip.ParseAddr(u.Hostname())
	if u.Scheme == "https" || (u.Scheme == "http" && err == nil && addr.IsLoopback()) {
		return nil
	}
	return errors.New("want https://")
}
