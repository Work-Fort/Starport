// SPDX-License-Identifier: Apache-2.0

package sqlstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/Work-Fort/Starport/internal/domain"
)

const jobColumns = `id, installation_id, project_id, purpose, operation_id, rollout_id, revision_id, database_id, spec, network, generation,
	state, exit_code, code, created_by, created_at, started_at, finished_at`

func scanJob(scan func(...any) error) (r domain.JobRun, err error) {
	var spec string
	var created, started, finished int64
	if err := scan(&r.ID, &r.InstallationID, &r.ProjectID, &r.Purpose, &r.OperationID, &r.Migration.RolloutID, &r.Migration.RevisionID,
		&r.Migration.DatabaseID, &spec, &r.Network, &r.Generation, &r.State, &r.ExitCode, &r.Code, &r.CreatedBy, &created, &started, &finished); err != nil {
		return r, notFound(err)
	}
	r.CreatedAt, r.StartedAt, r.FinishedAt = at(created), since(started), since(finished)
	return r, json.Unmarshal([]byte(spec), &r.Spec)
}

func (q querier) job(ctx context.Context, id domain.JobRunID) (domain.JobRun, error) {
	r, err := scanJob(q.row(ctx, `SELECT `+jobColumns+` FROM job_runs WHERE id = ?`, id).Scan)
	if err != nil {
		return r, fmt.Errorf("job run %s: %w", id, err)
	}
	return r, nil
}

func (q querier) migration(ctx context.Context, b domain.MigrationBinding) (domain.JobRun, error) {
	return scanJob(q.row(ctx, `SELECT `+jobColumns+` FROM job_runs WHERE purpose = ? AND rollout_id = ? AND revision_id = ? AND database_id = ?`,
		domain.JobMigration, b.RolloutID, b.RevisionID, b.DatabaseID).Scan)
}

