// SPDX-License-Identifier: Apache-2.0

package sqlstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/Work-Fort/Starport/internal/domain"
)

func scanEnrollment(scan func(...any) error) (e domain.Enrollment, err error) {
	var document string
	var bound domain.InstallationID
	if err := scan(&bound, &document); err != nil {
		return e, notFound(err)
	}
	err = json.Unmarshal([]byte(document), &e)
	e.BoundTo = bound
	return e, err
}

// ApplyOperator records what an operator allows, all or nothing. The project,
// slug, pin prefix and network of a bound enrollment can't change: things were
// made with them.
func (s *Store) ApplyOperator(ctx context.Context, o domain.Operator) error {
	if err := o.Check(); err != nil {
		return err
	}
	return s.tx(ctx, func(q querier) error {
		if o.Settings != nil {
			document, err := json.Marshal(o.Settings)
			if err != nil {
				return err
			}
			if err := q.exec(ctx, `INSERT INTO settings (id, document) VALUES (1, ?)
				ON CONFLICT (id) DO UPDATE SET document = excluded.document`, string(document)); err != nil {
				return err
			}
		}
		if o.Grants != nil {
			if err := q.exec(ctx, `DELETE FROM grants`); err != nil {
				return err
			}
		}
		for _, g := range o.Grants {
			if err := q.exec(ctx, `INSERT INTO grants (principal, project_id, installation_id, permission) VALUES (?, ?, ?, ?)
				ON CONFLICT DO NOTHING`, g.Principal, g.ProjectID, g.Installation, g.Permission); err != nil {
				return err
			}
		}
		if o.SecretGrants != nil {
			if err := q.exec(ctx, `DELETE FROM secret_grants`); err != nil {
				return err
			}
		}
		for _, g := range o.SecretGrants {
			if err := q.exec(ctx, `INSERT INTO secret_grants (principal, ref_id) VALUES (?, ?) ON CONFLICT DO NOTHING`,
				g.Principal, g.Ref); err != nil {
				return err
			}
		}
		for _, e := range o.Enrollments {
			if err := q.enroll(ctx, e); err != nil {
				return fmt.Errorf("enrollment %s: %w", e.ID, err)
			}
		}
		return nil
	})
}

func (q querier) enroll(ctx context.Context, e domain.Enrollment) error {
	others, err := all(ctx, q, scanEnrollment, `SELECT installation_id, document FROM enrollments`)
	if err != nil {
		return err
	}
	gone, err := all(ctx, q, scanText, `SELECT id FROM installations WHERE uninstalled_at <> 0`)
	if err != nil {
		return err
	}
	for _, o := range others {
		if o.ID == e.ID {
			e.BoundTo = o.BoundTo
		}
		if !slices.Contains(gone, string(o.BoundTo)) {
			if err := e.SharedSlot(o); err != nil {
				return err
			}
		}
		if err := e.Overlap(o); err != nil {
			return err
		}
		if o.ID != e.ID && o.BoundTo == "" && o.ProjectID == e.ProjectID && o.Slug == e.Slug {
			return fmt.Errorf("one for this project and slug %w: %s", domain.ErrConflict, o.ID)
		}
		if o.ID == e.ID && o.BoundTo != "" &&
			(o.ProjectID != e.ProjectID || o.Slug != e.Slug || o.PinPrefix != e.PinPrefix || o.NetworkCIDR != e.NetworkCIDR ||
				o.RestoreCIDR != "" && o.RestoreCIDR != e.RestoreCIDR) {
			return fmt.Errorf("project, slug, pin prefix and networks of a bound enrollment can't change: %w", domain.ErrInvalid)
		}
	}
	document, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if err := q.exec(ctx, `INSERT INTO enrollments (id, project_id, slug, document) VALUES (?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET project_id = excluded.project_id, slug = excluded.slug, document = excluded.document`,
		e.ID, e.ProjectID, e.Slug, string(document)); err != nil {
		return err
	}
	if e.BoundTo == "" || slices.Contains(gone, string(e.BoundTo)) {
		return nil
	}
	return q.putSlots(ctx, e)
}

// Settings implements domain.SettingsReader.
func (s *Store) Settings(ctx context.Context) (out domain.Settings, err error) {
	var document string
	if err := s.reader().row(ctx, `SELECT document FROM settings WHERE id = 1`).Scan(&document); err != nil {
		if errors.Is(notFound(err), domain.ErrNotFound) {
			err = errors.New("no operator has set them")
		}
		return out, fmt.Errorf("settings: %w: %w", domain.ErrUnavailable, err)
	}
	return out, json.Unmarshal([]byte(document), &out)
}

// Permissions implements domain.Authority.
func (s *Store) Permissions(ctx context.Context, who domain.Principal, project string, id domain.InstallationID) ([]domain.Permission, error) {
	return all(ctx, s.reader(), func(scan func(...any) error) (p domain.Permission, err error) { return p, scan(&p) },
		`SELECT permission FROM grants WHERE principal = ? AND project_id = ? AND installation_id IN ('', ?)`, who, project, id)
}

// MayUseSecret implements domain.Authority.
func (s *Store) MayUseSecret(ctx context.Context, who domain.Principal, ref string) (bool, error) {
	return s.reader().exists(ctx, `SELECT ref_id FROM secret_grants WHERE principal = ? AND ref_id = ?`, who, ref)
}

// Enrollment implements domain.EnrollmentReader.
func (s *Store) Enrollment(ctx context.Context, id string) (domain.Enrollment, error) {
	return scanEnrollment(s.reader().row(ctx, `SELECT installation_id, document FROM enrollments WHERE id = ?`, id).Scan)
}

// OpenEnrollment implements domain.EnrollmentReader.
func (s *Store) OpenEnrollment(ctx context.Context, project, slug string) (domain.Enrollment, error) {
	return s.reader().openEnrollment(ctx, project, slug)
}

func (q querier) openEnrollment(ctx context.Context, project, slug string) (domain.Enrollment, error) {
	return scanEnrollment(q.row(ctx, `SELECT installation_id, document FROM enrollments
		WHERE project_id = ? AND slug = ? AND installation_id = ''`, project, slug).Scan)
}
