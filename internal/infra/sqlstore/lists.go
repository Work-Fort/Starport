// SPDX-License-Identifier: Apache-2.0

package sqlstore

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/Work-Fort/Starport/internal/domain"
)

// Installations implements domain.Lists.
func (s *Store) Installations(ctx context.Context, project string, ids []domain.InstallationID, uninstalled bool, after domain.Cursor, limit int) ([]domain.Installation, error) {
	// The slug of an uninstalled one has its ID as well, so none is there twice.
	query, args := `SELECT `+installationColumns+` FROM installations WHERE project_id = ? AND slug > ?`, []any{project, after.Text}
	if ids != nil {
		if len(ids) == 0 {
			return nil, nil
		}
		query += ` AND id IN (?` + strings.Repeat(`, ?`, len(ids)-1) + `)`
		for _, id := range ids {
			args = append(args, id)
		}
	}
	if !uninstalled {
		query += ` AND uninstalled_at = 0`
	}
	return all(ctx, s.reader(), scanInstallation, query+` ORDER BY slug LIMIT ?`, append(args, limit)...)
}

// before returns the place to go on from in a list that starts with the newest.
func before(after domain.Cursor) int64 {
	if after == (domain.Cursor{}) {
		return math.MaxInt64
	}
	return after.Number
}

// Revisions implements domain.Lists.
func (s *Store) Revisions(ctx context.Context, id domain.InstallationID, after domain.Cursor, limit int) ([]domain.Revision, error) {
	return all(ctx, s.reader(), scanRevision, `SELECT `+revisionColumns+` FROM revisions WHERE installation_id = ? AND sequence < ?
		ORDER BY sequence DESC LIMIT ?`, id, before(after), limit)
}

const newest = ` AND (created_at < ? OR (created_at = ? AND id < ?)) ORDER BY created_at DESC, id DESC LIMIT ?`

// Backups implements domain.Lists.
func (s *Store) Backups(ctx context.Context, id domain.InstallationID, after domain.Cursor, limit int) ([]domain.Backup, error) {
	ms := before(after)
	return all(ctx, s.reader(), scanBackup, `SELECT `+backupColumns+` FROM backups WHERE installation_id = ?`+newest, id, ms, ms, after.Text, limit)
}

// JobRuns implements domain.Lists.
func (s *Store) JobRuns(ctx context.Context, id domain.InstallationID, after domain.Cursor, limit int) ([]domain.JobRun, error) {
	ms := before(after)
	return all(ctx, s.reader(), scanJob, `SELECT `+jobColumns+` FROM job_runs WHERE installation_id = ?`+newest, id, ms, ms, after.Text, limit)
}

