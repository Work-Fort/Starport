// SPDX-License-Identifier: Apache-2.0

package sqlstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/Work-Fort/Starport/internal/domain"
)

const (
	installationColumns = `id, project_id, CASE WHEN released_slug <> '' THEN released_slug ELSE slug END, display_name, enrollment_id, desired, generation, active_revision_id, resource_id,
		observed_generation, observed_state, uninstall_requested <> 0, uninstalled_at, created_at, updated_at, created_by, updated_by`
	operationColumns = `id, project_id, installation_id, kind, generation, desired, revision_id, idempotency_key, status, failure,
		attempts, created_at, updated_at, created_by, imports, imported, failure_field`
	revisionColumns = `id, installation_id, project_id, sequence, document, created_at, created_by`
	openStatuses    = `('pending', 'running', 'blocked')`
)

func scanInstallation(scan func(...any) error) (i domain.Installation, err error) {
	var uninstalled, created, updated int64
	err = scan(&i.ID, &i.ProjectID, &i.Slug, &i.DisplayName, &i.EnrollmentID, &i.Desired, &i.Generation, &i.ActiveRevision,
		&i.Observed.ResourceID, &i.Observed.Generation, &i.Observed.State, &i.UninstallRequested, &uninstalled,
		&created, &updated, &i.CreatedBy, &i.UpdatedBy)
	i.UninstalledAt = since(uninstalled)
	i.CreatedAt, i.UpdatedAt = at(created), at(updated)
	return i, notFound(err)
}

func scanOperation(scan func(...any) error) (o domain.Operation, err error) {
	var created, updated, imported int64
	var imports string
	err = scan(&o.ID, &o.ProjectID, &o.InstallationID, &o.Kind, &o.Generation, &o.Desired, &o.Revision, &o.IdempotencyKey, &o.Status,
		&o.Failure, &o.Attempts, &created, &updated, &o.CreatedBy, &imports, &imported, &o.FailureField)
	o.CreatedAt, o.UpdatedAt, o.Imported = at(created), at(updated), imported != 0
	if err == nil && imports != "" {
		err = json.Unmarshal([]byte(imports), &o.Imports)
	}
	return o, notFound(err)
}

func (q querier) installation(ctx context.Context, id domain.InstallationID) (domain.Installation, error) {
	i, err := scanInstallation(q.row(ctx, `SELECT `+installationColumns+` FROM installations WHERE id = ?`, id).Scan)
	if err != nil {
		return i, fmt.Errorf("installation %s: %w", id, err)
	}
	return i, nil
}

func (q querier) operation(ctx context.Context, id domain.OperationID) (domain.Operation, error) {
	o, err := scanOperation(q.row(ctx, `SELECT `+operationColumns+` FROM operations WHERE id = ?`, id).Scan)
	if err != nil {
		return o, fmt.Errorf("operation %s: %w", id, err)
	}
	return o, nil
}

// open returns an operation that may still change.
func (q querier) open(ctx context.Context, id domain.OperationID) (domain.Operation, error) {
	o, err := q.operation(ctx, id)
	if err == nil && !o.Status.Open() {
		err = fmt.Errorf("operation %s is %s: %w", id, o.Status, domain.ErrStale)
	}
	return o, err
}

func (q querier) openOperation(ctx context.Context, id domain.InstallationID) (domain.Operation, error) {
	return scanOperation(q.row(ctx, `SELECT `+operationColumns+` FROM operations
		WHERE installation_id = ? AND status IN `+openStatuses, id).Scan)
}

// identify returns what a change's key counts for, and a hash of the request.
func identify(c domain.Change) (path, fingerprint string, err error) {
	path = "projects/" + c.ProjectID + "/installations"
	if c.Kind != domain.OperationDeploy {
		path += "/" + string(c.Installation) + "/" + string(c.Kind)
	}
	// Maps are sorted, so the same request always has the same JSON.
	request, err := json.Marshal(struct {
		Slug, DisplayName string
		Expected          int64
		Release           *domain.Release
		Revision          domain.RevisionID       `json:",omitempty"`
		Imports           []domain.ArtifactImport `json:",omitempty"`
	}{c.Slug, c.DisplayName, c.Expected, c.Release, c.Revision, c.Imports})
	sum := sha256.Sum256(request)
	return path, hex.EncodeToString(sum[:]), err
}

