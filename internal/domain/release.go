// SPDX-License-Identifier: Apache-2.0

package domain

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

var (
	nameRE     = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	digestRE   = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	opaqueRE   = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)
	filenameRE = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)
	envRE      = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	pathRE     = regexp.MustCompile(`^/[^\s#]{0,999}$`)
)

const (
	wantName = "want 1 to 63 of a-z, 0-9 and '-', starting and ending with a letter or digit"

	maxComponents  = 32
	maxPorts       = 32
	maxSecretFiles = 16
	// maxSecretName is Nexus's limit; the contract would allow 128.
	maxSecretName = 64
	maxEnvBytes   = 64 << 10
	maxSeconds    = 3600
	maxSchema     = 128
	// reservedEnv starts the variables that Starport sets itself.
	reservedEnv = "STARPORT_"
	// maxProbeTimeout is Nexus's limit.
	maxProbeTimeout = 600

	defaultMode    = 0o400
	defaultDrain   = 30
	defaultStartup = 120
	defaultProbe   = 5
)

// ImageRef names one image in Factory by its digest. It never has a tag.
type ImageRef struct {
	Repository string `json:"repository"`
	Digest     string `json:"digest"`
}

// Check refuses anything that isn't pinned to a digest.
func (r ImageRef) Check(field string) error {
	if !opaqueRE.MatchString(r.Repository) {
		return invalid(field+".factory_repository_id", "want the ID of a repository")
	}
	if !digestRE.MatchString(r.Digest) {
		return invalid(field+".digest", "want sha256: and 64 lowercase hex characters, not a tag")
	}
	return nil
}

// SecretFile is one version of a secret, as a read-only file. It never has the
// content.
type SecretFile struct {
	Filename string `json:"filename"`
	Ref      string `json:"ref"`
	Version  string `json:"version"`
	Mode     uint32 `json:"mode"`
	UID      uint32 `json:"uid"`
	GID      uint32 `json:"gid"`
}

// SecretVersion names one immutable version of a secret.
type SecretVersion struct {
	Ref     string `json:"ref_id"`
	Version string `json:"version"`
}

// Secret returns the version that is in the file.
func (f SecretFile) Secret() SecretVersion { return SecretVersion{f.Ref, f.Version} }

// Resources is what a database or a job gets.
type Resources struct {
	Cores     int32 `json:"cores"`
	MemoryMiB int32 `json:"memory_mib"`
}

func (r Resources) check(field string) error {
	if r.Cores < 1 {
		return invalid(field+".cores", "want more than 0")
	}
	if r.MemoryMiB < 1 {
		return invalid(field+".memory_mib", "want more than 0")
	}
	return nil
}

// Role says what a component does.
type Role string

// The roles. Only a front component may publish a port.
const (
	RoleFront   Role = "front"
	RoleBackend Role = "backend"
	RoleWorker  Role = "worker"
	RoleSidecar Role = "sidecar"
)

// Port is a port on the private network.
type Port struct {
	Name        string   `json:"name"`
	Port        int32    `json:"port"`
	Protocol    Protocol `json:"protocol"`
	Publishable bool     `json:"publishable,omitempty"`
}

// Readiness is a GET that answers 2xx when a component can work.
type Readiness struct {
	Port              string `json:"port"`
	Path              string `json:"path"`
	IntervalSec       int32  `json:"interval_sec"`
	TimeoutSec        int32  `json:"timeout_sec"`
	StartupTimeoutSec int32  `json:"startup_timeout_sec"`
}

// Component is one container of an app. It runs the image's own entrypoint.
type Component struct {
	Name        string            `json:"name"`
	Role        Role              `json:"role"`
	Image       ImageRef          `json:"image"`
	Ports       []Port            `json:"ports,omitempty"`
	Readiness   *Readiness        `json:"readiness,omitempty"`
	Cores       int32             `json:"cores"`
	MemoryMiB   int32             `json:"memory_mib"`
	Env         map[string]string `json:"env,omitempty"`
	SecretFiles []SecretFile      `json:"secret_files,omitempty"`
	DrainSec    int32             `json:"drain_sec"`
}

