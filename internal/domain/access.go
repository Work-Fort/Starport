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

// The permissions. Admin includes write, and write includes read. The last two are
// apart: no other includes them, and they include none.
const (
	PermissionRead   Permission = "starport:read"
	PermissionWrite  Permission = "starport:write"
	PermissionAdmin  Permission = "starport:admin"
	PermissionRunJob Permission = "starport:run_job"
	// PermissionPublishExternal is needed to ask for a public ingress.
	PermissionPublishExternal Permission = "starport:publish_external"
)

var ranks = []Permission{PermissionRead, PermissionWrite, PermissionAdmin}

func (p Permission) apart() bool { return p == PermissionRunJob || p == PermissionPublishExternal }

// Includes reports whether p allows what other does.
func (p Permission) Includes(other Permission) bool {
	if p.apart() {
		return other == p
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

// ProjectAccess is what a principal may do in a project.
type ProjectAccess struct {
	ProjectID string
	// Permissions are those on the whole project, sorted.
	Permissions []Permission
	// InstallationGrants are those on single installations, sorted.
	InstallationGrants map[InstallationID][]Permission
}

// MayRead reports whether any of the permissions, on whatever, allows to read.
func (a ProjectAccess) MayRead() bool {
	read := func(p Permission) bool { return p.Includes(PermissionRead) }
	if slices.ContainsFunc(a.Permissions, read) {
		return true
	}
	for _, have := range a.InstallationGrants {
		if slices.ContainsFunc(have, read) {
			return true
		}
	}
	return false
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
	// PushCredential is the name of one with registry:read and registry:write on the
	// repositories that images may be imported to, and nothing else. Without it nothing
	// can be imported.
	PushCredential string `json:"push_credential,omitempty"`
	// NetworkCIDR is the IPv4 block of the installation's private network.
	NetworkCIDR string `json:"network_cidr"`
	// Secrets are the IDs of the secrets that the installation may have.
	Secrets []string `json:"secrets,omitempty"`
	// RestoreCIDR is the block of a second private network, where a restored
	// database is checked with nothing else around. A database needs it.
	RestoreCIDR string `json:"restore_cidr,omitempty"`
	// IngressSlots are the routes and endpoints that the installation may use.
	IngressSlots []IngressSlot `json:"ingress_slots,omitempty"`
	// Jobs are the images that may run as jobs. Their network is always NetworkCIDR,
	// which is how it is written here: the network has no ID before it exists.
	Jobs []JobApproval `json:"jobs,omitempty"`
}

// Slot returns the enrollment's slot with a name for the installation, or false.
func (e Enrollment) Slot(name string) (IngressSlot, bool) {
	i := slices.IndexFunc(e.IngressSlots, func(s IngressSlot) bool { return s.Name == name })
	if i < 0 {
		return IngressSlot{}, false
	}
	s := e.IngressSlots[i]
	s.InstallationID, s.ProjectID = e.BoundTo, e.ProjectID
	return s, true
}

// Settings say where the services are that Starport uses.
type Settings struct {
	FactoryURL string `json:"factory_url"`
	// RegistryHost is the host, with a port if it has one, that images are pulled
	// from. An answer of Factory that names another is refused.
	RegistryHost string `json:"registry_host"`
	// NexusURL is empty, like NexusCredential, if a container engine runs the apps.
	NexusURL string `json:"nexus_url,omitempty"`
	// NexusCredential is the name of a credential.
	NexusCredential string `json:"nexus_credential,omitempty"`
	// RollbackWindowHours is how long the image of a removed component is kept.
	RollbackWindowHours int `json:"rollback_window_hours"`
	// PylonURL is where ingress slots are. Without it there is no ingress.
	PylonURL string `json:"pylon_url,omitempty"`
	// PylonInstances are the URLs of every Pylon that serves the routes, if there is
	// more than the one at PylonURL. Each has to know a route before it gets traffic.
	// One behind a load balancer wouldn't tell what the others know.
	PylonInstances []string `json:"pylon_instances,omitempty"`
	// Nodes has the URL of Nexus on each node, by the node's ID.
	Nodes map[string]string `json:"nodes,omitempty"`
	// PeerCredential is the name of a credential with the client certificate and
	// key, as PEM, that Pylon and the nodes know Starport by. PeerCA is one with the
	// certificate authorities of theirs, if the system's don't do.
	PeerCredential string `json:"peer_credential,omitempty"`
	PeerCA         string `json:"peer_ca,omitempty"`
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
		withNexus := s.NexusURL != "" || s.NexusCredential != ""
		for name, raw := range map[string]string{"factory_url": s.FactoryURL, "nexus_url": s.NexusURL} {
			if name == "nexus_url" && !withNexus {
				continue
			}
			if err := CheckURL(raw); err != nil {
				return invalid("settings."+name, "%v", err)
			}
		}
		if !registryHostRE.MatchString(s.RegistryHost) {
			return invalid("settings.registry_host", "want a host name")
		}
		if withNexus && !opaqueRE.MatchString(s.NexusCredential) {
			return invalid("settings.nexus_credential", "want the name of a credential")
		}
		if s.RollbackWindowHours < 0 {
			return invalid("settings.rollback_window_hours", "want 0 or more")
		}
		if s.PylonURL != "" {
			if err := CheckURL(s.PylonURL); err != nil {
				return invalid("settings.pylon_url", "%v", err)
			}
		}
		for i, raw := range s.PylonInstances {
			if err := CheckURL(raw); err != nil || s.PylonURL == "" || slices.Contains(s.PylonInstances[:i], raw) {
				return invalid("settings.pylon_instances", "want a different https:// URL for each, next to pylon_url")
			}
		}
		for node, raw := range s.Nodes {
			if err := CheckURL(raw); err != nil || node == "" {
				return invalid("settings.nodes", "want an https:// URL for each node")
			}
		}
		for name, credential := range map[string]string{"peer_credential": s.PeerCredential, "peer_ca": s.PeerCA} {
			if credential != "" && !opaqueRE.MatchString(credential) {
				return invalid("settings."+name, "want the name of a credential")
			}
		}
	}
	for i, g := range o.Grants {
		if !g.Principal.grantable() || g.ProjectID == "" || (!g.Permission.apart() && !slices.Contains(ranks, g.Permission)) {
			return invalid(fmt.Sprintf("grants[%d]", i), "want a principal (user:<sub>, oidc:<namespace>:<sub> or mtls:<name>, with the namespace or name in lower case), a project_id and a known permission")
		}
	}
	for i, g := range o.SecretGrants {
		if !g.Principal.grantable() || !opaqueRE.MatchString(g.Ref) {
			return invalid(fmt.Sprintf("secret_grants[%d]", i), "want a principal (user:<sub>, oidc:<namespace>:<sub> or mtls:<name>, with the namespace or name in lower case) and a ref_id")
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
	case e.PushCredential != "" && !opaqueRE.MatchString(e.PushCredential):
		return invalid(field+".push_credential", "want the name of a credential")
	case e.PushCredential != "" && (e.PushCredential == e.PinCredential || e.PushCredential == e.PullCredential):
		return invalid(field+".push_credential", "must not be the credential that pulls or writes pins")
	}
	if !privateBlock(e.NetworkCIDR) {
		return invalid(field+".network_cidr", "want a private IPv4 block of /16 to /28")
	}
	if e.RestoreCIDR != "" && (!privateBlock(e.RestoreCIDR) || overlap(e.NetworkCIDR, e.RestoreCIDR)) {
		return invalid(field+".restore_cidr", "want a private IPv4 block of /16 to /28 apart from network_cidr")
	}
	for i, s := range e.IngressSlots {
		at := fmt.Sprintf("%s.ingress_slots[%d]", field, i)
		s.InstallationID, s.ProjectID = "any", e.ProjectID // known once there is one
		if !nameRE.MatchString(s.Name) {
			return invalid(at+".name", wantName)
		}
		if err := s.Validate(); err != nil {
			return invalid(at, "%v", err)
		}
		for _, o := range e.IngressSlots[:i] {
			if o.Name == s.Name || o.shares(s) {
				return invalid(at, "has the name, route, endpoint or server name of another slot")
			}
		}
	}
	for i, a := range e.Jobs {
		at := fmt.Sprintf("%s.jobs[%d]", field, i)
		if err := a.Validate(); err != nil {
			return invalid(at, "%v", err)
		}
		if a.Network != e.NetworkCIDR {
			return invalid(at+".network", "want the network_cidr of the enrollment")
		}
	}
	for _, ref := range e.Secrets {
		if !opaqueRE.MatchString(ref) {
			return invalid(field+".secrets", "want IDs of secrets")
		}
	}
	return nil
}

func privateBlock(cidr string) bool {
	block, err := netip.ParsePrefix(cidr)
	return err == nil && block.Addr().Is4() && block.Addr().IsPrivate() && block == block.Masked() && block.Bits() >= 16 && block.Bits() <= 28
}

// overlap also holds for a block that can't be read.
func overlap(one, other string) bool {
	a, errA := netip.ParsePrefix(one)
	b, errB := netip.ParsePrefix(other)
	return errA != nil || errB != nil || a.Overlaps(b)
}

func (e Enrollment) blocks() []string {
	if e.RestoreCIDR == "" {
		return []string{e.NetworkCIDR}
	}
	return []string{e.NetworkCIDR, e.RestoreCIDR}
}

// Overlap says what two enrollments share that has to be apart, or returns nil.
func (e Enrollment) Overlap(o Enrollment) error {
	if e.ID == o.ID {
		return nil
	}
	switch {
	case strings.HasPrefix(e.PinPrefix, o.PinPrefix) || strings.HasPrefix(o.PinPrefix, e.PinPrefix):
		return invalid("pin_prefix", "%s and %s overlap", e.ID, o.ID)
	case e.PinCredential == o.PinCredential || e.PinCredential == o.PullCredential || e.PullCredential == o.PinCredential:
		return invalid("pin_credential", "%s and %s share one", e.ID, o.ID)
	case e.pushesAs(o) || o.pushesAs(e):
		return invalid("push_credential", "%s and %s share one", e.ID, o.ID)
	}
	for _, a := range e.blocks() {
		if slices.ContainsFunc(o.blocks(), func(b string) bool { return overlap(a, b) }) {
			return invalid("network_cidr", "%s and %s overlap", e.ID, o.ID)
		}
	}
	return nil
}

// pushesAs reports whether e pushes with any credential of o.
func (e Enrollment) pushesAs(o Enrollment) bool {
	return e.PushCredential != "" && slices.Contains([]string{o.PushCredential, o.PinCredential, o.PullCredential}, e.PushCredential)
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

// shares reports whether two slots have something that only one may have.
func (s IngressSlot) shares(o IngressSlot) bool {
	return s.RouteID == o.RouteID || s.EndpointID == o.EndpointID || s.ServerName != "" && s.ServerName == o.ServerName
}

// SharedSlot refuses a route, endpoint or server name that another enrollment has.
func (e Enrollment) SharedSlot(o Enrollment) error {
	for _, s := range e.IngressSlots {
		if e.ID != o.ID && slices.ContainsFunc(o.IngressSlots, s.shares) {
			return invalid("ingress_slots", "%s and %s share a route, endpoint or server name", e.ID, o.ID)
		}
	}
	return nil
}
