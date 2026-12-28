// SPDX-License-Identifier: Apache-2.0

package sqlstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/Work-Fort/Starport/internal/domain"
)

const (
	installationColumns = `id, project_id, name, desired, generation, resource_id, observed_generation, observed_state, created_at, updated_at`
	operationColumns    = `id, installation_id, generation, desired, status, attempts, created_at, updated_at`
)

func scanInstallation(scan func(...any) error) (i domain.Installation, err error) {
	var created, updated int64
	err = scan(&i.ID, &i.ProjectID, &i.Name, &i.Desired, &i.Generation, &i.Observed.ResourceID,
		&i.Observed.Generation, &i.Observed.State, &created, &updated)
	i.CreatedAt, i.UpdatedAt = at(created), at(updated)
	return i, notFound(err)
}

func scanOperation(scan func(...any) error) (o domain.Operation, err error) {
	var created, updated int64
	err = scan(&o.ID, &o.InstallationID, &o.Generation, &o.Desired, &o.Status, &o.Attempts, &created, &updated)
	o.CreatedAt, o.UpdatedAt = at(created), at(updated)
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

func (q querier) addOperation(ctx context.Context, id domain.InstallationID, generation int64, desired domain.DesiredState, ms int64) (domain.Operation, error) {
	o := domain.Operation{ID: domain.OperationID(newID("op")), InstallationID: id, Generation: generation, Desired: desired,
		Status: domain.OperationPending, CreatedAt: at(ms), UpdatedAt: at(ms)}
	return o, q.exec(ctx, `INSERT INTO operations (`+operationColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		o.ID, o.InstallationID, o.Generation, o.Desired, o.Status, o.Attempts, ms, ms)
}

// CreateInstallation implements domain.InstallationStore.
func (s *Store) CreateInstallation(ctx context.Context, n domain.NewInstallation) (i domain.Installation, o domain.Operation, err error) {
	if err := n.Validate(); err != nil {
		return i, o, err
	}
	request, err := json.Marshal([]string{n.Name, string(n.Desired)})
	if err != nil {
		return i, o, err
	}
	err = s.tx(ctx, func(q querier) error {
		var before string
		var made domain.OperationID
		err := q.row(ctx, `SELECT request, operation_id FROM idempotency WHERE project_id = ? AND key = ?`,
			n.ProjectID, n.IdempotencyKey).Scan(&before, &made)
		if err == nil {
			if before != string(request) {
				return domain.ErrIdempotencyMismatch
			}
			if o, err = q.operation(ctx, made); err != nil {
				return err
			}
			i, err = q.installation(ctx, o.InstallationID)
			return err
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}

		taken, err := q.exists(ctx, `SELECT id FROM installations WHERE project_id = ? AND name = ?`, n.ProjectID, n.Name)
		if err != nil {
			return err
		}
		if taken {
			return fmt.Errorf("installation %q %w", n.Name, domain.ErrConflict)
		}
		ms := now()
		i = domain.Installation{ID: domain.InstallationID(newID("ins")), ProjectID: n.ProjectID, Name: n.Name,
			Desired: n.Desired, Generation: 1, CreatedAt: at(ms), UpdatedAt: at(ms)}
		if err := q.exec(ctx, `INSERT INTO installations (id, project_id, name, desired, generation, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`, i.ID, i.ProjectID, i.Name, i.Desired, i.Generation, ms, ms); err != nil {
			return err
		}
		if o, err = q.addOperation(ctx, i.ID, i.Generation, i.Desired, ms); err != nil {
			return err
		}
		return q.exec(ctx, `INSERT INTO idempotency (project_id, key, request, operation_id, created_at) VALUES (?, ?, ?, ?, ?)`,
			n.ProjectID, n.IdempotencyKey, string(request), o.ID, ms)
	})
	if err != nil {
		return domain.Installation{}, domain.Operation{}, fmt.Errorf("create installation: %w", err)
	}
	return i, o, nil
}

// Installation implements domain.InstallationStore.
func (s *Store) Installation(ctx context.Context, id domain.InstallationID) (domain.Installation, error) {
	return s.reader().installation(ctx, id)
}

// SetDesired implements domain.InstallationStore.
func (s *Store) SetDesired(ctx context.Context, id domain.InstallationID, expected int64, desired domain.DesiredState) (o domain.Operation, err error) {
	if err := desired.Validate(); err != nil {
		return o, err
	}
	err = s.tx(ctx, func(q querier) error {
		i, err := q.installation(ctx, id)
		if err != nil {
			return err
		}
		if i.Generation != expected {
			return fmt.Errorf("installation %s is at generation %d, not %d: %w", id, i.Generation, expected, domain.ErrStale)
		}
		ms := now()
		if err := q.exec(ctx, `UPDATE operations SET status = ?, updated_at = ? WHERE installation_id = ? AND status = ?`,
			domain.OperationSuperseded, ms, id, domain.OperationPending); err != nil {
			return err
		}
		if err := q.exec(ctx, `UPDATE installations SET desired = ?, generation = ?, updated_at = ? WHERE id = ?`,
			desired, expected+1, ms, id); err != nil {
			return err
		}
		o, err = q.addOperation(ctx, id, expected+1, desired, ms)
		return err
	})
	if err != nil {
		return domain.Operation{}, fmt.Errorf("set desired state: %w", err)
	}
	return o, nil
}

// PendingOperations implements domain.OperationQueue.
func (s *Store) PendingOperations(ctx context.Context, limit int) ([]domain.Operation, error) {
	return all(ctx, s.reader(), scanOperation,
		`SELECT `+operationColumns+` FROM operations WHERE status = 'pending' ORDER BY updated_at, id LIMIT ?`, limit)
}

// pending returns an operation that may still change.
func (q querier) pending(ctx context.Context, id domain.OperationID) (domain.Operation, error) {
	o, err := q.operation(ctx, id)
	if err == nil && o.Status != domain.OperationPending {
		err = fmt.Errorf("operation %s is %s: %w", id, o.Status, domain.ErrStale)
	}
	return o, err
}

// CompleteOperation implements domain.OperationQueue.
func (s *Store) CompleteOperation(ctx context.Context, id domain.OperationID, reached domain.Observation) error {
	return s.tx(ctx, func(q querier) error {
		o, err := q.pending(ctx, id)
		if err != nil {
			return err
		}
		if reached.Generation != o.Generation || reached.State != o.Desired {
			return fmt.Errorf("operation %s asked for something else: %w", id, domain.ErrStale)
		}
		ms := now()
		if err := q.exec(ctx, `UPDATE operations SET status = ?, updated_at = ? WHERE id = ?`, domain.OperationSucceeded, ms, id); err != nil {
			return err
		}
		return q.exec(ctx, `UPDATE installations SET resource_id = ?, observed_generation = ?, observed_state = ?, updated_at = ? WHERE id = ?`,
			reached.ResourceID, reached.Generation, reached.State, ms, o.InstallationID)
	})
}

// RetryOperation implements domain.OperationQueue.
func (s *Store) RetryOperation(ctx context.Context, id domain.OperationID) error {
	return s.tx(ctx, func(q querier) error {
		if _, err := q.pending(ctx, id); err != nil {
			return err
		}
		return q.exec(ctx, `UPDATE operations SET attempts = attempts + 1, updated_at = ? WHERE id = ?`, now(), id)
	})
}
