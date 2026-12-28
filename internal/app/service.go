// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/Work-Fort/Starport/internal/domain"
)

// Service changes and reads installations for a caller. It checks each time what
// the caller may do, before anything else, also for a request that is repeated.
type Service struct {
	authority   domain.Authority
	enrollments domain.EnrollmentReader
	store       domain.InstallationStore
}

// NewService returns a Service.
func NewService(authority domain.Authority, enrollments domain.EnrollmentReader, store domain.InstallationStore) *Service {
	return &Service{authority: authority, enrollments: enrollments, store: store}
}

// authorize fails with ErrNotFound if who may not even read, with ErrPermissionDenied if who
// lacks want, and with ErrUnavailable if that can't be determined.
func (s *Service) authorize(ctx context.Context, who domain.Principal, project string, id domain.InstallationID, want domain.Permission) error {
	have, err := s.authority.Permissions(ctx, who, project, id)
	if err != nil {
		return unavailable(err)
	}
	may := func(p domain.Permission) bool {
		return slices.ContainsFunc(have, func(h domain.Permission) bool { return h.Includes(p) })
	}
	switch {
	case who == "":
		return domain.ErrUnauthenticated
	case !may(domain.PermissionRead):
		return domain.ErrNotFound
	case !may(want):
		return domain.ErrPermissionDenied
	}
	return nil
}

// MayChange checks whether who may change the installation, or make one in the
// project if id is empty. Callers use it before they read a request; Submit checks
// it again.
func (s *Service) MayChange(ctx context.Context, who domain.Principal, project string, id domain.InstallationID) error {
	if err := s.authorize(ctx, who, project, id, domain.PermissionWrite); err != nil || id == "" {
		return err
	}
	_, err := s.installation(ctx, project, id)
	return err
}

// Submit accepts a change, or returns the operation that the same request made
// before.
func (s *Service) Submit(ctx context.Context, c domain.Change) (domain.Operation, error) {
	if err := s.MayChange(ctx, c.Caller, c.ProjectID, c.Installation); err != nil {
		return domain.Operation{}, err
	}
	if c.Kind == domain.OperationUninstall {
		if err := s.authorize(ctx, c.Caller, c.ProjectID, c.Installation, domain.PermissionAdmin); err != nil {
			return domain.Operation{}, err
		}
	}
	if c.Kind == domain.OperationDeploy || c.Kind == domain.OperationRollout {
		e, err := s.enrollment(ctx, c)
		if err != nil {
			return domain.Operation{}, err
		}
		c.EnrollmentID = e.ID
		if e.ID != "" && c.Release != nil {
			if err := s.approve(ctx, c.Caller, e, *c.Release); err != nil {
				return domain.Operation{}, err
			}
		}
	}
	return s.store.Submit(ctx, c)
}

// enrollment returns the enrollment of the installation that c is about, or will
// create. It is empty if there is none for a new one: then the store refuses c,
// after it has looked whether the slug is taken.
func (s *Service) enrollment(ctx context.Context, c domain.Change) (domain.Enrollment, error) {
	id := c.Installation
	if c.Kind == domain.OperationDeploy {
		before, err := s.store.Replay(ctx, c)
		switch {
		case err == nil:
			id = before.InstallationID
		case !errors.Is(err, domain.ErrNotFound):
			return domain.Enrollment{}, err
		default:
			e, err := s.enrollments.OpenEnrollment(ctx, c.ProjectID, c.Slug)
			if errors.Is(err, domain.ErrNotFound) {
				return domain.Enrollment{}, nil
			}
			return e, unavailable(err)
		}
	}
	i, err := s.store.Installation(ctx, id)
	if err != nil {
		return domain.Enrollment{}, err
	}
	e, err := s.enrollments.Enrollment(ctx, i.EnrollmentID)
	if errors.Is(err, domain.ErrNotFound) {
		return e, fmt.Errorf("the installation isn't enrolled: %w", domain.ErrPermissionDenied)
	}
	return e, unavailable(err)
}

// approve checks that both the installation and the caller have been granted every
// secret.
func (s *Service) approve(ctx context.Context, who domain.Principal, e domain.Enrollment, r domain.Release) error {
	for i, c := range r.Components {
		for j, f := range c.SecretFiles {
			if f.Ref == "" {
				continue // refused as invalid later
			}
			ok := slices.Contains(e.Secrets, f.Ref)
			if ok {
				var err error
				if ok, err = s.authority.MayUseSecret(ctx, who, f.Ref); err != nil {
					return unavailable(err)
				}
			}
			if !ok {
				return &domain.FieldError{Field: fmt.Sprintf("release.components[%d].secret_files[%d].ref_id", i, j),
					Problem: "the secret isn't granted to both the caller and the installation", Kind: domain.ErrPermissionDenied}
			}
		}
	}
	return nil
}

func (s *Service) installation(ctx context.Context, project string, id domain.InstallationID) (domain.Installation, error) {
	i, err := s.store.Installation(ctx, id)
	if err == nil && i.ProjectID != project {
		return domain.Installation{}, domain.ErrNotFound
	}
	return i, err
}

// Installation returns an installation that who may read.
func (s *Service) Installation(ctx context.Context, who domain.Principal, project string, id domain.InstallationID) (domain.Installation, error) {
	if err := s.authorize(ctx, who, project, id, domain.PermissionRead); err != nil {
		return domain.Installation{}, err
	}
	return s.installation(ctx, project, id)
}

// Operation returns an operation of an installation that who may read.
func (s *Service) Operation(ctx context.Context, who domain.Principal, project string, id domain.InstallationID, op domain.OperationID) (domain.Operation, error) {
	if _, err := s.Installation(ctx, who, project, id); err != nil {
		return domain.Operation{}, err
	}
	o, err := s.store.Operation(ctx, op)
	if err == nil && o.InstallationID != id {
		return domain.Operation{}, domain.ErrNotFound
	}
	return o, err
}

// Revision returns a revision of an installation that who may read.
func (s *Service) Revision(ctx context.Context, who domain.Principal, project string, id domain.InstallationID, revision domain.RevisionID) (domain.Revision, error) {
	if _, err := s.Installation(ctx, who, project, id); err != nil {
		return domain.Revision{}, err
	}
	r, err := s.store.Revision(ctx, revision)
	if err == nil && r.InstallationID != id {
		return domain.Revision{}, domain.ErrNotFound
	}
	return r, err
}

// Status is what was found when Starport last looked.
type Status struct {
	Installation domain.Installation
	Enrollment   domain.Enrollment
	Open         *domain.Operation // nil if none is
	Units        []domain.Unit
	Pins         []domain.Pin
}

// Status returns the status of an installation that who may read.
func (s *Service) Status(ctx context.Context, who domain.Principal, project string, id domain.InstallationID) (out Status, err error) {
	if out.Installation, err = s.Installation(ctx, who, project, id); err != nil {
		return out, err
	}
	switch op, err := s.store.OpenOperation(ctx, id); {
	case err == nil:
		out.Open = &op
	case !errors.Is(err, domain.ErrNotFound):
		return out, err
	}
	if out.Enrollment, err = s.enrollments.Enrollment(ctx, out.Installation.EnrollmentID); err != nil {
		return out, unavailable(err)
	}
	if out.Units, err = s.store.Units(ctx, id); err != nil {
		return out, err
	}
	out.Pins, err = s.store.Pins(ctx, id)
	return out, err
}
