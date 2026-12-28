// SPDX-License-Identifier: Apache-2.0

package sqlstore

import (
	"context"
	"time"

	"github.com/Work-Fort/Starport/internal/domain"
)

const (
	unitColumns = `installation_id, generation, component, revision_id, name, resource_id, health, secrets_missing, restarts, created_at, started_at`
	pinColumns  = `installation_id, subject, name, purpose, repository_id, digest, revision, keep_until`
)

// since is at, with 0 as no time.
func since(ms int64) time.Time {
	if ms == 0 {
		return time.Time{}
	}
	return at(ms)
}

func millis(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

func scanUnit(scan func(...any) error) (u domain.Unit, err error) {
	var created, started int64
	err = scan(&u.InstallationID, &u.Generation, &u.Component, &u.Revision, &u.Name, &u.ResourceID, &u.Health,
		&u.SecretsMissing, &u.Restarts, &created, &started)
	u.CreatedAt, u.StartedAt = at(created), since(started)
	return u, notFound(err)
}

func scanPin(scan func(...any) error) (p domain.Pin, err error) {
	var until int64
	err = scan(&p.InstallationID, &p.Subject, &p.Name, &p.Purpose, &p.Image.Repository, &p.Image.Digest, &p.Revision, &until)
	p.KeepUntil = since(until)
	return p, notFound(err)
}

// Units implements domain.InstallationReader.
func (s *Store) Units(ctx context.Context, id domain.InstallationID) ([]domain.Unit, error) {
	return all(ctx, s.reader(), scanUnit, `SELECT `+unitColumns+` FROM units WHERE installation_id = ? ORDER BY generation, component`, id)
}

// Pins implements domain.InstallationReader.
func (s *Store) Pins(ctx context.Context, id domain.InstallationID) ([]domain.Pin, error) {
	return s.reader().pins(ctx, id)
}

func (q querier) pins(ctx context.Context, id domain.InstallationID) ([]domain.Pin, error) {
	return all(ctx, q, scanPin, `SELECT `+pinColumns+` FROM pins WHERE installation_id = ?
		ORDER BY subject, name, purpose, repository_id`, id)
}

// CheckOpen implements domain.RuntimeStore.
func (s *Store) CheckOpen(ctx context.Context, id domain.OperationID) error {
	_, err := s.reader().open(ctx, id)
	return err
}

// AddUnit implements domain.RuntimeStore.
func (s *Store) AddUnit(ctx context.Context, op domain.OperationID, u domain.Unit) (out domain.Unit, err error) {
	err = s.tx(ctx, func(q querier) error {
		if _, err := q.open(ctx, op); err != nil {
			return err
		}
		if err := q.exec(ctx, `INSERT INTO units (`+unitColumns+`) VALUES (?, ?, ?, ?, ?, '', ?, FALSE, 0, ?, 0) ON CONFLICT DO NOTHING`,
			u.InstallationID, u.Generation, u.Component, u.Revision, u.Name, domain.UnitStarting, now()); err != nil {
			return err
		}
		out, err = scanUnit(q.row(ctx, `SELECT `+unitColumns+` FROM units WHERE installation_id = ? AND generation = ? AND component = ?`,
			u.InstallationID, u.Generation, u.Component).Scan)
		return err
	})
	return out, err
}

// SaveUnit implements domain.RuntimeStore.
func (s *Store) SaveUnit(ctx context.Context, u domain.Unit) error {
	return s.tx(ctx, func(q querier) error {
		return q.exec(ctx, `UPDATE units SET resource_id = ?, health = ?, secrets_missing = ?, restarts = ?, started_at = ?
			WHERE installation_id = ? AND generation = ? AND component = ?`,
			u.ResourceID, u.Health, u.SecretsMissing, u.Restarts, millis(u.StartedAt), u.InstallationID, u.Generation, u.Component)
	})
}

// RemoveUnit implements domain.RuntimeStore.
func (s *Store) RemoveUnit(ctx context.Context, u domain.Unit) error {
	return s.tx(ctx, func(q querier) error {
		return q.exec(ctx, `DELETE FROM units WHERE installation_id = ? AND generation = ? AND component = ?`,
			u.InstallationID, u.Generation, u.Component)
	})
}

// SavePin implements domain.RuntimeStore.
func (s *Store) SavePin(ctx context.Context, p domain.Pin) error {
	return s.tx(ctx, func(q querier) error {
		return q.exec(ctx, `INSERT INTO pins (`+pinColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (installation_id, subject, name, purpose, repository_id)
			DO UPDATE SET digest = excluded.digest, revision = excluded.revision, keep_until = excluded.keep_until`,
			p.InstallationID, p.Subject, p.Name, p.Purpose, p.Image.Repository, p.Image.Digest, p.Revision, millis(p.KeepUntil))
	})
}

// RemovePin implements domain.RuntimeStore.
func (s *Store) RemovePin(ctx context.Context, p domain.Pin) error {
	return s.tx(ctx, func(q querier) error {
		return q.exec(ctx, `DELETE FROM pins WHERE installation_id = ? AND subject = ? AND name = ? AND purpose = ? AND repository_id = ?`,
			p.InstallationID, p.Subject, p.Name, p.Purpose, p.Image.Repository)
	})
}

// SettledInstallations implements domain.InstallationLister.
func (s *Store) SettledInstallations(ctx context.Context, after domain.InstallationID, limit int) ([]domain.InstallationID, error) {
	return all(ctx, s.reader(), func(scan func(...any) error) (id domain.InstallationID, err error) { return id, scan(&id) },
		`SELECT id FROM installations WHERE id > ? AND NOT EXISTS (
			SELECT 1 FROM operations WHERE installation_id = installations.id AND status IN `+openStatuses+`)
			ORDER BY id LIMIT ?`, after, limit)
}
