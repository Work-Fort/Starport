// SPDX-License-Identifier: Apache-2.0

package domain

import (
	"slices"
	"time"
)

// Provenance says which catalog entry an installation came from, and what it runs. Only
// digests count: a version is for display, and is never compared.
type Provenance struct {
	Source      string // ID of the catalog in Pylon
	Entry       string
	Version     string
	EntryDigest string
	Contents    []string // digests of the images
}

// Provenance returns where the release came from, as far as that was recorded.
func (r Release) Provenance() Provenance {
	var p Provenance
	if c := r.Catalog; c != nil {
		p = Provenance{Source: c.ID, Entry: c.Entry, Version: c.Version, EntryDigest: c.Digest}
	}
	for _, c := range r.Components {
		if !slices.Contains(p.Contents, c.Image.Digest) {
			p.Contents = append(p.Contents, c.Image.Digest)
		}
	}
	return p
}

// Recorded reports whether enough is known to say that no advisory is about it. Otherwise
// it is unknown, which is never safe.
func (p Provenance) Recorded() bool { return p.Source != "" && digestRE.MatchString(p.EntryDigest) }

// WithProvenance returns the release with the catalog entry that the imports came from, if
// the request didn't name it and it is the same for all of them.
func (r Release) WithProvenance(imports []ArtifactImport) Release {
	if r.Catalog != nil || len(imports) == 0 {
		return r
	}
	from := imports[0]
	if slices.ContainsFunc(imports, func(a ArtifactImport) bool {
		return a.Catalog != from.Catalog || a.Entry != from.Entry || a.EntryDigest != from.EntryDigest
	}) {
		return r
	}
	r.Catalog = &Catalog{ID: from.Catalog, Entry: from.Entry, Digest: from.EntryDigest}
	return r
}

// Advisory is a known problem in an entry of a catalog. The names of its status, kind and
// severity are those of Work-Fort/Proto without their prefix, in lower case, and empty if
// they aren't known here.
type Advisory struct {
	ID             string   `json:"id"`
	Version        uint32   `json:"version"`
	Status         string   `json:"status,omitempty"`
	EntryKind      string   `json:"entry_kind,omitempty"`
	Entry          string   `json:"entry"`
	EntryDigests   []string `json:"entry_digests,omitempty"`
	ContentDigests []string `json:"content_digests,omitempty"`
	Severity       string   `json:"severity,omitempty"`
	Summary        string   `json:"summary,omitempty"`
	PublishedAt    string   `json:"published_at,omitempty"`
	UpdatedAt      string   `json:"updated_at,omitempty"`
	FixedVersion   string   `json:"fixed_version,omitempty"`
}

// AdvisoryWithdrawn is the only status that ends a warning. One that has a fix, or that the
// catalog accepts, is still about what is installed.
const AdvisoryWithdrawn = "withdrawn"

// Affects reports whether the advisory is about something from the catalog that has it.
// The entry doesn't matter: the same image can be in several.
func (a Advisory) Affects(p Provenance) bool {
	return a.Status != AdvisoryWithdrawn && (slices.Contains(a.EntryDigests, p.EntryDigest) ||
		slices.ContainsFunc(p.Contents, func(d string) bool { return slices.Contains(a.ContentDigests, d) }))
}

// AdvisoryFeed is what a catalog says about everything that it ever published.
type AdvisoryFeed struct {
	ETag       string
	Advisories []Advisory
}

// KnownAdvisories is what Starport keeps of a catalog's feed.
type KnownAdvisories struct {
	// ETag is that of the feed at the present address of the catalog, or empty.
	ETag string
	// CheckedAt is when the catalog last said that this is all. It is zero if it never did.
	CheckedAt  time.Time
	Advisories []Advisory
}

// Warnings are the advisories about one installation.
type Warnings struct {
	// CheckedAt is zero if it isn't known whether there are others: where the installation
	// came from wasn't recorded, or its catalog has never said anything.
	CheckedAt time.Time
	Found     []Advisory
}

// Warn compares an installation with what is known of its catalog.
func (k KnownAdvisories) Warn(p Provenance) Warnings {
	var w Warnings
	if p.Source == "" {
		return w
	}
	for _, a := range k.Advisories {
		if a.Affects(p) {
			w.Found = append(w.Found, a)
		}
	}
	if p.Recorded() || len(w.Found) > 0 {
		w.CheckedAt = k.CheckedAt
	}
	return w
}

// Alert is that an advisory is about an installation. There is one for each pair.
type Alert struct {
	Source       string
	Advisory     Advisory
	Installation InstallationID
}
