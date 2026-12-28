// SPDX-License-Identifier: Apache-2.0

package sqlstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/Work-Fort/Starport/internal/domain"
)

const (
	taskColumns = `id, installation_id, project_id, kind, generation, state, code, backup_id, job_run_id, version, target, drive,
		prepared <> 0, idempotency_key, created_by, created_at, updated_at, finished_at`
	backupColumns = `id, database_id, installation_id, project_id, state, engine_version, drive, snapshot, size_bytes, operation_id, created_at, completed_at,
		revision_id, schema_version, scheduled <> 0`
)

func scanTask(scan func(...any) error) (t domain.Task, err error) {
	var created, updated, finished int64
	err = scan(&t.ID, &t.InstallationID, &t.ProjectID, &t.Kind, &t.Generation, &t.State, &t.Code, &t.BackupID, &t.JobRunID, &t.Version,
		&t.Target, &t.Drive, &t.Prepared, &t.IdempotencyKey, &t.CreatedBy, &created, &updated, &finished)
	t.CreatedAt, t.UpdatedAt, t.FinishedAt = at(created), at(updated), since(finished)
	return t, notFound(err)
}

func scanBackup(scan func(...any) error) (b domain.Backup, err error) {
	var created, completed int64
	err = scan(&b.ID, &b.DatabaseID, &b.InstallationID, &b.ProjectID, &b.State, &b.EngineVersion, &b.Drive, &b.Snapshot, &b.SizeBytes,
		&b.OperationID, &created, &completed, &b.RevisionID, &b.SchemaVersion, &b.Scheduled)
	b.CreatedAt, b.CompletedAt = at(created), since(completed)
	return b, notFound(err)
}

func (q querier) task(ctx context.Context, id domain.OperationID) (domain.Task, error) {
	t, err := scanTask(q.row(ctx, `SELECT `+taskColumns+` FROM tasks WHERE id = ?`, id).Scan)
	if err != nil {
		return t, fmt.Errorf("task %s: %w", id, err)
	}
	return t, nil
}

func (q querier) backup(ctx context.Context, id domain.BackupID) (domain.Backup, error) {
	b, err := scanBackup(q.row(ctx, `SELECT `+backupColumns+` FROM backups WHERE id = ?`, id).Scan)
	if err != nil {
		return b, fmt.Errorf("backup %s: %w", id, err)
	}
	return b, nil
}

func (q querier) replayTask(ctx context.Context, n domain.NewTask) (domain.Task, error) {
	request, err := json.Marshal(n)
	if err != nil {
		return domain.Task{}, err
	}
	var id domain.OperationID
	var before string
	if err := q.row(ctx, `SELECT id, request FROM tasks WHERE installation_id = ? AND kind = ? AND created_by = ? AND idempotency_key = ?`,
		n.InstallationID, n.Kind, n.CreatedBy, n.IdempotencyKey).Scan(&id, &before); err != nil {
		return domain.Task{}, notFound(err)
	}
	if before != string(request) {
		return domain.Task{}, domain.ErrIdempotencyMismatch
	}
	return q.task(ctx, id)
}

// Task implements domain.TaskStore.
func (s *Store) Task(ctx context.Context, id domain.OperationID) (domain.Task, error) {
	return s.reader().task(ctx, id)
}

// Backup implements domain.TaskStore.
func (s *Store) Backup(ctx context.Context, id domain.BackupID) (domain.Backup, error) {
	return s.reader().backup(ctx, id)
}

// OpenTasks implements domain.TaskStore.
func (s *Store) OpenTasks(ctx context.Context, limit int) ([]domain.Task, error) {
	return all(ctx, s.reader(), scanTask,
		`SELECT `+taskColumns+` FROM tasks WHERE state IN ('pending', 'blocked') ORDER BY updated_at, id LIMIT ?`, limit)
}

