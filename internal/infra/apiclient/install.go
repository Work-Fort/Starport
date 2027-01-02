// SPDX-License-Identifier: Apache-2.0

package apiclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	armoryv1 "github.com/Work-Fort/Proto/gen/go/workfort/armory/v1"
	starportv1 "github.com/Work-Fort/Proto/gen/go/workfort/starport/v1"
	"github.com/Work-Fort/Proto/wire"

	"github.com/Work-Fort/Starport/internal/domain"
)

const (
	// secretsDir is where components get their secret files.
	secretsDir = "/run/nexus/secrets/"
	// defaultHealth is the health path of an app that names none.
	defaultHealth = "/ui/health"
	portName      = "http"
)

var (
	imageDigestRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	// placeholderRE finds what an installer has to fill in. Starport replaces nothing.
	placeholderRE = regexp.MustCompile(`\$\{WORKFORT_[A-Z0-9_]*\}`)
)

// Inputs are what the caller decides about an installation of an app. What the catalog
// can't know, and the caller didn't say, is an error: nothing is guessed.
type Inputs struct {
	Slug, Name string // empty: those of the app
	// Repository is the ID of the one in Factory that the image goes to.
	Repository string
	// Platform may be empty if the catalog delivers only one.
	Platform string
	// Digest is the image that the caller expects, or empty.
	Digest           string
	Env              []string // NAME=value
	SecretFiles      []string // see secretFile
	Cores, MemoryMiB int32
}

// isSecret reports whether a variable must not be readable like others. A value that an
// installer should generate is a key, whether or not the catalog says so.
func isSecret(v *armoryv1.CatalogEnvVar) bool { return v.GetSecret() || v.GetGenerate() != "" }

// optional reports whether an app also runs without the volume. A directory of the host is
// needed unless the catalog says otherwise.
func optional(v *armoryv1.CatalogVolume) bool {
	return v.GetKind() == "bind" && v.Required != nil && !v.GetRequired()
}

// Install makes an installation of an app in a catalog. The image isn't touched: Starport
// copies it. notes are what the caller should know. An error has everything that is
// missing, and then nothing has to be sent.
func Install(project string, app App, in Inputs) (change Change, notes []string, err error) {
	var problems []string
	problem := func(format string, args ...any) { problems = append(problems, clean(fmt.Sprintf(format, args...))) }
	entry, container := app.Entry, app.Entry.GetContainer()

	if entry.GetSecurityScan().GetInstallsPaused() { // Starport asks the catalog again
		problem(domain.ProblemInstallsPaused)
	}
	if app.Source.ID == "" {
		problem("--catalog-id is needed: the ID that Pylon gave the catalog. With --pylon-url it is looked up")
	}
	if in.Repository == "" {
		problem("--image-repo is needed: the ID of the repository in Factory that the image goes to")
	}
	if !imageDigestRE.MatchString(entry.GetEntryDigest()) {
		problem("the catalog gives the entry no digest, so it can't be pinned")
	}
	platform := choose(entry.GetReleaseArtifacts(), in, problem)
	for _, v := range container.GetVolumes() {
		switch {
		case optional(v):
			notes = append(notes, clean(fmt.Sprintf("Left out: the optional volume %s (%s).", v.GetName(), v.GetMountPath())))
		case v.GetKind() == "bind":
			problem("the app needs a directory of the host at %s (volume %s), which Starport can't give it", v.GetMountPath(), v.GetName())
		default:
			problem("the app needs a volume at %s (volume %s), which Starport can't give it yet", v.GetMountPath(), v.GetName())
		}
	}
	env, files := settings(container.GetEnv(), in, problem)
	if container.GetPort() < 1 || container.GetPort() > 65535 {
		problem("the catalog has no valid port for the app")
	}
	if in.Cores < 1 || in.MemoryMiB < 1 {
		problem("--cores and --memory-mib have to be more than 0")
	}
	if len(problems) > 0 {
		return Change{}, nil, fmt.Errorf("%s can't be installed like this. Nothing was sent:\n- %s", quote(entry.GetId()), strings.Join(problems, "\n- "))
	}

	slug, name, health := in.Slug, in.Name, container.GetHealthPath()
	if slug == "" {
		slug = entry.GetName()
	}
	if name == "" {
		name = entry.GetLabel()
	}
	if health == "" {
		health = defaultHealth
	}
	body := &starportv1.CreateInstallationRequest{
		Slug: slug, DisplayName: name,
		Release: &starportv1.ReleaseSpec{
			Components: []*starportv1.ComponentSpec{{
				Name: entry.GetName(), Role: starportv1.ComponentRole_COMPONENT_ROLE_FRONT,
				Image: &starportv1.ImageRef{FactoryRepositoryId: in.Repository, Digest: platform.GetPlatformManifestDigest()},
				Ports: []*starportv1.ComponentPort{{Name: portName, Port: int32(container.GetPort()), //nolint:gosec // checked above
					Protocol: starportv1.PortProtocol_PORT_PROTOCOL_HTTP, Publishable: true}},
				Readiness: &starportv1.ReadinessProbe{PortName: portName, Path: health},
				Resources: &starportv1.ResourceLimits{Cores: in.Cores, MemoryMib: in.MemoryMiB},
				Env:       env, SecretFiles: files,
			}},
			CatalogSource: &starportv1.CatalogSourceRef{CatalogId: app.Source.ID, EntryId: entry.GetId(), EntryVersion: entry.GetVersion(), EntryDigest: entry.GetEntryDigest()},
		},
		ArtifactImports: []*starportv1.CatalogArtifactImportIntent{{
			CatalogId: app.Source.ID, EntryId: entry.GetId(), ReleaseId: entry.GetReleaseArtifacts().GetReleaseId(), EntryDigest: entry.GetEntryDigest(),
			Platform: platform.GetPlatform(), PlatformManifestDigest: platform.GetPlatformManifestDigest(), TargetImageRepoId: in.Repository,
			SourceIndexDigest: entry.GetReleaseArtifacts().GetSourceIndexDigest(),
		}},
	}
	return Change{path: []string{project, "installations"}, body: body, enrolls: slug}, notes, nil
}

