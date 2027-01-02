// SPDX-License-Identifier: Apache-2.0

package sqlstore

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/Work-Fort/Starport/internal/domain"
)

// Advisories implements domain.InstallationStore.
func (s *Store) Advisories(ctx context.Context, source string) (domain.KnownAdvisories, error) {
	k, _, err := s.reader().advisories(ctx, source)
	return k, err
}

// KnownAdvisories implements domain.AdvisoryStore.
func (s *Store) KnownAdvisories(ctx context.Context, from domain.CatalogSource) (domain.KnownAdvisories, error) {
	k, url, err := s.reader().advisories(ctx, from.ID)
	if url != from.URL {
		k.ETag = ""
	}
	return k, err
}

// advisories also returns the address that they are from.
func (q querier) advisories(ctx context.Context, source string) (k domain.KnownAdvisories, url string, err error) {
	var checked int64
	err = notFound(q.row(ctx, `SELECT url, etag, checked_at FROM advisory_feeds WHERE source = ?`, source).Scan(&url, &k.ETag, &checked))
	if errors.Is(err, domain.ErrNotFound) {
		return k, "", nil
	}
	if err != nil {
		return k, "", err
	}
	k.CheckedAt = at(checked)
	k.Advisories, err = all(ctx, q, func(scan func(...any) error) (a domain.Advisory, err error) {
		var document string
		if err := scan(&document); err != nil {
			return a, err
		}
		return a, json.Unmarshal([]byte(document), &a)
	}, `SELECT document FROM advisories WHERE source = ? ORDER BY entry_kind, entry_id, advisory_id`, source)
	return k, url, err
}

// SaveAdvisories implements domain.AdvisoryStore.
func (s *Store) SaveAdvisories(ctx context.Context, from domain.CatalogSource, feed *domain.AdvisoryFeed, asked time.Time) error {
	return s.tx(ctx, func(q querier) error {
		if feed == nil {
			return q.exec(ctx, `UPDATE advisory_feeds SET checked_at = ? WHERE source = ? AND url = ?`, asked.UnixMilli(), from.ID, from.URL)
		}
		if err := q.exec(ctx, `DELETE FROM advisories WHERE source = ? AND EXISTS (SELECT 1 FROM advisory_feeds f WHERE f.source = ? AND f.url <> ?)`,
			from.ID, from.ID, from.URL); err != nil {
			return err
		}
		if err := q.exec(ctx, `INSERT INTO advisory_feeds (source, url, etag, checked_at) VALUES (?, ?, ?, ?)
			ON CONFLICT (source) DO UPDATE SET url = excluded.url, etag = excluded.etag, checked_at = excluded.checked_at`,
			from.ID, from.URL, feed.ETag, asked.UnixMilli()); err != nil {
			return err
		}
		for _, a := range feed.Advisories {
			document, err := json.Marshal(a)
			if err != nil {
				return err
			}
			if err := q.exec(ctx, `INSERT INTO advisories (source, entry_kind, entry_id, advisory_id, version, document) VALUES (?, ?, ?, ?, ?, ?)
				ON CONFLICT (source, entry_kind, entry_id, advisory_id) DO UPDATE SET version = excluded.version, document = excluded.document
				WHERE excluded.version > advisories.version`,
				from.ID, a.EntryKind, a.Entry, a.ID, int64(a.Version), string(document)); err != nil {
				return err
			}
		}
		return nil
	})
}

// AddAlert implements domain.AdvisoryStore.
func (s *Store) AddAlert(ctx context.Context, a domain.Alert) (added bool, err error) {
	err = s.tx(ctx, func(q querier) error {
		err := q.change(ctx, domain.ErrConflict, `INSERT INTO advisory_alerts (source, entry_kind, entry_id, advisory_id, installation_id, created_at)
			VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`, a.Source, a.Advisory.EntryKind, a.Advisory.Entry, a.Advisory.ID, a.Installation, now())
		added = err == nil
		if errors.Is(err, domain.ErrConflict) {
			return nil
		}
		return err
	})
	return added, err
}

// PresentInstallations implements domain.AdvisoryStore.
func (s *Store) PresentInstallations(ctx context.Context, after domain.InstallationID, limit int) ([]domain.Installation, error) {
	return all(ctx, s.reader(), scanInstallation, `SELECT `+installationColumns+` FROM installations
		WHERE id > ? AND uninstalled_at = 0 ORDER BY id LIMIT ?`, after, limit)
}

// LatestRevision implements domain.InstallationStore.
func (s *Store) LatestRevision(ctx context.Context, id domain.InstallationID) (domain.Revision, error) {
	return scanRevision(s.reader().row(ctx, `SELECT `+revisionColumns+` FROM revisions WHERE installation_id = ? ORDER BY sequence DESC LIMIT 1`, id).Scan)
}