func (q querier) replay(ctx context.Context, c domain.Change) (o domain.Operation, err error) {
	if err := c.CheckKey(); err != nil {
		return o, err
	}
	path, fingerprint, err := identify(c)
	if err != nil {
		return o, err
	}
	var before string
	var made domain.OperationID
	if err := notFound(q.row(ctx, `SELECT fingerprint, operation_id FROM idempotency WHERE caller = ? AND path = ? AND key = ?`,
		c.Caller, path, c.Key).Scan(&before, &made)); err != nil {
		return o, err
	}
	if o, err = q.operation(ctx, made); err == nil && before != fingerprint {
		err = domain.ErrIdempotencyMismatch
	}
	return o, err
}

// Replay implements domain.InstallationStore.
func (s *Store) Replay(ctx context.Context, c domain.Change) (domain.Operation, error) {
	return s.reader().replay(ctx, c)
}

// Submit implements domain.InstallationStore.
func (s *Store) Submit(ctx context.Context, c domain.Change) (o domain.Operation, err error) {
	err = s.tx(ctx, func(q querier) error {
		if o, err = q.replay(ctx, c); !errors.Is(err, domain.ErrNotFound) {
			return err
		}
		ms := now()
		o = domain.Operation{ID: domain.OperationID(newID("spo")), ProjectID: c.ProjectID, InstallationID: c.Installation, Kind: c.Kind,
			Desired: domain.DesiredRunning, IdempotencyKey: c.Key, Status: domain.OperationPending, Imports: c.Imports,
			CreatedAt: at(ms), UpdatedAt: at(ms), CreatedBy: c.Caller}
		if c.Kind == domain.OperationStop || c.Kind == domain.OperationUninstall {
			o.Desired = domain.DesiredStopped
		}
		if c.Kind == domain.OperationDeploy {
			err = q.deploy(ctx, c, &o)
		} else {
			err = q.move(ctx, c, &o)
		}
		if err != nil {
			return err
		}
		if err := q.addOperation(ctx, o); err != nil {
			return err
		}
		path, fingerprint, err := identify(c)
		if err != nil {
			return err
		}
		return q.exec(ctx, `INSERT INTO idempotency (caller, path, key, fingerprint, operation_id, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
			c.Caller, path, c.Key, fingerprint, o.ID, ms)
	})
	if err != nil {
		return domain.Operation{}, fmt.Errorf("%s: %w", c.Kind, err)
	}
	return o, nil
}

func (q querier) addOperation(ctx context.Context, o domain.Operation) error {
	imports := ""
	if len(o.Imports) > 0 {
		document, err := json.Marshal(o.Imports)
		if err != nil {
			return err
		}
		imports = string(document)
	}
	return q.exec(ctx, `INSERT INTO operations (`+operationColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, '')`,
		o.ID, o.ProjectID, o.InstallationID, o.Kind, o.Generation, o.Desired, o.Revision, o.IdempotencyKey, o.Status, o.Failure,
		o.Attempts, o.CreatedAt.UnixMilli(), o.UpdatedAt.UnixMilli(), o.CreatedBy, imports)
}

// MarkImported implements domain.RuntimeStore.
func (s *Store) MarkImported(ctx context.Context, id domain.OperationID) error {
	return s.tx(ctx, func(q querier) error {
		if _, err := q.open(ctx, id); err != nil {
			return err
		}
		return q.exec(ctx, `UPDATE operations SET imported = 1 WHERE id = ?`, id)
	})
}

// deploy makes the installation and its first revision, and binds the enrollment.
func (q querier) deploy(ctx context.Context, c domain.Change, o *domain.Operation) error {
	if err := c.Check(); err != nil {
		return err
	}
	taken, err := q.exists(ctx, `SELECT id FROM installations WHERE project_id = ? AND slug = ?`, c.ProjectID, c.Slug)
	if err != nil {
		return err
	}
	if taken {
		return fmt.Errorf("installation %q %w", c.Slug, domain.ErrConflict)
	}
	e, err := q.openEnrollment(ctx, c.ProjectID, c.Slug)
	if errors.Is(err, domain.ErrNotFound) || (err == nil && e.ID != c.EnrollmentID) {
		return fmt.Errorf("the enrollment is gone: %w", domain.ErrPermissionDenied)
	}
	if err != nil {
		return err
	}
	id, ms := domain.InstallationID(newID("spi")), o.CreatedAt.UnixMilli()
	o.InstallationID, o.Generation = id, 1
	if err := q.exec(ctx, `INSERT INTO installations (id, project_id, slug, display_name, enrollment_id, desired, generation,
		created_at, updated_at, created_by, updated_by) VALUES (?, ?, ?, ?, ?, ?, 1, ?, ?, ?, ?)`,
		id, c.ProjectID, c.Slug, c.DisplayName, e.ID, o.Desired, ms, ms, c.Caller, c.Caller); err != nil {
		return err
	}
	if err := q.exec(ctx, `UPDATE enrollments SET installation_id = ? WHERE id = ?`, id, e.ID); err != nil {
		return err
	}
	e.BoundTo = id
	if err := q.putSlots(ctx, e); err != nil {
		return err
	}
	return q.addRevision(ctx, c, o)
}

// changeable fails if someone asked to uninstall the installation, or if it isn't at
// generation expected.
func changeable(i domain.Installation, expected int64) error {
	switch {
	case i.UninstallRequested:
		return fmt.Errorf("installation %s: %w", i.ID, domain.ErrUninstalled)
	case i.Generation != expected:
		return &domain.StaleGenerationError{Current: i.Generation}
	}
	return nil
}

// noTask fails with domain.ErrInProgress if a task of the installation hasn't ended.
func (q querier) noTask(ctx context.Context, id domain.InstallationID) error {
	open, err := all(ctx, q, scanText, `SELECT id FROM tasks WHERE installation_id = ? AND state IN ('pending', 'blocked')`, id)
	if err == nil && len(open) > 0 {
		err = &domain.InProgressError{Operation: domain.OperationID(open[0])}
	}
	return err
}

// move raises the generation of an installation.
func (q querier) move(ctx context.Context, c domain.Change, o *domain.Operation) error {
	i, err := q.installation(ctx, c.Installation)
	if err != nil {
		return err
	}
	if i.ProjectID != c.ProjectID {
		return domain.ErrNotFound
	}
	if !i.UninstallRequested {
		if err := c.CheckExpected(); err != nil {
			return err
		}
	}
	if err := changeable(i, c.Expected); err != nil {
		return err
	}
	if err := c.Check(); err != nil {
		return err
	}
	if err := q.noTask(ctx, i.ID); err != nil {
		return err
	}
	ms := o.CreatedAt.UnixMilli()
	before, err := q.openOperation(ctx, i.ID)
	switch {
	case errors.Is(err, domain.ErrNotFound):
	case err != nil:
		return err
	case c.Kind != domain.OperationStop && c.Kind != domain.OperationUninstall:
		return &domain.InProgressError{Operation: before.ID}
	default:
		// These don't wait for a rollout that may be stuck.
		if err := q.exec(ctx, `UPDATE operations SET status = ?, failure = '', updated_at = ? WHERE id = ?`,
			domain.OperationSuperseded, ms, before.ID); err != nil {
			return err
		}
	}
	o.Generation = i.Generation + 1
	switch c.Kind {
	case domain.OperationRollout:
		if err := q.checkCredential(ctx, i.ID, *c.Release); err != nil {
			return err
		}
		if err := q.checkSchema(ctx, i, *c.Release); err != nil {
			return err
		}
		if err := q.addRevision(ctx, c, o); err != nil {
			return err
		}
	case domain.OperationStart:
		if i.ActiveRevision == "" {
			return &domain.FieldError{Field: "expected_generation", Problem: "no revision was active yet: roll one out", Kind: domain.ErrInvalid}
		}
		if err := q.restart(ctx, c, i, o); err != nil {
			return err
		}
	case domain.OperationRollback:
		if err := q.back(ctx, i, c.Revision); err != nil {
			return err
		}
		o.Revision = c.Revision
	case domain.OperationUninstall:
		if err := q.exec(ctx, `UPDATE installations SET uninstall_requested = 1 WHERE id = ?`, i.ID); err != nil {
			return err
		}
	}
	return q.exec(ctx, `UPDATE installations SET desired = ?, generation = ?, updated_at = ?, updated_by = ? WHERE id = ?`,
		o.Desired, o.Generation, ms, c.Caller, i.ID)
}

// restart has the active revision start again. If the password was changed since, by a
// rotation that a stop cut short, that is a new revision with the present one.
func (q querier) restart(ctx context.Context, c domain.Change, i domain.Installation, o *domain.Operation) error {
	o.Revision = i.ActiveRevision
	r, err := q.revision(ctx, i.ActiveRevision)
	if err != nil {
		return err
	}
	if fits, err := q.fits(ctx, i.ID, r.Release); err != nil || fits {
		return err
	}
	d, err := q.database(ctx, `installation_id = ?`, i.ID)
	if err != nil {
		return err
	}
	next := r.Release.WithSecret(d.Spec.Credential)
	if fits, err := q.fits(ctx, i.ID, next); err != nil {
		return err
	} else if !fits {
		return fmt.Errorf("the active revision doesn't fit the database: %w", domain.ErrRollbackBlocked)
	}
	c.Release = &next
	return q.addRevision(ctx, c, o)
}

// checkSchema wants a declaration if the release has another schema version than
// the active one.
func (q querier) checkSchema(ctx context.Context, i domain.Installation, next domain.Release) error {
	if i.ActiveRevision == "" || next.Compatibility != "" {
		return nil
	}
	r, err := q.revision(ctx, i.ActiveRevision)
	if err == nil && r.Release.SchemaVersion != next.SchemaVersion {
		err = next.Compatibility.CheckAutomatic()
	}
	return err
}

// checkCredential refuses a release for another database than there is, or with
// another version of its password than the role has.
func (q querier) checkCredential(ctx context.Context, id domain.InstallationID, r domain.Release) error {
	d, err := q.database(ctx, `installation_id = ?`, id)
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if r.Database != nil {
		if err := d.CheckRelease(*r.Database); err != nil {
			return err
		}
	}
	return r.EachSecretFile(d.CheckSecretFiles)
}

func (q querier) addRevision(ctx context.Context, c domain.Change, o *domain.Operation) error {
	document, err := json.Marshal(c.Release.WithProvenance(c.Imports).WithDefaults())
	if err != nil {
		return err
	}
	o.Revision = domain.RevisionID(newID("spr"))
	return q.exec(ctx, `INSERT INTO revisions (id, installation_id, project_id, sequence, document, created_at, created_by)
		VALUES (?, ?, ?, (SELECT COALESCE(MAX(sequence), 0) + 1 FROM revisions WHERE installation_id = ?), ?, ?, ?)`,
		o.Revision, o.InstallationID, c.ProjectID, o.InstallationID, string(document), o.CreatedAt.UnixMilli(), c.Caller)
}

// allStopped finds installations that should go, and of which nothing runs.
const allStopped = ` FROM installations i WHERE i.uninstall_requested <> 0 AND i.uninstalled_at = 0
	AND i.observed_generation = i.generation AND i.observed_state = 'stopped'
	AND NOT EXISTS (SELECT 1 FROM databases d WHERE d.installation_id = i.id AND (d.state <> 'retained' OR d.writer <> 0))`

// Uninstalling implements domain.UninstallStore.
func (s *Store) Uninstalling(ctx context.Context) ([]domain.InstallationID, error) {
	return all(ctx, s.reader(), func(scan func(...any) error) (id domain.InstallationID, err error) { return id, scan(&id) },
		`SELECT i.id`+allStopped+` ORDER BY i.id`)
}

// FinishUninstall implements domain.UninstallStore. The enrollment stays bound, so
// the next installation with the slug needs one of its own.
func (s *Store) FinishUninstall(ctx context.Context, id domain.InstallationID) error {
	return s.tx(ctx, func(q querier) error {
		done, err := q.exists(ctx, `SELECT i.id`+allStopped+` AND i.id = ?`, id)
		if err != nil {
			return err
		}
		if !done {
			return fmt.Errorf("installation %s can't be finished: %w", id, domain.ErrStale)
		}
		if err := q.dropSlots(ctx, id, nil); err != nil {
			return err
		}
		ms := now()
		return q.exec(ctx, `UPDATE installations SET uninstalled_at = ?, updated_at = ?, released_slug = slug, slug = slug || ' ' || id WHERE id = ?`, ms, ms, id)
	})
}

// Installation implements domain.InstallationReader.
func (s *Store) Installation(ctx context.Context, id domain.InstallationID) (domain.Installation, error) {
	return s.reader().installation(ctx, id)
}

// Operation implements domain.InstallationStore.
func (s *Store) Operation(ctx context.Context, id domain.OperationID) (domain.Operation, error) {
	return s.reader().shown(ctx, id)
}

// OpenOperation implements domain.InstallationReader.
func (s *Store) OpenOperation(ctx context.Context, id domain.InstallationID) (domain.Operation, error) {
	return s.reader().openOperation(ctx, id)
}

// Revision implements domain.InstallationReader.
func (s *Store) Revision(ctx context.Context, id domain.RevisionID) (domain.Revision, error) {
	return s.reader().revision(ctx, id)
}

func (q querier) revision(ctx context.Context, id domain.RevisionID) (r domain.Revision, err error) {
	if r, err = scanRevision(q.row(ctx, `SELECT `+revisionColumns+` FROM revisions WHERE id = ?`, id).Scan); err != nil {
		err = fmt.Errorf("revision %s: %w", id, err)
	}
	return r, err
}

// OpenOperations implements domain.OperationQueue.
func (s *Store) OpenOperations(ctx context.Context, limit int) ([]domain.Operation, error) {
	return all(ctx, s.reader(), scanOperation,
		`SELECT `+operationColumns+` FROM operations WHERE status IN `+openStatuses+` AND NOT EXISTS (
			SELECT 1 FROM tasks t WHERE t.installation_id = operations.installation_id AND t.generation = operations.generation
			AND t.state IN ('pending', 'blocked') AND t.kind IN ('db_restore', 'db_rotate_credentials')) ORDER BY updated_at, id LIMIT ?`, limit)
}

// CompleteOperation implements domain.OperationQueue.
func (s *Store) CompleteOperation(ctx context.Context, id domain.OperationID, reached domain.Observation) error {
	return s.tx(ctx, func(q querier) error {
		o, err := q.open(ctx, id)
		if err != nil {
			return err
		}
		if reached.Generation != o.Generation || reached.State != o.Desired {
			return fmt.Errorf("operation %s asked for something else: %w", id, domain.ErrStale)
		}
		ms := now()
		if err := q.exec(ctx, `UPDATE operations SET status = ?, failure = '', updated_at = ? WHERE id = ?`,
			domain.OperationSucceeded, ms, id); err != nil {
			return err
		}
		// A stop has no revision: the one before stays, to be started again.
		return q.exec(ctx, `UPDATE installations SET resource_id = ?, observed_generation = ?, observed_state = ?, updated_at = ?,
			active_revision_id = CASE WHEN ? = '' THEN active_revision_id ELSE ? END WHERE id = ?`,
			reached.ResourceID, reached.Generation, reached.State, ms, string(o.Revision), string(o.Revision), o.InstallationID)
	})
}

// DeferOperation implements domain.OperationQueue.
func (s *Store) DeferOperation(ctx context.Context, id domain.OperationID, why domain.FailureCode) error {
	status, failed := domain.OperationRunning, 0
	if why != "" {
		status, failed = domain.OperationBlocked, 1
	}
	return s.tx(ctx, func(q querier) error {
		if _, err := q.open(ctx, id); err != nil {
			return err
		}
		return q.exec(ctx, `UPDATE operations SET status = ?, failure = ?, attempts = attempts + ?, updated_at = ? WHERE id = ?`,
			status, why, failed, now(), id)
	})
}

// FailOperation implements domain.OperationQueue.
func (s *Store) FailOperation(ctx context.Context, id domain.OperationID, why domain.FailureCode, field string) error {
	return s.tx(ctx, func(q querier) error {
		if _, err := q.open(ctx, id); err != nil {
			return err
		}
		return q.exec(ctx, `UPDATE operations SET status = ?, failure = ?, failure_field = ?, attempts = attempts + 1, updated_at = ? WHERE id = ?`,
			domain.OperationFailed, why, field, now(), id)
	})
}