func (q querier) addJob(ctx context.Context, r domain.JobRun, ms int64) error {
	spec, err := json.Marshal(r.Spec)
	if err != nil {
		return err
	}
	return q.exec(ctx, `INSERT INTO job_runs (id, installation_id, project_id, purpose, operation_id, rollout_id, revision_id, database_id, spec,
		network, generation, state, created_by, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.InstallationID, r.ProjectID, r.Purpose, r.OperationID, r.Migration.RolloutID, r.Migration.RevisionID, r.Migration.DatabaseID,
		string(spec), r.Network, r.Generation, domain.JobPending, r.CreatedBy, ms)
}

func (q querier) addAdHocJob(ctx context.Context, t *domain.Task, d domain.Database, n domain.NewTask, ms int64) error {
	if err := d.CheckSecretFiles(n.Job.SecretFiles, "job"); err != nil {
		return err
	}
	t.JobRunID = domain.JobRunID(newID("spj"))
	return q.addJob(ctx, domain.JobRun{ID: t.JobRunID, InstallationID: t.InstallationID, ProjectID: t.ProjectID, Purpose: n.Purpose,
		OperationID: t.ID, Spec: n.Job, Network: d.Network, Generation: t.Generation, CreatedBy: n.CreatedBy}, ms)
}

// JobRun implements domain.JobStore.
func (s *Store) JobRun(ctx context.Context, id domain.JobRunID) (domain.JobRun, error) {
	return s.reader().job(ctx, id)
}

// Migration implements domain.JobStore.
func (s *Store) Migration(ctx context.Context, b domain.MigrationBinding) (domain.JobRun, error) {
	return s.reader().migration(ctx, b)
}

// OpenJobs implements domain.JobStore.
func (s *Store) OpenJobs(ctx context.Context) ([]domain.JobRun, error) {
	return all(ctx, s.reader(), scanJob, `SELECT `+jobColumns+` FROM job_runs WHERE state NOT IN ('succeeded', 'failed') ORDER BY created_at, id`)
}

// RecordMigration implements domain.JobStore.
func (s *Store) RecordMigration(ctx context.Context, r domain.JobRun) (run domain.JobRun, err error) {
	if err := errors.Join(r.Migration.Validate(), r.Spec.Validate("release.pre_switch_job")); err != nil {
		return run, err
	}
	err = s.tx(ctx, func(q querier) error {
		run, err = q.migration(ctx, r.Migration)
		if !errors.Is(err, domain.ErrNotFound) {
			return err
		}
		i, err := q.installation(ctx, r.InstallationID)
		if err != nil {
			return err
		}
		if err := changeable(i, r.Generation); err != nil {
			return err
		}
		d, err := q.database(ctx, `installation_id = ?`, i.ID)
		if err != nil {
			return err
		}
		if d.ID != r.Migration.DatabaseID {
			return fmt.Errorf("database %s: %w", r.Migration.DatabaseID, domain.ErrNotFound)
		}
		if err := d.CheckSecretFiles(r.Spec.SecretFiles, "release.pre_switch_job"); err != nil {
			return err
		}
		r.ID, r.ProjectID, r.Network, r.Purpose, r.OperationID = domain.JobRunID(newID("spj")), i.ProjectID, d.Network, domain.JobMigration, ""
		if err := q.addJob(ctx, r, now()); err != nil {
			return err
		}
		run, err = q.job(ctx, r.ID)
		return err
	})
	if err != nil {
		return domain.JobRun{}, fmt.Errorf("record migration: %w", err)
	}
	return run, nil
}

// BeginJob implements domain.JobStore.
func (s *Store) BeginJob(ctx context.Context, r domain.JobRun) (run domain.JobRun, err error) {
	var before int64
	if !r.StartedAt.IsZero() {
		before = r.StartedAt.UnixMilli()
	}
	err = s.tx(ctx, func(q querier) error {
		if err := q.change(ctx, fmt.Errorf("job run %s: %w", r.ID, domain.ErrStale), `UPDATE job_runs SET state = ?, started_at = ?
			WHERE id = ? AND state = ? AND started_at = ? AND state IN ('pending', 'running')`,
			domain.JobRunning, max(now(), before+1), r.ID, r.State, before); err != nil {
			return err
		}
		run, err = q.job(ctx, r.ID)
		return err
	})
	return run, err
}

// EndJob implements domain.JobStore.
func (s *Store) EndJob(ctx context.Context, id domain.JobRunID, state domain.JobState, exitCode *int32, code domain.FailureCode) error {
	if !state.Ended() && state != domain.JobUnknown {
		return fmt.Errorf("job state %q: %w", state, domain.ErrInvalid)
	}
	var finished int64
	if state.Ended() {
		finished = now()
	}
	return s.tx(ctx, func(q querier) error {
		return q.change(ctx, fmt.Errorf("job run %s has ended: %w", id, domain.ErrStale), `UPDATE job_runs SET state = ?, exit_code = ?, code = ?, finished_at = ?
			WHERE id = ? AND state NOT IN ('succeeded', 'failed')`, state, exitCode, code, finished, id)
	})
}

// JobApprovals implements domain.Approvals.
func (s *Store) JobApprovals(ctx context.Context, id domain.InstallationID) ([]domain.JobApproval, error) {
	q := s.reader()
	e, err := q.enrollmentOf(ctx, id)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return nil, err
	}
	network := e.NetworkCIDR // until there is a network with an ID
	if d, err := q.database(ctx, `installation_id = ?`, id); err == nil {
		network = d.Network
	} else if !errors.Is(err, domain.ErrNotFound) {
		return nil, err
	}
	stored, err := all(ctx, q, func(scan func(...any) error) (a domain.JobApproval, err error) {
		text, err := scanText(scan)
		if err != nil {
			return a, err
		}
		return a, json.Unmarshal([]byte(text), &a)
	}, `SELECT approval FROM job_approvals WHERE installation_id = ? ORDER BY created_at, approval`, id)
	for _, a := range e.Jobs {
		a.Network = network
		stored = append(stored, a)
	}
	return stored, err
}

// ApproveJob records an operator's approval. No request to the API leads here.
func (s *Store) ApproveJob(ctx context.Context, id domain.InstallationID, a domain.JobApproval) error {
	if err := a.Validate(); err != nil {
		return err
	}
	text, err := json.Marshal(a)
	if err != nil {
		return err
	}
	return s.tx(ctx, func(q querier) error {
		return q.exec(ctx, `INSERT INTO job_approvals (installation_id, approval, created_at) VALUES (?, ?, ?) ON CONFLICT DO NOTHING`, id, string(text), now())
	})
}

// RevokeJob takes an approval back.
func (s *Store) RevokeJob(ctx context.Context, id domain.InstallationID, a domain.JobApproval) error {
	text, err := json.Marshal(a)
	if err != nil {
		return err
	}
	return s.tx(ctx, func(q querier) error {
		return q.change(ctx, domain.ErrNotFound, `DELETE FROM job_approvals WHERE installation_id = ? AND approval = ?`, id, string(text))
	})
}
