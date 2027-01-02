// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"strings"
	"time"

	armoryv1 "github.com/Work-Fort/Proto/gen/go/workfort/armory/v1"

	"github.com/Work-Fort/Starport/internal/domain"
)

// toAdvisories has the advisories about one installation in the form of a catalog's feed. Its
// generated_at is when Starport last compared them with the catalog. Without that time it isn't
// known whether there are any, or any others: an empty list isn't a pass.
func toAdvisories(w domain.Warnings) *armoryv1.AdvisoryFeed {
	out := &armoryv1.AdvisoryFeed{SchemaVersion: 1}
	if !w.CheckedAt.IsZero() {
		out.GeneratedAt = w.CheckedAt.UTC().Format(time.RFC3339)
	}
	for _, a := range w.Found {
		to := &armoryv1.SecurityAdvisory{AdvisoryId: a.ID, AdvisoryVersion: a.Version, EntryId: a.Entry,
			Status:               armoryv1.AdvisoryStatus(armoryv1.AdvisoryStatus_value["ADVISORY_STATUS_"+strings.ToUpper(a.Status)]),
			EntryKind:            armoryv1.CatalogEntryKind(armoryv1.CatalogEntryKind_value["CATALOG_ENTRY_KIND_"+strings.ToUpper(a.EntryKind)]),
			Severity:             armoryv1.SecurityScanSeverity(armoryv1.SecurityScanSeverity_value["SECURITY_SCAN_SEVERITY_"+strings.ToUpper(a.Severity)]),
			AffectedEntryDigests: a.EntryDigests, AffectedContentDigests: a.ContentDigests,
			Summary: a.Summary, PublishedAt: a.PublishedAt, UpdatedAt: a.UpdatedAt}
		if a.FixedVersion != "" {
			to.FixedVersion = &a.FixedVersion
		}
		out.Advisories = append(out.Advisories, to)
	}
	return out
}
