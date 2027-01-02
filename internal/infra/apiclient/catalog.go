// SPDX-License-Identifier: Apache-2.0

package apiclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	armoryv1 "github.com/Work-Fort/Proto/gen/go/workfort/armory/v1"
	pylonv1 "github.com/Work-Fort/Proto/gen/go/workfort/pylon/v1"
	"github.com/Work-Fort/Proto/wire"

	"github.com/Work-Fort/Starport/internal/domain"
)

// Source is a catalog. The ID is that of Pylon, and empty if it isn't known.
type Source struct{ ID, Name, URL string }

// CatalogSources are the catalogs that the Fort approves. The client is one of Pylon.
func (c *Client) CatalogSources(ctx context.Context) ([]Source, error) {
	body, err := c.call(ctx, http.MethodGet, []string{"api", "catalog-sources"}, nil, nil, http.StatusOK)
	var refused *Error
	if errors.As(err, &refused) {
		return nil, fmt.Errorf("Pylon doesn't say which catalogs the Fort approves (HTTP %d). Check %s, and --token-file or --client-cert", refused.Status, c.flag) //nolint:staticcheck // a name
	}
	if err != nil {
		return nil, err
	}
	var in pylonv1.ListCatalogSourcesResponse
	if err := wire.Unmarshal(body, &in); err != nil {
		return nil, fmt.Errorf("the catalogs that the Fort approves can't be read: %s", clean(err.Error()))
	}
	var out []Source
	for _, s := range in.GetCatalogSources() {
		out = append(out, Source{s.GetId(), s.GetName(), s.GetUrl()})
	}
	return out, nil
}

// App is an app in a catalog.
type App struct {
	Source Source
	Entry  *armoryv1.CatalogApp
}

// Search returns the apps of a catalog that have every word of the query somewhere.
func Search(from Source, catalog *armoryv1.Catalog, query string) []App {
	var out []App
	for _, a := range catalog.GetApps() {
		all := strings.ToLower(strings.Join(append([]string{a.GetId(), a.GetName(), a.GetLabel(), a.GetTagline(), a.GetDescription(),
			a.GetCategory(), a.GetAuthor().GetName()}, a.GetTags()...), "\n"))
		fits := true
		for _, word := range strings.Fields(strings.ToLower(query)) {
			fits = fits && strings.Contains(all, word)
		}
		if fits {
			out = append(out, App{from, a})
		}
	}
	return out
}

// Find returns the app with an ID.
func Find(from Source, catalog *armoryv1.Catalog, id string) (App, bool) {
	for _, a := range catalog.GetApps() {
		if a.GetId() == id {
			return App{from, a}, true
		}
	}
	return App{}, false
}

type appJSON struct {
	CatalogID  string          `json:"catalog_id,omitempty"`
	CatalogURL string          `json:"catalog_url"`
	App        json.RawMessage `json:"app"`
}

func (a App) wire() (appJSON, error) {
	raw, err := wire.Marshal(a.Entry)
	return appJSON{a.Source.ID, a.Source.URL, raw}, err
}

// Found lists apps.
func Found(apps []App) (*Answer, error) {
	all := struct {
		Apps []appJSON `json:"apps"`
	}{[]appJSON{}}
	for _, a := range apps {
		one, err := a.wire()
		if err != nil {
			return nil, err
		}
		all.Apps = append(all.Apps, one)
	}
	raw, err := json.Marshal(all)
	return &Answer{JSON: raw, layOut: func([]byte) (*Text, error) {
		t := &Text{}
		t.list("apps", "", []string{"ID", "NAME", "VERSION", "CATEGORY", "CATALOG", "ABOUT"}, rows(apps, func(a App) []string {
			return []string{a.Entry.GetId(), a.Entry.GetLabel(), a.Entry.GetVersion(), a.Entry.GetCategory(), a.Source.label(), a.Entry.GetTagline()}
		}))
		return t, nil
	}}, err
}

func (s Source) label() string {
	if s.ID != "" {
		return s.ID
	}
	return s.URL
}

// Show has all that matters for an installation of the app.
func (a App) Show() (*Answer, error) {
	one, err := a.wire()
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(one)
	return &Answer{JSON: raw, layOut: func([]byte) (*Text, error) { return a.text(), nil }}, err
}

func (a App) text() *Text {
	t, e := &Text{}, a.Entry
	release := e.GetReleaseArtifacts()
	t.details("ID", e.GetId(), "Name", e.GetLabel(), "Version", e.GetVersion(), "About", e.GetTagline(), "Category", e.GetCategory(),
		"Tags", strings.Join(e.GetTags(), ", "), "Author", e.GetAuthor().GetName(), "License", e.GetLicense(), "Source", e.GetRepoUrl(), "Docs", e.GetDocsUrl(),
		"Catalog", a.Source.label(), "Entry digest", e.GetEntryDigest(), "Release", release.GetReleaseId(), "Port", fmt.Sprint(e.GetContainer().GetPort()),
		"Security check", securityCheck(e.GetSecurityScan()), "Checked", e.GetSecurityScan().GetScannedAt())
	t.findings(e.GetSecurityScan())
	t.section("Images", []string{"PLATFORM", "SIZE", "DIGEST"}, rows(release.GetPlatforms(), func(p *armoryv1.ReleaseArtifactPlatform) []string {
		return []string{p.GetPlatform(), size(p.GetTotalSizeBytes()), p.GetPlatformManifestDigest()}
	}))
	t.section("Variables", []string{"NAME", "NEEDED", "SECRET", "DEFAULT", "ABOUT"}, rows(e.GetContainer().GetEnv(), func(v *armoryv1.CatalogEnvVar) []string {
		return []string{v.GetName(), yes(v.GetRequired()), yes(isSecret(v)), v.GetDefault(), v.GetDescription()}
	}))
	t.section("Volumes", []string{"NAME", "PATH", "KIND", "NEEDED", "ABOUT"}, rows(e.GetContainer().GetVolumes(), func(v *armoryv1.CatalogVolume) []string {
		return []string{v.GetName(), v.GetMountPath(), v.GetKind(), yes(!optional(v)), v.GetDescription()}
	}))
	if e.GetSecurityScan().GetInstallsPaused() {
		t.Notes = append(t.Notes, domain.ProblemInstallsPaused)
	}
	if len(release.GetPlatforms()) == 0 {
		t.Notes = append(t.Notes, "The catalog delivers no image of this app, so it can't be installed.")
	}
	return t
}