// PortNamed returns the port with a name, or false.
func (c Component) PortNamed(name string) (Port, bool) {
	for _, p := range c.Ports {
		if p.Name == name {
			return p, true
		}
	}
	return Port{}, false
}

// StartupTimeout is how long the component may take to become ready.
func (c Component) StartupTimeout() time.Duration {
	if c.Readiness != nil {
		return time.Duration(c.Readiness.StartupTimeoutSec) * time.Second
	}
	return defaultStartup * time.Second
}

// Release is what an installation should run.
type Release struct {
	Components []Component `json:"components"`
	// Database is the managed database that the app needs. Without one an
	// installation that has a database keeps it.
	Database *DatabaseSpec `json:"database,omitempty"`
	// Ingress has one intent per slot at most.
	Ingress []IngressIntent `json:"ingress,omitempty"`
	// Migration runs once before traffic moves to the revision.
	Migration     *JobSpec      `json:"pre_switch_job,omitempty"`
	Compatibility Compatibility `json:"migration_compatibility,omitempty"`
	SchemaVersion string        `json:"schema_version,omitempty"`
	Catalog       *Catalog      `json:"catalog,omitempty"`
}

// Catalog says which catalog entry a release was made from. It has nothing copied; security
// advisories are found by it.
type Catalog struct {
	ID      string `json:"id,omitempty"`
	Entry   string `json:"entry,omitempty"`
	Version string `json:"version,omitempty"`
	Digest  string `json:"digest,omitempty"`
}

// Revision is one release of an installation. It never changes.
type Revision struct {
	ID             RevisionID
	ProjectID      string
	InstallationID InstallationID
	Sequence       int64
	Release        Release
	CreatedAt      time.Time
	CreatedBy      Principal
}

// WithDefaults returns the release with what it leaves open filled in.
func (r Release) WithDefaults() Release {
	components := make([]Component, len(r.Components))
	for i, c := range r.Components {
		if c.DrainSec == 0 {
			c.DrainSec = defaultDrain
		}
		if c.Readiness != nil {
			p := *c.Readiness
			if p.Path == "" {
				p.Path = "/"
			}
			for v, d := range map[*int32]int32{&p.IntervalSec: defaultProbe, &p.TimeoutSec: defaultProbe, &p.StartupTimeoutSec: defaultStartup} {
				if *v == 0 {
					*v = d
				}
			}
			c.Readiness = &p
		}
		c.SecretFiles = withModes(c.SecretFiles)
		components[i] = c
	}
	r.Components = components
	if r.Database != nil {
		d := r.Database.withDefaults()
		r.Database = &d
	}
	r.Ingress = slices.Clone(r.Ingress)
	for i := range r.Ingress {
		if r.Ingress[i].Visibility == VisibilityUnspecified {
			r.Ingress[i].Visibility = VisibilityInternalPrivate
		}
	}
	if r.Migration != nil {
		m := *r.Migration
		m.SecretFiles = withModes(m.SecretFiles)
		r.Migration = &m
	}
	return r
}

func withModes(files []SecretFile) []SecretFile {
	files = append([]SecretFile(nil), files...)
	for i := range files {
		if files[i].Mode == 0 {
			files[i].Mode = defaultMode
		}
	}
	return files
}

// WithSecret returns the release with each use of the secret on this version.
func (r Release) WithSecret(s SecretVersion) Release {
	with := func(files []SecretFile) []SecretFile {
		files = slices.Clone(files)
		for j := range files {
			if files[j].Ref == s.Ref {
				files[j].Version = s.Version
			}
		}
		return files
	}
	r.Components = slices.Clone(r.Components)
	for i := range r.Components {
		r.Components[i].SecretFiles = with(r.Components[i].SecretFiles)
	}
	if r.Database != nil && r.Database.Credential.Ref == s.Ref {
		d := *r.Database
		d.Credential.Version = s.Version
		r.Database = &d
	}
	if r.Migration != nil {
		m := *r.Migration
		m.SecretFiles = with(m.SecretFiles)
		r.Migration = &m
	}
	return r
}

