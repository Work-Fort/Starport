// SPDX-License-Identifier: Apache-2.0

package sqlstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/Work-Fort/Starport/internal/domain"
)

const databaseColumns = `id, installation_id, project_id, state, spec, network, quarantine, previous_image, drive, epoch, writer, ready,
	pending_version, last_backup_at, created_at, updated_at`

func scanDatabase(scan func(...any) error) (d domain.Database, err error) {
	var spec, previous string
	var backup, created, updated int64
	if err := scan(&d.ID, &d.InstallationID, &d.ProjectID, &d.State, &spec, &d.Network, &d.Quarantine, &previous, &d.Drive,
		&d.Epoch, &d.Writer, &d.Ready, &d.Pending, &backup, &created, &updated); err != nil {
		return d, notFound(err)
	}
	d.LastBackupAt, d.CreatedAt, d.UpdatedAt = since(backup), at(created), at(updated)
	return d, errors.Join(json.Unmarshal([]byte(spec), &d.Spec), json.Unmarshal([]byte(previous), &d.PreviousImage))
}

func scanText(scan func(...any) error) (text string, err error) { return text, scan(&text) }

// database returns the database where a condition holds, with what other tables
// have of it.
func (q querier) database(ctx context.Context, where string, arg any) (domain.Database, error) {
	d, err := scanDatabase(q.row(ctx, `SELECT `+databaseColumns+` FROM databases WHERE `+where, arg).Scan)
	if err != nil {
		return d, fmt.Errorf("database of %v: %w", arg, err)
	}
	return q.details(ctx, d)
}

func (q querier) details(ctx context.Context, d domain.Database) (_ domain.Database, err error) {
	if d.Retired, err = all(ctx, q, scanText,
		`SELECT version FROM retired_credentials WHERE database_id = ? ORDER BY retired_at, version`, d.ID); err != nil {
		return d, err
	}
	d.RetainedDrives, err = all(ctx, q, scanText,
		`SELECT drive FROM database_drives WHERE installation_id = ? AND retained_at <> 0 ORDER BY retained_at, name`, d.InstallationID)
	return d, err
}

// Database implements domain.DatabaseStore.
func (s *Store) Database(ctx context.Context, id domain.InstallationID) (domain.Database, error) {
	return s.reader().database(ctx, `installation_id = ?`, id)
}

// Databases implements domain.DatabaseStore.
func (s *Store) Databases(ctx context.Context) ([]domain.Database, error) {
	found, err := all(ctx, s.reader(), scanDatabase, `SELECT `+databaseColumns+` FROM databases WHERE state <> 'retained' ORDER BY id`)
	for i := range found {
		if err == nil {
			found[i], err = s.reader().details(ctx, found[i])
		}
	}
	return found, err
}

