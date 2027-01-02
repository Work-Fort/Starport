// SPDX-License-Identifier: Apache-2.0

package armory

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	armoryv1 "github.com/Work-Fort/Proto/gen/go/workfort/armory/v1"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/Work-Fort/Starport/internal/domain"
)

// beside returns the address of something that an Armory serves next to its catalog.
func beside(catalog, path string) (string, error) {
	u, err := url.Parse(catalog)
	if err == nil {
		u, err = u.Parse(path)
	}
	if err != nil {
		return "", fmt.Errorf("the address of the catalog is %w", domain.ErrInvalid) // the cause quotes it
	}
	return u.String(), nil
}

// Paused implements domain.Catalogs. It asks the Armory itself, since a cache can have an older
// catalog. One that is only a file doesn't have the address, and only then the catalog counts.
func (c *Client) Paused(ctx context.Context, from domain.CatalogSource, entry string) (bool, error) {
	address, err := beside(from.URL, "api/v1/apps/"+url.PathEscape(entry))
	if err != nil {
		return false, err
	}
	in, _, err := c.ask(ctx, address, http.Header{"Cache-Control": {"no-cache"}})
	if errors.Is(err, domain.ErrNotFound) {
		release, err := c.Release(ctx, from, entry)
		return release.Paused, err
	}
	if err != nil {
		return false, fmt.Errorf("the app at the Armory: %w", err)
	}
	out := &armoryv1.GetAppResponse{}
	if err := read(in, out); err != nil || out.GetApp().GetApp().GetId() != entry {
		return false, fmt.Errorf("the app at the Armory can't be read: %w", domain.ErrUnavailable)
	}
	return out.GetApp().GetApp().GetSecurityScan().GetInstallsPaused(), nil
}

// Advisories implements domain.AdvisoryFeeds.
func (c *Client) Advisories(ctx context.Context, from domain.CatalogSource, etag string) (*domain.AdvisoryFeed, error) {
	address, err := beside(from.URL, "advisories.json")
	if err != nil {
		return nil, err
	}
	header := http.Header{}
	if etag != "" {
		header.Set("If-None-Match", etag)
	}
	in, answer, err := c.ask(ctx, address, header)
	if errors.Is(err, errUnchanged) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("advisories: %w", err)
	}
	feed := &armoryv1.AdvisoryFeed{}
	if err := read(in, feed); err != nil || feed.GetSchemaVersion() != 1 {
		return nil, fmt.Errorf("the advisories can't be read: %w", domain.ErrUnavailable)
	}
	out := &domain.AdvisoryFeed{ETag: answer.Get("ETag")}
	for _, a := range feed.GetAdvisories() {
		out.Advisories = append(out.Advisories, domain.Advisory{ID: a.GetAdvisoryId(), Version: a.GetAdvisoryVersion(), Status: name(a.GetStatus()),
			EntryKind: name(a.GetEntryKind()), Entry: a.GetEntryId(), EntryDigests: a.GetAffectedEntryDigests(),
			ContentDigests: a.GetAffectedContentDigests(), Severity: name(a.GetSeverity()), Summary: a.GetSummary(),
			PublishedAt: a.GetPublishedAt(), UpdatedAt: a.GetUpdatedAt(), FixedVersion: a.GetFixedVersion()})
	}
	return out, nil
}

// name is a value without the prefix of its type, in lower case, or empty if it isn't known.
func name(e protoreflect.Enum) string {
	values := e.Descriptor().Values()
	v := values.ByNumber(e.Number())
	if v == nil || e.Number() == 0 {
		return ""
	}
	prefix := strings.TrimSuffix(string(values.ByNumber(0).Name()), "UNSPECIFIED")
	return strings.ToLower(strings.TrimPrefix(string(v.Name()), prefix))
}