// Component returns the component with a name, or false.
func (r Release) Component(name string) (Component, bool) {
	i := slices.IndexFunc(r.Components, func(c Component) bool { return c.Name == name })
	if i < 0 {
		return Component{}, false
	}
	return r.Components[i], true
}

// EachSecretFile calls do with all files of each component and of the migration,
// and what the request calls that one, until it fails.
func (r Release) EachSecretFile(do func(files []SecretFile, field string) error) error {
	for i, c := range r.Components {
		if err := do(c.SecretFiles, fmt.Sprintf("release.components[%d]", i)); err != nil {
			return err
		}
	}
	if r.Migration != nil {
		return do(r.Migration.SecretFiles, "release.pre_switch_job")
	}
	return nil
}

// Check checks a release as it is in a request.
func (r Release) Check() error {
	if len(r.Components) == 0 || len(r.Components) > maxComponents {
		return invalid("release.components", "want 1 to %d", maxComponents)
	}
	names := map[string]bool{}
	for i, c := range r.Components {
		field := fmt.Sprintf("release.components[%d]", i)
		if !nameRE.MatchString(c.Name) {
			return invalid(field+".name", wantName)
		}
		if names[c.Name] {
			return invalid(field+".name", "is used twice")
		}
		names[c.Name] = true
		if err := c.check(field); err != nil {
			return err
		}
	}
	if err := r.checkIngress(); err != nil {
		return err
	}
	if len(r.SchemaVersion) > maxSchema {
		return invalid("release.schema_version", "want at most %d characters", maxSchema)
	}
	if r.Database != nil {
		if _, err := r.Database.Normalize(); err != nil {
			return err
		}
		if err := r.EachSecretFile((Database{Spec: *r.Database}).CheckSecretFiles); err != nil {
			return err
		}
	}
	if r.Migration != nil {
		if r.Database == nil {
			return invalid("release.pre_switch_job", "needs a database")
		}
		if err := r.Migration.Validate("release.pre_switch_job"); err != nil {
			return err
		}
	}
	if r.Migration != nil || r.Compatibility != "" {
		return r.Compatibility.CheckAutomatic()
	}
	return nil
}

func (r Release) checkIngress() error {
	slots := map[string]bool{}
	for i, in := range r.Ingress {
		field := fmt.Sprintf("release.ingress[%d]", i)
		c, found := r.Component(in.Component)
		p, ok := c.PortNamed(in.Port)
		switch {
		case !nameRE.MatchString(in.Slot):
			return invalid(field+".ingress_slot", wantName)
		case slots[in.Slot]:
			return invalid(field+".ingress_slot", "is used twice")
		case !found || c.Role != RoleFront:
			return invalid(field+".front_component", "want a front component of the release")
		case !ok || !p.Publishable:
			return invalid(field+".front_port", "want a publishable port of the component")
		case in.ForwardAuthorization && !in.AppNativeAuth:
			return invalid(field+".forward_authorization", "is only for apps with app_native_auth")
		}
		if _, err := in.Resolve(); errors.Is(err, ErrExposureUnsupported) {
			return &FieldError{Field: field + ".visibility", Problem: "only a private ingress is supported", Kind: ErrExposureUnsupported}
		} else if err != nil {
			return invalid(field, "%v", err)
		}
		slots[in.Slot] = true
	}
	return nil
}

func (c Component) check(field string) error {
	switch c.Role {
	case RoleFront, RoleBackend, RoleWorker, RoleSidecar:
	default:
		return invalid(field+".role", "missing or unknown")
	}
	if err := c.Image.Check(field + ".image"); err != nil {
		return err
	}
	if err := (Resources{c.Cores, c.MemoryMiB}).check(field + ".resources"); err != nil {
		return err
	}
	if c.DrainSec < 0 || c.DrainSec > maxSeconds {
		return invalid(field+".drain_timeout_sec", "want 0 to %d", maxSeconds)
	}
	if err := c.checkPorts(field); err != nil {
		return err
	}
	if err := c.checkReadiness(field + ".readiness"); err != nil {
		return err
	}
	if err := checkEnv(c.Env, field+".env"); err != nil {
		return err
	}
	return checkSecretFiles(c.SecretFiles, field)
}