// choose returns the image to install.
func choose(release *armoryv1.ReleaseArtifactBinding, in Inputs, problem func(string, ...any)) *armoryv1.ReleaseArtifactPlatform {
	var names []string
	for _, p := range release.GetPlatforms() {
		names = append(names, p.GetPlatform())
	}
	i := slices.Index(names, in.Platform)
	switch {
	case release.GetReleaseId() == "" || len(names) == 0:
		problem("the catalog delivers no image of this app")
		return nil
	case in.Platform == "" && len(names) == 1:
		i = 0
	case in.Platform == "":
		// The machine that this runs on says nothing about that of the Fort.
		problem("--platform is needed: that of the Fort's nodes, one of %s", strings.Join(names, ", "))
		return nil
	case i < 0:
		problem("--platform: the catalog has no image for %s, only for %s", in.Platform, strings.Join(names, ", "))
		return nil
	}
	p := release.GetPlatforms()[i]
	switch d := p.GetPlatformManifestDigest(); {
	case !imageDigestRE.MatchString(d) || d == release.GetSourceIndexDigest():
		problem("the catalog doesn't pin the image for %s to a digest of its own", p.GetPlatform())
	case in.Digest != "" && in.Digest != d:
		problem("--image-digest: the catalog has another image for %s now, %s", p.GetPlatform(), d)
	}
	return p
}

