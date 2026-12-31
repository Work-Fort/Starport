// SPDX-License-Identifier: Apache-2.0

package apiclient

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	armoryv1 "github.com/Work-Fort/Proto/gen/go/workfort/armory/v1"
	starportv1 "github.com/Work-Fort/Proto/gen/go/workfort/starport/v1"
	"github.com/Work-Fort/Proto/wire"
	"google.golang.org/protobuf/proto"
)

// fixture returns the app of a release in the catalog of Proto's contract tests.
func fixture(t *testing.T, release string) App {
	t.Helper()
	raw, err := os.ReadFile("testdata/armory_catalog.json")
	if err != nil {
		t.Fatal(err)
	}
	var c armoryv1.Catalog
	if err := wire.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	for _, a := range c.GetApps() {
		if a.GetReleaseArtifacts().GetReleaseId() == release {
			return App{Source{ID: "cat_1"}, a}
		}
	}
	t.Fatalf("no release %s", release)
	return App{}
}

func plain() Inputs { return Inputs{Repository: "repo_1", Cores: 1, MemoryMiB: 256} }

func TestInstallOfTheContractFixture(t *testing.T) {
	app := fixture(t, "rel_minimal_1")
	change, notes, err := Install("prj_1", app, plain())
	if err != nil || len(notes) > 0 {
		t.Fatal(notes, err)
	}
	image := app.Entry.GetReleaseArtifacts().GetPlatforms()[0].GetPlatformManifestDigest()
	want := &starportv1.CreateInstallationRequest{Slug: "example-app", DisplayName: "Example App",
		Release: &starportv1.ReleaseSpec{
			Components: []*starportv1.ComponentSpec{{Name: "example-app", Role: starportv1.ComponentRole_COMPONENT_ROLE_FRONT,
				Image:     &starportv1.ImageRef{FactoryRepositoryId: "repo_1", Digest: image},
				Ports:     []*starportv1.ComponentPort{{Name: "http", Port: 8080, Protocol: starportv1.PortProtocol_PORT_PROTOCOL_HTTP, Publishable: true}},
				Readiness: &starportv1.ReadinessProbe{PortName: "http", Path: "/ui/health"}, Resources: &starportv1.ResourceLimits{Cores: 1, MemoryMib: 256}}},
			CatalogSource: &starportv1.CatalogSourceRef{CatalogId: "cat_1", EntryId: "example-app", EntryVersion: "0.1.0", EntryDigest: app.Entry.GetEntryDigest()}},
		ArtifactImports: []*starportv1.CatalogArtifactImportIntent{{CatalogId: "cat_1", EntryId: "example-app", ReleaseId: "rel_minimal_1", EntryDigest: app.Entry.GetEntryDigest(),
			Platform: "linux/amd64", PlatformManifestDigest: image, TargetImageRepoId: "repo_1", SourceIndexDigest: app.Entry.GetReleaseArtifacts().GetSourceIndexDigest()}}}
	if !proto.Equal(change.body, want) {
		t.Errorf("got  %v\nwant %v", change.body, want)
	}
}

// TestInstallSaysAllThatIsMissing: one error has everything, and nothing is guessed.
func TestInstallSaysAllThatIsMissing(t *testing.T) {
	_, _, err := Install("prj_1", App{Entry: fixture(t, "rel_example_1").Entry}, Inputs{Cores: 1, MemoryMiB: 1})
	if err == nil {
		t.Fatal("it worked")
	}
	for _, want := range []string{"Nothing was sent", "--catalog-id is needed", "--image-repo is needed", "--platform is needed", "linux/amd64, linux/arm64", "volume data",
		"directory of the host at /library", "--env OIDC_ISSUER=<value> is needed", "for=MEDIA_SIGNING_KEY"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q isn't in\n%v", want, err)
		}
	}
	if strings.Contains(err.Error(), "extras") {
		t.Errorf("an optional volume is demanded:\n%v", err)
	}
}