// CreateTask implements domain.TaskStore.
func (s *Store) CreateTask(ctx context.Context, n domain.NewTask) (t domain.Task, err error) {
	if err := n.CheckKey(); err != nil {
		return t, err
	}
	request, err := json.Marshal(n)
	if err != nil {
		return t, err
	}
	err = s.tx(ctx, func(q querier) error {
		t, err = q.replayTask(ctx, n)
		if !errors.Is(err, domain.ErrNotFound) {
			return err
		}
		i, err := q.installation(ctx, n.InstallationID)
		if err != nil {
			return err
		}
		if !i.UninstallRequested {
			if err := n.CheckExpected(); err != nil {
				return err
			}
		}
		if err := changeable(i, n.Expected); err != nil {
			return err
		}
		if err := n.Validate(); err != nil {
			return err
		}
		if err := q.noTask(ctx, i.ID); err != nil {
			return err
		}
		switch o, err := q.openOperation(ctx, i.ID); {
		case err == nil:
			return &domain.InProgressError{Operation: o.ID}
		case !errors.Is(err, domain.ErrNotFound):
			return err
		}
		d, err := q.database(ctx, `installation_id = ?`, i.ID)
		if errors.Is(err, domain.ErrNotFound) {
			return &domain.FieldError{Problem: "the installation has no database yet", Kind: domain.ErrInvalid}
		}
		if err != nil {
			return err
		}

		ms := now()
		t = domain.Task{ID: domain.OperationID(newID("spo")), InstallationID: i.ID, ProjectID: i.ProjectID, Kind: n.Kind,
			Generation: i.Generation, CreatedBy: n.CreatedBy}
		switch n.Kind {
		case domain.OperationBackup:
			err = q.addBackup(ctx, &t, i, d, n.Scheduled, ms)
		case domain.OperationRestore:
			err = q.addRestore(ctx, &t, d, n)
		case domain.OperationRotate:
			t.Version = n.Version
			if err = d.CheckRotation(n.Version); err == nil && i.Desired != domain.DesiredRunning {
				err = fmt.Errorf("a stopped database can't change its password: %w", domain.ErrInvalid)
			}
		case domain.OperationJob:
			err = q.addAdHocJob(ctx, &t, d, n, ms)
		}
		if err != nil {
			return err
		}
		if n.Kind == domain.OperationRestore || n.Kind == domain.OperationRotate {
			t.Generation++
			if err := q.raise(ctx, i, d, t, n, ms); err != nil {
				return err
			}
		}
		if err := q.exec(ctx, `INSERT INTO tasks (id, installation_id, project_id, kind, generation, state, backup_id, job_run_id, version, target,
			idempotency_key, request, created_by, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			t.ID, t.InstallationID, t.ProjectID, t.Kind, t.Generation, domain.TaskPending, t.BackupID, t.JobRunID, t.Version, t.Target,
			n.IdempotencyKey, string(request), n.CreatedBy, ms, ms); err != nil {
			return err
		}
		t, err = q.task(ctx, t.ID)
		return err
	})
	if err != nil {
		return domain.Task{}, fmt.Errorf("%s: %w", n.Kind, err)
	}
	return t, nil
}

// raise moves the installation to the generation of t, and records the operation
// with the same ID that brings the components there once t has ended. With a rotation they get a
// revision with the new version of the password.
func (q querier) raise(ctx context.Context, i domain.Installation, d domain.Database, t domain.Task, n domain.NewTask, ms int64) error {
	o := domain.Operation{ID: t.ID, ProjectID: i.ProjectID, InstallationID: i.ID, Kind: t.Kind, Generation: t.Generation,
		Desired: i.Desired, IdempotencyKey: n.IdempotencyKey, Status: domain.OperationPending, CreatedAt: at(ms), UpdatedAt: at(ms), CreatedBy: t.CreatedBy}
	if i.Desired == domain.DesiredRunning {
		if i.ActiveRevision == "" {
			return &domain.FieldError{Field: "expected_generation", Problem: "no revision was active yet: roll one out", Kind: domain.ErrInvalid}
		}
		o.Revision = i.ActiveRevision
	}
	if t.Kind == domain.OperationRotate {
		r, err := q.revision(ctx, i.ActiveRevision)
		if err != nil {
			return err
		}
		next := r.Release.WithSecret(domain.SecretVersion{Ref: d.Spec.Credential.Ref, Version: t.Version})
		if err := q.addRevision(ctx, domain.Change{ProjectID: i.ProjectID, Caller: t.CreatedBy, Release: &next}, &o); err != nil {
			return err
		}
	}
	if err := q.exec(ctx, `UPDATE installations SET generation = ?, updated_at = ?, updated_by = ? WHERE id = ?`,
		t.Generation, ms, t.CreatedBy, i.ID); err != nil {
		return err
	}
	return q.addOperation(ctx, o)
}

func (q querier) addBackup(ctx context.Context, t *domain.Task, i domain.Installation, d domain.Database, scheduled bool, ms int64) error {
	if d.Ready == 0 || d.Drive == "" {
		return fmt.Errorf("the database was never ready: %w", domain.ErrNotReady)
	}
	schema, origin := "", 0
	if i.ActiveRevision != "" {
		r, err := q.revision(ctx, i.ActiveRevision)
		if err != nil {
			return err
		}
		schema = r.Release.SchemaVersion
	}
	if scheduled {
		origin = 1
	}
	t.BackupID = domain.BackupID(newID("spb"))
	return q.exec(ctx, `INSERT INTO backups (id, database_id, installation_id, project_id, state, engine_version, drive, operation_id, created_at,
		revision_id, schema_version, scheduled) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, t.BackupID, d.ID, d.InstallationID, d.ProjectID,
		domain.BackupRunning, d.Spec.EngineVersion, d.Drive, t.ID, ms, i.ActiveRevision, schema, origin)
}

func (q querier) addRestore(ctx context.Context, t *domain.Task, d domain.Database, n domain.NewTask) error {
	b, err := q.backup(ctx, n.BackupID)
	if err != nil {
		return err
	}
	if b.DatabaseID != d.ID || b.State != domain.BackupCompleted {
		return fmt.Errorf("backup %s: %w", n.BackupID, domain.ErrNotFound) // also if it exists elsewhere
	}
	if b.EngineVersion != d.Spec.EngineVersion {
		return domain.ErrNotAutomatic
	}
	if n.StorageGiB != 0 && n.StorageGiB != d.Spec.StorageGiB { // a snapshot has the size of its drive
		return &domain.FieldError{Field: "target_storage_gib", Problem: "want 0 or the size of the present drive", Kind: domain.ErrInvalid}
	}
	used, err := q.exists(ctx, `SELECT name FROM database_drives WHERE installation_id = ? AND name = ?`, d.InstallationID, n.Target)
	if err != nil {
		return err
	}
	if used {
		return fmt.Errorf("drive name %q %w", n.Target, domain.ErrConflict)
	}
	t.BackupID, t.Target = n.BackupID, n.Target
	return q.exec(ctx, `INSERT INTO database_drives (installation_id, name) VALUES (?, ?)`, d.InstallationID, n.Target)
}

// openTask returns a task that hasn't ended.
func (q querier) openTask(ctx context.Context, id domain.OperationID) (domain.Task, error) {
	t, err := q.task(ctx, id)
	if err == nil && t.State != domain.TaskPending && t.State != domain.TaskBlocked {
		err = fmt.Errorf("task %s has ended: %w", id, domain.ErrStale)
	}
	return t, err
}

// EndTask implements domain.TaskStore.
func (s *Store) EndTask(ctx context.Context, id domain.OperationID, state domain.TaskState, code domain.FailureCode) error {
	if state != domain.TaskSucceeded && state != domain.TaskFailed {
		return fmt.Errorf("task state %q: %w", state, domain.ErrInvalid)
	}
	return s.tx(ctx, func(q querier) error {
		t, err := q.openTask(ctx, id)
		if err != nil {
			return err
		}
		if t.Kind == domain.OperationBackup {
			if err := q.exec(ctx, `UPDATE backups SET state = ? WHERE id = ? AND state = ?`, domain.BackupFailed, t.BackupID, domain.BackupRunning); err != nil {
				return err
			}
		}
		if state == domain.TaskFailed {
			// Its operation, if it has one, waits for it and must not go on.
			if err := q.exec(ctx, `UPDATE operations SET status = ?, failure = ?, updated_at = ? WHERE id = ? AND status IN `+openStatuses,
				domain.OperationFailed, code, now(), id); err != nil {
				return err
			}
		}
		return q.endTask(ctx, id, state, code)
	})
}

func (q querier) endTask(ctx context.Context, id domain.OperationID, state domain.TaskState, code domain.FailureCode) error {
	ms := now()
	return q.exec(ctx, `UPDATE tasks SET state = ?, code = ?, updated_at = ?, finished_at = ? WHERE id = ?`, state, code, ms, ms, id)
}

// BlockTask implements domain.TaskStore.
func (s *Store) BlockTask(ctx context.Context, id domain.OperationID, code domain.FailureCode) error {
	return s.tx(ctx, func(q querier) error {
		if _, err := q.openTask(ctx, id); err != nil {
			return err
		}
		state := domain.TaskBlocked
		if code == "" {
			state = domain.TaskPending
		}
		return q.exec(ctx, `UPDATE tasks SET state = ?, code = ?, updated_at = ? WHERE id = ?`, state, code, now(), id)
	})
}

// CompleteBackup implements domain.TaskStore.
func (s *Store) CompleteBackup(ctx context.Context, id domain.OperationID, made domain.Snapshot) error {
	return s.tx(ctx, func(q querier) error {
		t, err := q.openTask(ctx, id)
		if err != nil {
			return err
		}
		ms := now()
		if err := q.exec(ctx, `UPDATE backups SET state = ?, snapshot = ?, size_bytes = ?, completed_at = ? WHERE id = ?`,
			domain.BackupCompleted, made.ID, made.SizeBytes, ms, t.BackupID); err != nil {
			return err
		}
		if err := q.exec(ctx, `UPDATE databases SET last_backup_at = ? WHERE installation_id = ?`, ms, t.InstallationID); err != nil {
			return err
		}
		return q.endTask(ctx, id, domain.TaskSucceeded, "")
	})
}

// SetTaskDrive implements domain.TaskStore.
func (s *Store) SetTaskDrive(ctx context.Context, id domain.OperationID, drive string) error {
	return s.tx(ctx, func(q querier) error {
		t, err := q.openTask(ctx, id)
		if err != nil || t.Drive == drive {
			return err
		}
		used, err := q.exists(ctx, `SELECT name FROM database_drives WHERE drive = ?`, drive)
		if err != nil {
			return err
		}
		if used || drive == "" { // a restore never writes to a drive that has data
			return fmt.Errorf("drive %s is not a fresh one: %w", drive, domain.ErrSingleWriter)
		}
		if err := q.change(ctx, domain.ErrStale, `UPDATE tasks SET drive = ?, updated_at = ? WHERE id = ? AND drive = ''`, drive, now(), id); err != nil {
			return err
		}
		return q.exec(ctx, `UPDATE database_drives SET drive = ? WHERE installation_id = ? AND name = ?`, drive, t.InstallationID, t.Target)
	})
}

// Preparing implements domain.TaskStore.
func (s *Store) Preparing(ctx context.Context, id domain.OperationID) (epoch int64, err error) {
	return epoch, notFound(s.reader().row(ctx, `SELECT prepare_epoch FROM tasks WHERE id = ?`, id).Scan(&epoch))
}

// BeginPrepare implements domain.TaskStore.
func (s *Store) BeginPrepare(ctx context.Context, id domain.OperationID, last int64) (int64, error) {
	return last + 1, s.tx(ctx, func(q querier) error {
		if _, err := q.openTask(ctx, id); err != nil {
			return err
		}
		return q.change(ctx, domain.ErrStale, `UPDATE tasks SET prepare_epoch = prepare_epoch + 1 WHERE id = ? AND prepare_epoch = ? AND prepared = 0`, id, last)
	})
}

// MarkPrepared implements domain.TaskStore.
func (s *Store) MarkPrepared(ctx context.Context, id domain.OperationID) error {
	return s.tx(ctx, func(q querier) error {
		if _, err := q.openTask(ctx, id); err != nil {
			return err
		}
		return q.change(ctx, domain.ErrStale, `UPDATE tasks SET prepared = 1, updated_at = ? WHERE id = ? AND drive <> ''`, now(), id)
	})
}

// SwitchDrive implements domain.TaskStore.
func (s *Store) SwitchDrive(ctx context.Context, id domain.OperationID) error {
	return s.tx(ctx, func(q querier) error {
		t, err := q.openTask(ctx, id)
		if err != nil {
			return err
		}
		d, err := q.database(ctx, `installation_id = ?`, t.InstallationID)
		switch {
		case err != nil:
			return err
		case !t.Prepared || t.Drive == "":
			return fmt.Errorf("task %s is not prepared: %w", id, domain.ErrInvalid)
		case d.Drive == t.Drive:
			return nil
		case d.Writer != 0:
			return fmt.Errorf("database %s: %w", d.ID, domain.ErrSingleWriter)
		}
		ms := now()
		if err := q.exec(ctx, `UPDATE database_drives SET retained_at = ? WHERE installation_id = ? AND drive = ?`, ms, t.InstallationID, d.Drive); err != nil {
			return err
		}
		return q.exec(ctx, `UPDATE databases SET drive = ?, epoch = epoch + 1, updated_at = ? WHERE id = ?`, t.Drive, ms, d.ID)
	})
}

// StageCredential implements domain.TaskStore.
func (s *Store) StageCredential(ctx context.Context, id domain.OperationID) error {
	return s.tx(ctx, func(q querier) error {
		t, err := q.openTask(ctx, id)
		if err != nil {
			return err
		}
		d, err := q.database(ctx, `installation_id = ?`, t.InstallationID)
		if err != nil {
			return err
		}
		if t.Kind != domain.OperationRotate || d.Pending == t.Version || d.Spec.Credential.Version == t.Version {
			return nil
		}
		return q.exec(ctx, `UPDATE databases SET pending_version = ?, epoch = epoch + 1, updated_at = ? WHERE id = ?`, t.Version, now(), d.ID)
	})
}
