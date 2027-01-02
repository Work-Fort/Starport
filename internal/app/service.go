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
	// runs fails if the runtime can't run a release.
	runs func(domain.Release) error
	// imports says what may be imported. Without it nothing can be.
	imports *Importer
}

// NewService returns a Service.
func NewService(authority domain.Authority, enrollments domain.EnrollmentReader, store domain.InstallationStore) *Service {
	return &Service{authority: authority, enrollments: enrollments, store: store, runs: func(domain.Release) error { return nil }}
}

// Limit has the Service refuse each release for which runs fails, before it is recorded.
func (s *Service) Limit(runs func(domain.Release) error) *Service {
	s.runs = runs
	return s
}

// Import has the Service accept imports that m allows.
func (s *Service) Import(m *Importer) *Service {
	s.imports = m
	return s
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
func (s *Service) MayChange(ctx context.Context, who domain.Principal, project string, id domain.InstallationID, kind domain.OperationKind) error {
	want := domain.PermissionWrite
	if kind == domain.OperationUninstall {
		want = domain.PermissionAdmin
	}
	if err := s.authorize(ctx, who, project, id, want); err != nil || id == "" {
		return err
	}
	_, err := s.installation(ctx, project, id)
	return err
}

// Submit accepts a change, or returns the operation that the same request made
// before.
func (s *Service) Submit(ctx context.Context, c domain.Change) (domain.Operation, error) {
	if err := s.MayChange(ctx, c.Caller, c.ProjectID, c.Installation, c.Kind); err != nil {
		return domain.Operation{}, err
	}
	if len(c.Imports) > 0 {
		if err := domain.TooManyImports(c.Imports); err != nil {
			return domain.Operation{}, err
		}
		if err := s.imports.approved(ctx, c.Imports); err != nil {
			return domain.Operation{}, err
		}
	}
	if c.Kind == domain.OperationRollback {
		// What it goes back to must still be allowed. The store refuses a revision that
		// isn't there or is of another installation.
		r, err := s.store.Revision(ctx, c.Revision)
		if err != nil && !errors.Is(err, domain.ErrNotFound) {
			return domain.Operation{}, unavailable(err)
		}
		if err == nil && r.InstallationID == c.Installation {
			e, err := s.enrollment(ctx, c)
			if err != nil {
				return domain.Operation{}, err
			}
			r.Release.Migration = nil // a rollback doesn't run it
			if err := s.runs(r.Release); err != nil {
				return domain.Operation{}, err
			}
			if err := s.approve(ctx, c, e, r.Release); err != nil {
				return domain.Operation{}, err
			}
		}
	}
	if c.Kind == domain.OperationDeploy || c.Kind == domain.OperationRollout {
		e, err := s.enrollment(ctx, c)
		// Without an enrollment the store refuses c in any case.
		if len(c.Imports) > 0 && e.ID != "" && (err == nil || errors.Is(err, domain.ErrIdempotencyMismatch)) {
			if denied := s.imports.writable(ctx, e, c.Imports); denied != nil {
				return domain.Operation{}, denied
			}
		}
		if err != nil {
			return domain.Operation{}, err
		}
		c.EnrollmentID = e.ID
		if c.Release != nil {
			if err := s.runs(*c.Release); err != nil {
				return domain.Operation{}, err
			}
		}
		if e.ID != "" && c.Release != nil {
			if err := s.approve(ctx, c, e, *c.Release); err != nil {
				return domain.Operation{}, err
			}
		}
	}
	if c.EnrollmentID != "" {
		if err := s.unpaused(ctx, c); err != nil {
			return domain.Operation{}, err
		}
	}
	return s.store.Submit(ctx, c)
}

// unpaused refuses an app whose catalog pauses new installs right now, whatever the caller
// saw there before. It comes last, so that only a request that could be accepted asks the
// catalog.
func (s *Service) unpaused(ctx context.Context, c domain.Change) error {
	if s.imports == nil || c.Release == nil || c.Check() != nil { // the store says what is wrong
		return nil
	}
	if _, err := s.store.Replay(ctx, c); !errors.Is(err, domain.ErrNotFound) {
		return nil // it was accepted before, or the store refuses it
	}
	have := ""
	if c.Kind == domain.OperationRollout {
		i, err := s.installation(ctx, c.ProjectID, c.Installation)
		if err != nil {
			return err
		}
		if have, err = installed(ctx, s.store, i); err != nil {
			return unavailable(err)
		}
	}
	return s.imports.unpaused(ctx, c, have)
}

// enrollment returns the enrollment of the installation that c is about, or will
// create. It is empty if there is none for a new one: then the store refuses c,
// after it has looked whether the slug is taken. With ErrIdempotencyMismatch it is that of
// the installation that the key was used for.
func (s *Service) enrollment(ctx context.Context, c domain.Change) (domain.Enrollment, error) {
	id := c.Installation
	var mismatch error
	if c.Kind == domain.OperationDeploy {
		before, err := s.store.Replay(ctx, c)
		switch {
		case err == nil:
			id = before.InstallationID
		case errors.Is(err, domain.ErrIdempotencyMismatch):
			id, mismatch = before.InstallationID, err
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
	if err != nil {
		return e, unavailable(err)
	}
	return e, mismatch
}

// approve checks that an operator allows the installation what the release needs, and
// that both it and the caller have been granted every secret.
func (s *Service) approve(ctx context.Context, c domain.Change, e domain.Enrollment, r domain.Release) error {
	granted := func(ref, field string) error {
		ok := slices.Contains(e.Secrets, ref)
		if ok {
			var err error
			if ok, err = s.authority.MayUseSecret(ctx, c.Caller, ref); err != nil {
				return unavailable(err)
			}
		}
		if !ok && ref != "" { // an empty one is refused as invalid later
			return &domain.FieldError{Field: field, Problem: "the secret isn't granted to both the caller and the installation", Kind: domain.ErrPermissionDenied}
		}
		return nil
	}
	if err := r.EachSecretFile(func(files []domain.SecretFile, field string) error {
		for i, f := range files {
			if err := granted(f.Ref, fmt.Sprintf("%s.secret_files[%d].ref_id", field, i)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if r.Database != nil {
		if err := granted(r.Database.Credential.Ref, "release.database.credential_ref_id"); err != nil {
			return err
		}
		if e.RestoreCIDR == "" {
			return &domain.FieldError{Field: "release.database", Problem: "the installation has no network to check restores on", Kind: domain.ErrPermissionDenied}
		}
	}
	for i, in := range r.Ingress {
		field := fmt.Sprintf("release.ingress[%d]", i)
		slot, ok := e.Slot(in.Slot)
		if !ok && in.Slot != "" {
			return &domain.FieldError{Field: field + ".ingress_slot", Problem: "it isn't approved for the installation", Kind: domain.ErrPermissionDenied}
		}
		if in.Visibility == domain.VisibilityExternalPublic {
			if err := s.authorize(ctx, c.Caller, c.ProjectID, c.Installation, domain.PermissionPublishExternal); err != nil {
				return err
			}
		}
		if _, err := in.Visibility.Resolve(); ok && err == nil && !slot.Exposes(in.Visibility) { // an unknown one is refused as invalid later
			return &domain.FieldError{Field: field + ".visibility", Problem: "the ingress slot isn't approved for this visibility", Kind: domain.ErrExposureUnsupported}
		}
	}
	if m := r.Migration; m != nil && m.Image.Check("") == nil && r.Compatibility.CheckAutomatic() == nil { // otherwise it is refused as invalid later
		return domain.ApproveJob(e.Jobs, domain.JobMigration, e.NetworkCIDR, *m, "release.pre_switch_job")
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
	Task         *domain.Task      // nil if none is under way
	Units        []domain.Unit
	Pins         []domain.Pin
	Database     *domain.Database // nil if there never was one
	Bindings     []domain.IngressBinding
}

// Status returns the status of an installation that who may read.
func (s *Service) Status(ctx context.Context, who domain.Principal, project string, id domain.InstallationID) (Status, error) {
	i, err := s.Installation(ctx, who, project, id)
	if err != nil {
		return Status{}, err
	}
	return s.status(ctx, i)
}

func (s *Service) status(ctx context.Context, i domain.Installation) (out Status, err error) {
	id := i.ID
	out.Installation = i
	switch op, err := s.store.OpenOperation(ctx, id); {
	case err == nil:
		out.Open = &op
	case !errors.Is(err, domain.ErrNotFound):
		return out, err
	}
	switch t, err := s.store.OpenTask(ctx, id); {
	case err == nil:
		out.Task = &t
	case !errors.Is(err, domain.ErrNotFound):
		return out, err
	}
	switch d, err := s.store.Database(ctx, id); {
	case err == nil:
		out.Database = &d
	case !errors.Is(err, domain.ErrNotFound):
		return out, err
	}
	if out.Enrollment, err = s.enrollments.Enrollment(ctx, i.EnrollmentID); err != nil {
		return out, unavailable(err)
	}
	if out.Units, err = s.store.Units(ctx, id); err != nil {
		return out, err
	}
	if out.Bindings, err = s.store.Bindings(ctx, id); err != nil {
		return out, err
	}
	out.Pins, err = s.store.Pins(ctx, id)
	return out, err
}

// Projects returns the projects in which who may read something.
func (s *Service) Projects(ctx context.Context, who domain.Principal) ([]domain.ProjectAccess, error) {
	if who == "" {
		return nil, domain.ErrUnauthenticated
	}
	found, err := s.authority.Projects(ctx, who)
	return found, unavailable(err)
}

// Installations returns a page of those in the project that who may read.
func (s *Service) Installations(ctx context.Context, who domain.Principal, project string, uninstalled bool, after domain.Cursor, limit int) ([]Status, error) {
	grants, err := s.authority.Grants(ctx, who, project)
	if err != nil {
		return nil, unavailable(err)
	}
	ids := []domain.InstallationID{}
	for id, have := range grants {
		if slices.ContainsFunc(have, func(p domain.Permission) bool { return p.Includes(domain.PermissionRead) }) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil, domain.ErrNotFound
	}
	if slices.Contains(ids, "") {
		ids = nil // all
	}
	found, err := s.store.Installations(ctx, project, ids, uninstalled, after, limit)
	if err != nil {
		return nil, err
	}
	out := make([]Status, len(found))
	for n, i := range found {
		if out[n], err = s.status(ctx, i); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Lists returns the lists of an installation that who may read.
func (s *Service) Lists(ctx context.Context, who domain.Principal, project string, id domain.InstallationID) (domain.Lists, error) {
	_, err := s.Installation(ctx, who, project, id)
	return s.store, err
}

// JobRun returns a job run of an installation that who may read.
func (s *Service) JobRun(ctx context.Context, who domain.Principal, project string, id domain.InstallationID, run domain.JobRunID) (domain.JobRun, error) {
	if _, err := s.Installation(ctx, who, project, id); err != nil {
		return domain.JobRun{}, err
	}
	r, err := s.store.JobRun(ctx, run)
	if err == nil && r.InstallationID != id {
		return domain.JobRun{}, domain.ErrNotFound
	}
	return r, err
}