func checkEnv(env map[string]string, field string) error {
	size := 0
	for name, value := range env {
		if !envRE.MatchString(name) || strings.ContainsRune(value, 0) {
			return invalid(field, "%q isn't a variable", name)
		}
		if strings.HasPrefix(name, reservedEnv) {
			return invalid(field, "only Starport sets %s", reservedEnv+"*")
		}
		size += len(name) + len(value)
	}
	if size > maxEnvBytes {
		return invalid(field, "want at most %d bytes", maxEnvBytes)
	}
	return nil
}

func (c Component) checkPorts(field string) error {
	if len(c.Ports) > maxPorts {
		return invalid(field+".ports", "want at most %d", maxPorts)
	}
	names, numbers := map[string]bool{}, map[int32]bool{}
	for i, p := range c.Ports {
		at := fmt.Sprintf("%s.ports[%d]", field, i)
		switch {
		case !nameRE.MatchString(p.Name):
			return invalid(at+".name", wantName)
		case names[p.Name]:
			return invalid(at+".name", "is used twice")
		case p.Port < 1 || p.Port > 65535:
			return invalid(at+".port", "want 1 to 65535")
		case numbers[p.Port]:
			return invalid(at+".port", "is used twice")
		case p.Protocol != ProtocolHTTP && p.Protocol != ProtocolHTTPS && p.Protocol != ProtocolTCP:
			return invalid(at+".protocol", "missing or unknown")
		case p.Publishable && (c.Role != RoleFront || p.Protocol == ProtocolTCP):
			return invalid(at+".publishable", "only HTTP and HTTPS ports of a front component can be published")
		}
		names[p.Name], numbers[p.Port] = true, true
	}
	return nil
}

func (c Component) checkReadiness(field string) error {
	r := c.Readiness
	if r == nil {
		if c.Role == RoleFront {
			return invalid(field, "a front component needs one")
		}
		return nil
	}
	p, ok := c.PortNamed(r.Port)
	switch {
	case !ok || p.Protocol == ProtocolTCP:
		return invalid(field+".port_name", "want an HTTP or HTTPS port of the component")
	case p.Protocol == ProtocolHTTPS:
		// Nexus checks health over plain HTTP. Saying nothing would end in a
		// component that never becomes ready.
		return invalid(field+".port_name", "readiness over HTTPS isn't supported yet, use an HTTP port")
	case r.Path != "" && !pathRE.MatchString(r.Path):
		return invalid(field+".path", "want an absolute path")
	}
	for _, v := range []struct {
		name       string
		value, max int32
	}{{"interval_sec", r.IntervalSec, maxSeconds}, {"timeout_sec", r.TimeoutSec, maxProbeTimeout}, {"startup_timeout_sec", r.StartupTimeoutSec, maxSeconds}} {
		if v.value < 0 || v.value > v.max {
			return invalid(field+"."+v.name, "want 0 to %d", v.max)
		}
	}
	return nil
}

// checkSecretFiles checks the secret files of a component or job called field.
func checkSecretFiles(files []SecretFile, field string) error {
	if len(files) > maxSecretFiles {
		return invalid(field+".secret_files", "want at most %d", maxSecretFiles)
	}
	names := map[string]bool{}
	for i, f := range files {
		at := fmt.Sprintf("%s.secret_files[%d]", field, i)
		switch {
		case !filenameRE.MatchString(f.Filename) || len(f.Filename) > maxSecretName:
			return invalid(at+".filename", "want a plain filename of up to %d characters", maxSecretName)
		case names[f.Filename]:
			return invalid(at+".filename", "is used twice")
		case !opaqueRE.MatchString(f.Ref):
			return invalid(at+".ref_id", "want the ID of a secret")
		case !opaqueRE.MatchString(f.Version) || f.Version == "latest":
			return invalid(at+".version", "want an exact version")
		case f.Mode != 0 && f.Mode != 0o400 && f.Mode != 0o440 && f.Mode != 0o040:
			return invalid(at+".mode", "want 256 (0400), 288 (0440) or 32 (0040)")
		}
		names[f.Filename] = true
	}
	return nil
}