// settings returns the variables and secret files of the app.
func settings(declared []*armoryv1.CatalogEnvVar, in Inputs, problem func(string, ...any)) (map[string]string, []*starportv1.SecretFileRef) {
	env, given := map[string]string{}, map[string]string{}
	for _, pair := range in.Env {
		name, value, ok := strings.Cut(pair, "=")
		_, twice := given[name]
		switch {
		case !ok || name == "":
			problem("--env: want NAME=value") // what was given may be a secret
		case twice:
			problem("--env: %s is there twice", name)
		default:
			given[name] = value
		}
	}
	var files []*starportv1.SecretFileRef
	secrets := map[string]bool{} // the variables that a file stands for
	for _, text := range in.SecretFiles {
		file, of, err := secretFile(text)
		if err != nil {
			problem("--secret-file: %v", err)
			continue
		}
		files = append(files, file)
		if of == "" {
			continue
		}
		if !slices.ContainsFunc(declared, func(v *armoryv1.CatalogEnvVar) bool { return v.GetName() == of && isSecret(v) }) {
			problem("--secret-file: the app has no secret variable %s", of)
		}
		if _, set := given[of+"_FILE"]; set || secrets[of] {
			problem("--secret-file: %s_FILE is set twice", of)
		}
		secrets[of], env[of+"_FILE"] = true, secretsDir+file.GetFilename()
	}
	for _, v := range declared {
		name := v.GetName()
		value, set := given[name]
		delete(given, name)
		switch {
		case isSecret(v) && set:
			problem("--env: %s is a secret, and everyone who may read the installation could read it. Use --secret-file with for=%s", name, name)
		case isSecret(v):
			if !secrets[name] && (v.GetRequired() || v.GetGenerate() != "" || v.GetDefault() != "") {
				problem("the app needs the secret %s. Give it with --secret-file filename=<name>,ref_id=<secret>,version=<version>,for=%s, if the app can read it from the file in %s_FILE", name, name, name)
			}
		case !set && placeholderRE.MatchString(v.GetDefault()):
			problem("--env %s=<value> is needed: its default is %s, which only the Fort knows", name, v.GetDefault())
		case v.GetRequired() && value == "" && (set || v.GetDefault() == ""):
			problem("--env %s=<value> is needed: %s", name, v.GetDescription())
		case set:
			env[name] = value
		case v.Default != nil:
			env[name] = v.GetDefault()
		}
	}
	for name, value := range given { // it may know more than the catalog says
		env[name] = value
	}
	return env, files
}

// secretFile reads filename=…,ref_id=…,version=…, and optionally mode, uid, gid and for,
// which is the variable that the file stands for.
func secretFile(text string) (file *starportv1.SecretFileRef, of string, err error) {
	file = &starportv1.SecretFileRef{}
	for _, part := range strings.Split(text, ",") {
		key, value, _ := strings.Cut(part, "=")
		base, number := 10, (*uint32)(nil)
		switch key {
		case "filename":
			file.Filename = value
		case "ref_id":
			file.RefId = value
		case "version":
			file.Version = value
		case "for":
			of = value
		case "mode":
			base, number = 8, &file.Mode
		case "uid":
			number = &file.Uid
		case "gid":
			number = &file.Gid
		default:
			return nil, "", errors.New("want filename=<name>,ref_id=<secret>,version=<version>, and if needed mode, uid, gid and for")
		}
		if number != nil {
			n, err := strconv.ParseUint(value, base, 32)
			if err != nil {
				return nil, "", fmt.Errorf("%s isn't a number", key)
			}
			*number = uint32(n)
		}
	}
	if file.GetFilename() == "" || file.GetRefId() == "" || file.GetVersion() == "" {
		return nil, "", errors.New("filename, ref_id and version are needed")
	}
	return file, of, nil
}

// explain says of a new installation that was refused without a reason what is missing.
func (c *Client) explain(ctx context.Context, change Change, err error) error {
	var refused *Error
	if change.enrolls == "" || !errors.As(err, &refused) || refused.Status != http.StatusForbidden || refused.Field != "" {
		return err
	}
	answer, failed := c.Read(ctx, Projects())
	if failed != nil {
		return err
	}
	var in struct {
		Projects []struct {
			ID          string   `json:"project_id"`
			Permissions []string `json:"permissions"`
		} `json:"projects"`
	}
	if json.Unmarshal(answer.JSON, &in) != nil {
		return err
	}
	out := *refused
	out.advice = "Ask an operator for the grant starport:write on the project."
	for _, p := range in.Projects {
		if p.ID == change.path[0] && (slices.Contains(p.Permissions, "starport:write") || slices.Contains(p.Permissions, "starport:admin")) {
			out.advice = fmt.Sprintf(`You may write to the project, but it has no free enrollment for the slug %s. Ask an operator to add one with "starport operator apply", or give the --slug of another.`, quote(change.enrolls))
		}
	}
	return &out
}

// Accepted is an operation that Starport accepted, which says nothing about its end.
type Accepted struct {
	Ref
	Operation string
}