// Operations implements domain.Lists.
func (s *Store) Operations(ctx context.Context, id domain.InstallationID, after domain.Cursor, limit int) ([]domain.Operation, error) {
	q, ms := s.reader(), before(after)
	ids, err := all(ctx, q, scanText, `SELECT id FROM (SELECT id, created_at FROM operations WHERE installation_id = ?
		UNION SELECT id, created_at FROM tasks WHERE installation_id = ?) AS both_kinds WHERE 1 = 1`+newest, id, id, ms, ms, after.Text, limit)
	if err != nil {
		return nil, err
	}
	out := make([]domain.Operation, len(ids))
	for i := range ids {
		if out[i], err = q.shown(ctx, domain.OperationID(ids[i])); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// shown returns an operation with what its task says, or a task as an operation.
func (q querier) shown(ctx context.Context, id domain.OperationID) (domain.Operation, error) {
	o, err := q.operation(ctx, id)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return o, err
	}
	t, lost := q.task(ctx, id)
	switch {
	case errors.Is(lost, domain.ErrNotFound):
		return o, err
	case lost != nil:
		return o, lost
	case err != nil:
		return t.Operation(), nil
	}
	o.BackupID = t.BackupID
	if task := t.Operation(); task.Status.Open() && o.Status.Open() {
		o.Status, o.Failure, o.UpdatedAt = task.Status, task.Failure, task.UpdatedAt
	}
	return o, nil
}

// OpenTask implements domain.InstallationStore.
func (s *Store) OpenTask(ctx context.Context, id domain.InstallationID) (domain.Task, error) {
	return scanTask(s.reader().row(ctx, `SELECT `+taskColumns+` FROM tasks WHERE installation_id = ? AND state IN ('pending', 'blocked')`, id).Scan)
}

// Bindings implements domain.InstallationStore.
func (s *Store) Bindings(ctx context.Context, id domain.InstallationID) ([]domain.IngressBinding, error) {
	return all(ctx, s.reader(), scanBinding, `SELECT `+bindingColumns+` FROM ingress_bindings WHERE installation_id = ? ORDER BY slot`, id)
}

// Grants implements domain.Authority.
func (s *Store) Grants(ctx context.Context, who domain.Principal, project string) (map[domain.InstallationID][]domain.Permission, error) {
	type grant struct {
		id domain.InstallationID
		p  domain.Permission
	}
	found, err := all(ctx, s.reader(), func(scan func(...any) error) (g grant, err error) { return g, scan(&g.id, &g.p) },
		`SELECT installation_id, permission FROM grants WHERE principal = ? AND project_id = ?`, who, project)
	out := map[domain.InstallationID][]domain.Permission{}
	for _, g := range found {
		out[g.id] = append(out[g.id], g.p)
	}
	return out, err
}

// Projects implements domain.Authority.
func (s *Store) Projects(ctx context.Context, who domain.Principal) ([]domain.ProjectAccess, error) {
	grants, err := all(ctx, s.reader(), func(scan func(...any) error) (g domain.Grant, err error) {
		return g, scan(&g.ProjectID, &g.Installation, &g.Permission)
	}, `SELECT DISTINCT project_id, installation_id, permission FROM grants WHERE principal = ?`, who)
	if err != nil {
		return nil, err
	}
	// Sorted here: the databases don't sort text in the same way.
	slices.SortFunc(grants, func(a, b domain.Grant) int {
		return cmp.Or(cmp.Compare(a.ProjectID, b.ProjectID), cmp.Compare(a.Installation, b.Installation), cmp.Compare(a.Permission, b.Permission))
	})
	var out []domain.ProjectAccess
	for _, g := range grants {
		if len(out) == 0 || out[len(out)-1].ProjectID != g.ProjectID {
			out = append(out, domain.ProjectAccess{ProjectID: g.ProjectID, InstallationGrants: map[domain.InstallationID][]domain.Permission{}})
		}
		if p := &out[len(out)-1]; g.Installation == "" {
			p.Permissions = append(p.Permissions, g.Permission)
		} else {
			p.InstallationGrants[g.Installation] = append(p.InstallationGrants[g.Installation], g.Permission)
		}
	}
	return slices.DeleteFunc(out, func(p domain.ProjectAccess) bool { return !p.MayRead() }), nil
}

// SlotsInUse implements domain.IngressStore.
func (s *Store) SlotsInUse(ctx context.Context, id domain.InstallationID) ([]string, error) {
	return all(ctx, s.reader(), scanText, `SELECT slot FROM ingress_targets WHERE installation_id = ?
		UNION SELECT slot FROM endpoint_writes WHERE installation_id = ?
		UNION SELECT slot FROM ingress_bindings WHERE installation_id = ? ORDER BY slot`, id, id, id)
}

// ReleaseIngress implements domain.IngressStore.
func (s *Store) ReleaseIngress(ctx context.Context, id domain.InstallationID, generation int64, slot string, revision int64) error {
	return s.tx(ctx, func(q querier) error {
		if err := q.current(ctx, id, generation); err != nil {
			return err
		}
		late, err := q.exists(ctx, `SELECT id FROM endpoint_writes`+ofSlot+` AND base_revision >= ?`, id, slot, revision)
		if err != nil {
			return err
		}
		if late {
			return fmt.Errorf("a write of the endpoint is under way: %w", domain.ErrStale)
		}
		for _, table := range []string{"endpoint_writes", "ingress_targets", "ingress_bindings"} {
			if err := q.exec(ctx, `DELETE FROM `+table+ofSlot, id, slot); err != nil {
				return err
			}
		}
		return nil
	})
}

// Surplus implements domain.TaskStore.
func (s *Store) Surplus(ctx context.Context, id domain.InstallationID, keep int) (out []domain.Backup, err error) {
	err = s.tx(ctx, func(q querier) error {
		if err := q.noTask(ctx, id); err != nil { // it may read one of them
			return err
		}
		made, err := all(ctx, q, scanBackup, `SELECT `+backupColumns+` FROM backups WHERE installation_id = ? AND scheduled = 1
			AND state = ? ORDER BY created_at DESC, id DESC`, id, domain.BackupCompleted)
		if err != nil {
			return err
		}
		for _, b := range made[min(max(keep, 1), len(made)):] {
			if err := q.exec(ctx, `UPDATE backups SET state = ? WHERE id = ?`, domain.BackupFailed, b.ID); err != nil {
				return err
			}
		}
		out, err = all(ctx, q, scanBackup, `SELECT `+backupColumns+` FROM backups WHERE installation_id = ? AND scheduled = 1
			AND state = ? AND snapshot <> ''`, id, domain.BackupFailed)
		return err
	})
	return out, err
}

// ForgetBackup implements domain.TaskStore.
func (s *Store) ForgetBackup(ctx context.Context, id domain.BackupID) error {
	return s.tx(ctx, func(q querier) error {
		return q.exec(ctx, `DELETE FROM backups WHERE id = ? AND scheduled = 1 AND state = ?`, id, domain.BackupFailed)
	})
}

// back prepares a rollback: the revision had to be active once, know the present
// password, and still have its images.
func (q querier) back(ctx context.Context, i domain.Installation, id domain.RevisionID) error {
	r, err := q.revision(ctx, id)
	if err == nil && r.InstallationID != i.ID {
		err = domain.ErrNotFound
	}
	if err != nil {
		return err
	}
	blocked := func(why string) error {
		return &domain.FieldError{Field: "revision_id", Problem: why, Kind: domain.ErrRollbackBlocked}
	}
	was, err := q.exists(ctx, `SELECT id FROM operations WHERE installation_id = ? AND revision_id = ? AND status = 'succeeded'`, i.ID, id)
	if err != nil {
		return err
	}
	if !was {
		return blocked("the revision was never active")
	}
	if fits, err := q.fits(ctx, i.ID, r.Release); err != nil {
		return err
	} else if !fits {
		return blocked("the revision has another database credential or size: roll out its images as a new release")
	}
	held, err := q.pins(ctx, i.ID)
	if err != nil {
		return err
	}
	if !r.Release.Held(held) {
		return blocked("its images aren't kept any more")
	}
	return nil
}

// fits reports whether a release can run with the database as it is.
func (q querier) fits(ctx context.Context, id domain.InstallationID, r domain.Release) (bool, error) {
	err := q.checkCredential(ctx, id, r)
	if errors.Is(err, domain.ErrInvalid) || errors.Is(err, domain.ErrNotAutomatic) {
		return false, nil
	}
	return err == nil, err
}

// enrollmentOf returns the enrollment that is bound to an installation.
func (q querier) enrollmentOf(ctx context.Context, id domain.InstallationID) (domain.Enrollment, error) {
	return scanEnrollment(q.row(ctx, `SELECT installation_id, document FROM enrollments WHERE installation_id = ?`, id).Scan)
}

// putSlots brings the slots of an installation to what its enrollment has. One that
// is no longer there stays, for the endpoint to be withdrawn, until nothing uses it.
func (q querier) putSlots(ctx context.Context, e domain.Enrollment) error {
	if err := q.dropSlots(ctx, e.BoundTo, e.IngressSlots); err != nil {
		return err
	}
	for _, s := range e.IngressSlots {
		slot, _ := e.Slot(s.Name)
		if err := q.approveSlot(ctx, slot); err != nil {
			return err
		}
	}
	return nil
}

// dropSlots removes the slots that aren't in keep and that nothing uses.
func (q querier) dropSlots(ctx context.Context, id domain.InstallationID, keep []domain.IngressSlot) error {
	query, args := `DELETE FROM ingress_slots WHERE installation_id = ?`, []any{id}
	for _, s := range keep {
		query += ` AND name <> ?`
		args = append(args, s.Name)
	}
	for _, table := range []string{"endpoint_writes", "ingress_targets", "ingress_bindings"} {
		query += ` AND NOT EXISTS (SELECT 1 FROM ` + table + ` u WHERE u.installation_id = ingress_slots.installation_id AND u.slot = ingress_slots.name)`
	}
	return q.exec(ctx, query, args...)
}

func scanRevision(scan func(...any) error) (r domain.Revision, err error) {
	var document string
	var created int64
	if err := scan(&r.ID, &r.InstallationID, &r.ProjectID, &r.Sequence, &document, &created, &r.CreatedBy); err != nil {
		return r, notFound(err)
	}
	r.CreatedAt = at(created)
	return r, json.Unmarshal([]byte(document), &r.Release)
}