func TestInstallRefusesWhatItCannotRepresent(t *testing.T) {
	yes, no := true, false
	text := func(s string) *string { return &s }
	env := func(v *armoryv1.CatalogEnvVar) func(*armoryv1.CatalogApp, *Inputs) {
		return func(a *armoryv1.CatalogApp, _ *Inputs) { a.Container.Env = []*armoryv1.CatalogEnvVar{v} }
	}
	volume := func(v *armoryv1.CatalogVolume) func(*armoryv1.CatalogApp, *Inputs) {
		return func(a *armoryv1.CatalogApp, _ *Inputs) { a.Container.Volumes = []*armoryv1.CatalogVolume{v} }
	}
	for name, c := range map[string]struct {
		change func(a *armoryv1.CatalogApp, in *Inputs)
		want   string // empty if it works
	}{
		"data volume":                {volume(&armoryv1.CatalogVolume{Name: "v", MountPath: "/v", Kind: "data"}), "volume v"},
		"data volume, not required":  {volume(&armoryv1.CatalogVolume{Name: "v", MountPath: "/v", Kind: "data", Required: &no}), "volume v"},
		"bind, required by default":  {volume(&armoryv1.CatalogVolume{Name: "v", MountPath: "/v", Kind: "bind"}), "directory of the host"},
		"bind, required":             {volume(&armoryv1.CatalogVolume{Name: "v", MountPath: "/v", Kind: "bind", Required: &yes}), "directory of the host"},
		"bind, optional":             {volume(&armoryv1.CatalogVolume{Name: "v", MountPath: "/v", Kind: "bind", Required: &no}), ""},
		"unknown kind":               {volume(&armoryv1.CatalogVolume{Name: "v", MountPath: "/v", Kind: "new", Required: &no}), "volume v"},
		"required variable":          {env(&armoryv1.CatalogEnvVar{Name: "A", Required: &yes}), "--env A"},
		"optional variable":          {env(&armoryv1.CatalogEnvVar{Name: "A"}), ""},
		"placeholder, optional":      {env(&armoryv1.CatalogEnvVar{Name: "A", Default: text("x ${WORKFORT_OIDC_JWKS_URL}")}), "--env A"},
		"other dollar signs":         {env(&armoryv1.CatalogEnvVar{Name: "A", Default: text("${HOME}")}), ""},
		"secret":                     {env(&armoryv1.CatalogEnvVar{Name: "A", Required: &yes, Secret: &yes}), "for=A"},
		"secret with public default": {env(&armoryv1.CatalogEnvVar{Name: "A", Secret: &yes, Default: text("changeme")}), "for=A"},
		"optional secret":            {env(&armoryv1.CatalogEnvVar{Name: "A", Secret: &yes}), ""},
		"generated":                  {env(&armoryv1.CatalogEnvVar{Name: "A", Generate: text("random32")}), "for=A"},
		"secret as a variable": {func(a *armoryv1.CatalogApp, in *Inputs) {
			a.Container.Env = []*armoryv1.CatalogEnvVar{{Name: "A", Secret: &yes}}
			in.Env = []string{"A=hunter2"}
		}, "A is a secret"},
		"required but empty": {func(a *armoryv1.CatalogApp, in *Inputs) {
			a.Container.Env = []*armoryv1.CatalogEnvVar{{Name: "A", Required: &yes, Default: text("x")}}
			in.Env = []string{"A="}
		}, "--env A"},
		"variable without a value": {func(_ *armoryv1.CatalogApp, in *Inputs) { in.Env = []string{"hunter2"} }, "want NAME=value"},
		"variable twice":           {func(_ *armoryv1.CatalogApp, in *Inputs) { in.Env = []string{"A=1", "A=2"} }, "A is there twice"},
		"file for nothing": {func(_ *armoryv1.CatalogApp, in *Inputs) {
			in.SecretFiles = []string{"filename=a,ref_id=b,version=c,for=A"}
		}, "no secret variable A"},
		"file without version": {func(_ *armoryv1.CatalogApp, in *Inputs) { in.SecretFiles = []string{"filename=a,ref_id=b"} }, "are needed"},
		"file with a path":     {func(_ *armoryv1.CatalogApp, in *Inputs) { in.SecretFiles = []string{"/home/me/key"} }, "want filename"},
		"file with a mode": {func(_ *armoryv1.CatalogApp, in *Inputs) {
			in.SecretFiles = []string{"filename=a,ref_id=b,version=c,mode=rw"}
		}, "mode isn't a number"},
		"no image":        {func(a *armoryv1.CatalogApp, _ *Inputs) { a.ReleaseArtifacts = nil }, "no image"},
		"no entry digest": {func(a *armoryv1.CatalogApp, _ *Inputs) { a.EntryDigest = nil }, "no digest"},
		"a tag as the digest": {func(a *armoryv1.CatalogApp, _ *Inputs) {
			a.ReleaseArtifacts.Platforms[0].PlatformManifestDigest = "0.1.0"
		}, "doesn't pin"},
		"the index as the image": {func(a *armoryv1.CatalogApp, _ *Inputs) {
			a.ReleaseArtifacts.Platforms[0].PlatformManifestDigest = a.ReleaseArtifacts.GetSourceIndexDigest()
		}, "doesn't pin"},
		"no port": {func(a *armoryv1.CatalogApp, _ *Inputs) { a.Container.Port = 70000 }, "port"},
	} {
		t.Run(name, func(t *testing.T) {
			app, in := fixture(t, "rel_minimal_1"), plain()
			c.change(app.Entry, &in)
			_, _, err := Install("prj_1", app, in)
			if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
				t.Errorf("got %v, want %q", err, c.want)
			}
			if err != nil && strings.Contains(err.Error(), "hunter2") {
				t.Errorf("the error has a value: %v", err)
			}
		})
	}
}