// Accepted reads the answer to a change.
func (a *Answer) Accepted() (Accepted, error) {
	o := &starportv1.Operation{}
	if err := wire.Unmarshal(a.JSON, o); err != nil || o.GetOperationId() == "" || o.GetInstallationId() == "" {
		return Accepted{}, errors.New("the answer names no operation; try --json")
	}
	return Accepted{Ref{o.GetProjectId(), o.GetInstallationId()}, o.GetOperationId()}, nil
}

func (a Accepted) follow() string {
	return fmt.Sprintf("starport operations get --project %s %s %s", quote(a.Project), quote(a.Installation), quote(a.Operation))
}

// Ready waits until the operation has succeeded and all components are healthy, and asks
// every so often. It ends with an error if that can't happen any more, or with ctx.
func (c *Client) Ready(ctx context.Context, a Accepted, every time.Duration) (*Answer, error) {
	last := "nothing is known yet"
	for {
		answer, now, err := c.ready(ctx, a)
		var refused *Error
		switch {
		case answer != nil:
			return answer, nil
		case ctx.Err() != nil: // what failed then says nothing
		case err == nil:
			last = now
		case errors.As(err, &refused) && refused.Status < 500 && refused.Status != http.StatusTooManyRequests, errors.Is(err, errEnded):
			return nil, fmt.Errorf("operation %s of installation %s was accepted, but: %w", clean(a.Operation), clean(a.Installation), err)
		default:
			last = err.Error()
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("installation %s isn't ready: %s\nThe operation was accepted and goes on. To see how: %s", clean(a.Installation), last, a.follow())
		case <-time.After(every):
		}
	}
}

// errEnded means that waiting is of no use.
var errEnded = errors.New("the installation isn't ready")

// ready returns an answer if the installation is ready, and else how far it is.
func (c *Client) ready(ctx context.Context, a Accepted) (*Answer, string, error) {
	done, err := c.Read(ctx, Operation(a.Ref, a.Operation))
	if err != nil {
		return nil, "", err
	}
	o := &starportv1.Operation{}
	if err := wire.Unmarshal(done.JSON, o); err != nil {
		return nil, "", err
	}
	why := ""
	if e := o.GetError(); e != nil {
		why = ": " + suffix(e.GetCode())
		if e.GetField() != "" {
			why += " " + clean(e.GetField())
		}
		why += ": " + clean(e.GetMessage())
	}
	if o.GetState() == starportv1.OperationState_OPERATION_STATE_FAILED {
		return nil, "", fmt.Errorf("%w, the operation failed%s", errEnded, why)
	}
	if o.GetState() != starportv1.OperationState_OPERATION_STATE_SUCCEEDED {
		return nil, "the operation is " + word(o.GetState()) + why, nil
	}
	status, err := c.Read(ctx, Status(a.Ref))
	if err != nil {
		return nil, "", err
	}
	s := &starportv1.InstallationStatus{}
	if err := wire.Unmarshal(status.JSON, s); err != nil {
		return nil, "", err
	}
	if s.GetDesiredState() == starportv1.InstallationDesiredState_INSTALLATION_DESIRED_STATE_STOPPED ||
		s.GetLifecycleState() == starportv1.InstallationLifecycleState_INSTALLATION_LIFECYCLE_STATE_FAILED {
		return nil, "", fmt.Errorf("%w, it is %s now", errEnded, word(s.GetLifecycleState()))
	}
	healthy := 0
	for _, p := range s.GetComponents() {
		switch p.GetHealth() {
		case starportv1.ComponentHealth_COMPONENT_HEALTH_HEALTHY:
			healthy++
		case starportv1.ComponentHealth_COMPONENT_HEALTH_DRAINING: // of the revision before
		default:
			return nil, fmt.Sprintf("the component %s is %s", clean(p.GetName()), word(p.GetHealth())), nil
		}
	}
	if healthy == 0 || s.GetLifecycleState() != starportv1.InstallationLifecycleState_INSTALLATION_LIFECYCLE_STATE_RUNNING {
		return nil, "the installation is " + word(s.GetLifecycleState()), nil
	}
	raw, err := json.Marshal(map[string]json.RawMessage{"operation": done.JSON, "status": status.JSON})
	return &Answer{JSON: raw, layOut: func([]byte) (*Text, error) {
		t, err := status.Text()
		if err == nil {
			t.Notes = append(t.Notes, "It is ready.")
		}
		return t, err
	}}, "", err
}
