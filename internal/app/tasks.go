// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/Work-Fort/Starport/internal/domain"
)

// Tasks takes requests for database operations and ad hoc jobs. It only records
// them; the Worker does the work.
type Tasks struct {
	service *Service
	store   TaskStores
}

// TaskStores is what Tasks and the Worker keep their state in.
type TaskStores interface {
	domain.InstallationReader
	domain.EnrollmentReader
	domain.UninstallStore
	domain.DatabaseStore
	domain.TaskStore
	domain.JobStore
	domain.PinStore
	domain.Approvals
	// CheckOpen fails with ErrStale if the operation has ended.
	CheckOpen(ctx context.Context, id domain.OperationID) error
}

// NewTasks returns Tasks that keeps its state in store. service says who may do what.
func NewTasks(service *Service, store TaskStores) *Tasks {
	return &Tasks{service: service, store: store}
}

// permission says what a kind of task needs. Running a job is a right of its own.
func permission(kind domain.OperationKind) (domain.Permission, error) {
	switch kind {
	case domain.OperationBackup:
		return domain.PermissionWrite, nil
	case domain.OperationRestore, domain.OperationRotate:
		return domain.PermissionAdmin, nil
	case domain.OperationJob:
		return domain.PermissionRunJob, nil
	}
	return "", &domain.FieldError{Field: "kind", Problem: "unknown", Kind: domain.ErrInvalid}
}

// MayRequest checks whether caller may ask for a kind of task. Callers use it before
// they read a request; Request checks it again.
func (t *Tasks) MayRequest(ctx context.Context, caller domain.Principal, project string, id domain.InstallationID, kind domain.OperationKind) error {
	wanted, err := permission(kind)
	if err != nil {
		return err
	}
	if err := t.service.authorize(ctx, caller, project, id, wanted); err != nil {
		return err
	}
	_, err = t.service.installation(ctx, project, id)
	return err
}

// Operation returns t as callers see it.
func (t *Tasks) Operation(ctx context.Context, task domain.Task) (domain.Operation, error) {
	return t.service.store.Operation(ctx, task.ID)
}

// Request records what caller asks for, below project. Access and approvals are
// checked first, for a replay too, and a refusal stores nothing.
func (t *Tasks) Request(ctx context.Context, caller domain.Principal, project string, n domain.NewTask) (domain.Task, error) {
	n.CreatedBy = caller
	wanted, err := permission(n.Kind)
	if err != nil {
		return domain.Task{}, err
	}
	if err := t.service.authorize(ctx, caller, project, n.InstallationID, wanted); err != nil {
		return domain.Task{}, err
	}
	i, err := t.service.installation(ctx, project, n.InstallationID)
	if err != nil {
		return domain.Task{}, err
	}
	if err := n.CheckKey(); err != nil {
		return domain.Task{}, err
	}
	d, err := t.store.Database(ctx, i.ID)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return domain.Task{}, err
	}
	// Without a database or a purpose the store refuses it, after it has looked for
	// the key and the generation.
	if n.Kind == domain.OperationJob && err == nil && n.Purpose.AdHoc() {
		if _, err := approved(ctx, t.store, i, n.Purpose, d.Network, n.Job, "job"); err != nil {
			return domain.Task{}, err
		}
	}
	return t.store.CreateTask(ctx, n)
}

// approved checks what operators allow now: that one approval covers the job, and
// that the installation may still have each secret. Not knowing it is
// ErrUnavailable. It returns the enrollment.
func approved(ctx context.Context, store TaskStores, i domain.Installation, purpose domain.JobPurpose, network string, spec domain.JobSpec, field string) (domain.Enrollment, error) {
	e, err := enrolled(ctx, store, i)
	if err != nil {
		return e, err
	}
	approvals, err := store.JobApprovals(ctx, i.ID)
	if err != nil {
		return e, fmt.Errorf("approvals: %w", unavailable(err))
	}
	if err := domain.ApproveJob(approvals, purpose, network, spec, field); err != nil {
		return e, err
	}
	for n, f := range spec.SecretFiles {
		if !slices.Contains(e.Secrets, f.Ref) {
			return e, &domain.FieldError{Field: fmt.Sprintf("%s.secret_files[%d]", field, n),
				Problem: "the installation may not have the secret", Kind: domain.ErrPermissionDenied}
		}
	}
	return e, nil
}