// TestReadyNeedsHealthyComponents: an operation that succeeded isn't enough, and a gateway
// that gives no answer for a while doesn't end the wait.
func TestReadyNeedsHealthyComponents(t *testing.T) {
	status := func(state, health string) string {
		return `{"installation_id":"spi_1","lifecycle_state":"INSTALLATION_LIFECYCLE_STATE_` + state + `","components":[{"name":"web","health":"COMPONENT_HEALTH_` + health + `"}]}`
	}
	for name, c := range map[string]struct {
		statuses []string // the last one stays; an empty one is a 502
		want     string   // empty if it becomes ready
	}{
		"in the end":       {[]string{status("INSTALLING", "STARTING"), "", status("RUNNING", "UNHEALTHY"), status("RUNNING", "HEALTHY")}, ""},
		"never healthy":    {[]string{status("RUNNING", "UNHEALTHY")}, "web is unhealthy"},
		"unknown":          {[]string{status("RUNNING", "UNKNOWN")}, "web is unknown"},
		"no components":    {[]string{`{"lifecycle_state":"INSTALLATION_LIFECYCLE_STATE_RUNNING"}`}, "isn't ready"},
		"failed":           {[]string{status("FAILED", "STOPPED")}, "it is failed now"},
		"stopped meantime": {[]string{`{"desired_state":"INSTALLATION_DESIRED_STATE_STOPPED","lifecycle_state":"INSTALLATION_LIFECYCLE_STATE_STOPPED"}`}, "it is stopped now"},
	} {
		t.Run(name, func(t *testing.T) {
			n := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, "/operations/") {
					_, _ = io.WriteString(w, `{"operation_id":"spo_1","state":"OPERATION_STATE_SUCCEEDED"}`)
					return
				}
				answer := c.statuses[min(n, len(c.statuses)-1)]
				n++
				if answer == "" {
					w.WriteHeader(http.StatusBadGateway)
				}
				_, _ = io.WriteString(w, answer)
			}))
			defer server.Close()
			client, err := New(Config{URL: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			patience := 200 * time.Millisecond
			if c.want == "" {
				patience = time.Minute
			}
			ctx, cancel := context.WithTimeout(t.Context(), patience)
			defer cancel()
			answer, err := client.Ready(ctx, Accepted{Ref{"prj_1", "spi_1"}, "spo_1"}, time.Millisecond)
			if c.want == "" && (err != nil || !strings.Contains(string(answer.JSON), "HEALTHY")) || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
				t.Errorf("got %v, want %q", err, c.want)
			}
		})
	}
}