// EnsureDatabase implements domain.DatabaseStore.
func (s *Store) EnsureDatabase(ctx context.Context, n domain.NewDatabase) (d domain.Database, err error) {
	spec, err := n.Spec.Normalize()
	if err != nil {
		return d, err
	}
	if n.Network == "" || n.Quarantine == "" || n.Network == n.Quarantine {
		return d, fmt.Errorf("a database needs a private network, and another one to restore on: %w", domain.ErrInvalid)
	}
	text, err := json.Marshal(spec)
	if err != nil {
		return d, err
	}
	err = s.tx(ctx, func(q querier) error {
		i, err := q.installation(ctx, n.InstallationID)
		if err != nil {
			return err
		}
		if i.UninstallRequested {
			return domain.ErrUninstalled
		}
		ms := now()
		d, err = q.database(ctx, `installation_id = ?`, i.ID)
		switch {
		case errors.Is(err, domain.ErrNotFound):
			id := domain.DatabaseID(newID("spd"))
			if err := q.exec(ctx, `INSERT INTO databases (id, installation_id, project_id, state, spec, network, quarantine, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, id, i.ID, i.ProjectID, domain.DatabaseProvisioning, string(text), n.Network, n.Quarantine, ms, ms); err != nil {
				return err
			}
			if err := q.exec(ctx, `INSERT INTO database_drives (installation_id, name) VALUES (?, 'data')`, i.ID); err != nil {
				return err
			}
		case err != nil:
			return err
		case n.Network != d.Network || n.Quarantine != d.Quarantine:
			return fmt.Errorf("the networks of a database don't change: %w", domain.ErrInvalid)
		case spec == d.Spec:
			return nil
		default:
			if err := d.CheckRelease(spec); err != nil {
				return err
			}
			policy := d.Spec
			policy.Backup = spec.Backup
			if spec == policy { // nothing that the instance is made of
				if err := q.exec(ctx, `UPDATE databases SET spec = ?, updated_at = ? WHERE id = ?`, string(text), ms, d.ID); err != nil {
					return err
				}
				break
			}
			if err := q.noTask(ctx, i.ID); err != nil {
				return err
			}
			previous := d.PreviousImage
			if spec.Image != d.Spec.Image {
				previous = d.Spec.Image
			}
			image, err := json.Marshal(previous)
			if err != nil {
				return err
			}
			if err := q.exec(ctx, `UPDATE databases SET spec = ?, previous_image = ?, epoch = epoch + 1, updated_at = ? WHERE id = ?`,
				string(text), string(image), ms, d.ID); err != nil {
				return err
			}
		}
		d, err = q.database(ctx, `installation_id = ?`, i.ID)
		return err
	})
	if err != nil {
		return domain.Database{}, fmt.Errorf("ensure database: %w", err)
	}
	return d, nil
}

// SetDrive implements domain.DatabaseStore.
func (s *Store) SetDrive(ctx context.Context, id domain.DatabaseID, drive string) error {
	return s.tx(ctx, func(q querier) error {
		d, err := q.database(ctx, `id = ?`, id)
		if err != nil {
			return err
		}
		if d.Drive == drive {
			return nil
		}
		if err := q.change(ctx, domain.ErrStale, `UPDATE databases SET drive = ?, updated_at = ? WHERE id = ? AND drive = ''`, drive, now(), id); err != nil {
			return err
		}
		return q.exec(ctx, `UPDATE database_drives SET drive = ? WHERE installation_id = ? AND name = 'data'`, drive, d.InstallationID)
	})
}

// ClaimWriter implements domain.DatabaseStore.
func (s *Store) ClaimWriter(ctx context.Context, id domain.DatabaseID, epoch int64, drive string) error {
	return s.tx(ctx, func(q querier) error {
		d, err := q.database(ctx, `id = ?`, id)
		switch {
		case err != nil:
			return err
		case d.Writer != 0 && d.Writer != epoch:
			return fmt.Errorf("instance %d of database %s: %w", d.Writer, id, domain.ErrSingleWriter)
		case d.Epoch != epoch || d.Drive != drive || drive == "":
			return fmt.Errorf("database %s: %w", id, domain.ErrStale)
		}
		return q.exec(ctx, `UPDATE databases SET writer = ?, updated_at = ? WHERE id = ?`, epoch, now(), id)
	})
}

// ReleaseWriter implements domain.DatabaseStore.
func (s *Store) ReleaseWriter(ctx context.Context, id domain.DatabaseID, epoch int64, state domain.DatabaseState) error {
	return s.tx(ctx, func(q querier) error {
		return q.change(ctx, domain.ErrStale, `UPDATE databases SET writer = 0, state = ?, updated_at = ?,
			epoch = CASE WHEN epoch = writer THEN epoch + 1 ELSE epoch END WHERE id = ? AND writer = ?`, state, now(), id, epoch)
	})
}

// MarkReady implements domain.DatabaseStore.
func (s *Store) MarkReady(ctx context.Context, id domain.DatabaseID, epoch int64, version string) error {
	return s.tx(ctx, func(q querier) error {
		d, err := q.database(ctx, `id = ?`, id)
		if err != nil {
			return err
		}
		if d.Epoch != epoch || d.Writer != epoch || d.Credential().Version != version {
			return fmt.Errorf("database %s: %w", id, domain.ErrStale)
		}
		ms := now()
		if version != d.Spec.Credential.Version {
			if err := q.exec(ctx, `INSERT INTO retired_credentials (database_id, version, retired_at) VALUES (?, ?, ?)`, id, d.Spec.Credential.Version, ms); err != nil {
				return err
			}
			d.Spec.Credential.Version = version
		}
		spec, err := json.Marshal(d.Spec)
		if err != nil {
			return err
		}
		return q.exec(ctx, `UPDATE databases SET spec = ?, pending_version = '', ready = ?, state = ?, updated_at = ? WHERE id = ?`,
			string(spec), epoch, domain.DatabaseRunning, ms, id)
	})
}
