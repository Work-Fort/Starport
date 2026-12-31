// SPDX-License-Identifier: Apache-2.0

package sqlstore_test

import (
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Work-Fort/Starport/internal/domain"
	"github.com/Work-Fort/Starport/internal/infra/dbtest"
	"github.com/Work-Fort/Starport/internal/infra/sqlstore"
)

// contract runs test on both databases, which must behave the same.
func contract(t *testing.T, test func(t *testing.T, s *sqlstore.Store)) {
	t.Parallel()
	dbtest.Each(t, func(t *testing.T, db string) {
		s, err := sqlstore.Open(t.Context(), db)
		must(t, err)
		defer func() { must(t, s.Close()) }()
		test(t, s)
	})
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func want(t *testing.T, err, target error) {
	t.Helper()
	if !errors.Is(err, target) {
		t.Fatalf("got %v, want %v", err, target)
	}
}

const digest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func release() *domain.Release {
	return &domain.Release{Components: []domain.Component{{Name: "web", Role: domain.RoleWorker,
		Image: domain.ImageRef{Repository: "repo", Digest: digest}, Cores: 1, MemoryMiB: 64}}}
}

func enrollment(slug, project string) domain.Enrollment {
	n := len(slug) + 16*len(project)
	return domain.Enrollment{ID: "enr_" + project + slug, ProjectID: project, Slug: slug, PinPrefix: project + slug + ".", PinCredential: "pin-" + project + slug,
		PullCredential: "pull", NetworkCIDR: fmt.Sprintf("10.%d.%d.0/24", n, slug[0])}
}

func request(slug string) domain.Change {
	return domain.Change{Kind: domain.OperationDeploy, Caller: "user:ann", ProjectID: "prja", Slug: slug, DisplayName: slug,
		EnrollmentID: "enr_prja" + slug, Release: release(), Key: "key-" + slug}
}

func change(kind domain.OperationKind, id domain.InstallationID, expected int64, key string) domain.Change {
	c := domain.Change{Kind: kind, Caller: "user:ann", ProjectID: "prja", Installation: id, Expected: expected, Key: key}
	if kind == domain.OperationRollout {
		c.Release = release()
	}
	return c
}

func create(t *testing.T, s *sqlstore.Store, slug string) (domain.Installation, domain.Operation) {
	t.Helper()
	must(t, s.ApplyOperator(t.Context(), domain.Operator{Enrollments: []domain.Enrollment{enrollment(slug, "prja")}}))
	o, err := s.Submit(t.Context(), request(slug))
	must(t, err)
	i, err := s.Installation(t.Context(), o.InstallationID)
	must(t, err)
	return i, o
}

func open(t *testing.T, s *sqlstore.Store) []domain.Operation {
	t.Helper()
	ops, err := s.OpenOperations(t.Context(), 10)
	must(t, err)
	return ops
}

func TestCreate(t *testing.T) {
	contract(t, func(t *testing.T, s *sqlstore.Store) {
		i, o := create(t, s, "web")
		if !strings.HasPrefix(string(i.ID), "spi_") || !strings.HasPrefix(string(o.ID), "spo_") || i.Generation != 1 ||
			o.InstallationID != i.ID || o.Generation != 1 || o.Status != domain.OperationPending || i.Observed != (domain.Observation{}) {
			t.Fatalf("%+v %+v", i, o)
		}
		if again, err := s.Submit(t.Context(), request("web")); err != nil || !reflect.DeepEqual(again, o) {
			t.Errorf("the repeated request returned %+v, %v, want %+v", again, err, o)
		}
		if read, err := s.Operation(t.Context(), o.ID); err != nil || !reflect.DeepEqual(read, o) {
			t.Errorf("read %+v, %v", read, err)
		}
		r, err := s.Revision(t.Context(), o.Revision)
		if err != nil || r.Sequence != 1 || r.InstallationID != i.ID || r.Release.Components[0].DrainSec == 0 {
			t.Errorf("read %+v, %v", r, err)
		}

		other := request("web")
		other.DisplayName = "Other"
		_, err = s.Submit(t.Context(), other)
		want(t, err, domain.ErrIdempotencyMismatch)
		other = request("web")
		other.Key = "another"
		_, err = s.Submit(t.Context(), other)
		want(t, err, domain.ErrConflict)
		_, err = s.Submit(t.Context(), request("unknown"))
		want(t, err, domain.ErrPermissionDenied)
		// Slugs belong to a project, and keys also to a caller.
		must(t, s.ApplyOperator(t.Context(), domain.Operator{Enrollments: []domain.Enrollment{enrollment("web", "prjb2")}}))
		other = request("web")
		other.ProjectID, other.EnrollmentID = "prjb2", "enr_prjb2web"
		if b, err := s.Submit(t.Context(), other); err != nil || b.InstallationID == i.ID {
			t.Errorf("project B got %+v, %v", b, err)
		}
		other = request("web")
		other.Caller = "user:bob"
		_, err = s.Submit(t.Context(), other)
		want(t, err, domain.ErrConflict)
		if n := len(open(t, s)); n != 2 {
			t.Errorf("%d operations are open, want 2", n)
		}
		_, err = s.Installation(t.Context(), "spi_none")
		want(t, err, domain.ErrNotFound)
	})
}

// TestBoundEnrollment: what an installation was made with stays, and access to
// secrets can be taken away.
func TestBoundEnrollment(t *testing.T) {
	contract(t, func(t *testing.T, s *sqlstore.Store) {
		i, _ := create(t, s, "web")
		e, err := s.Enrollment(t.Context(), i.EnrollmentID)
		if err != nil || e.BoundTo != i.ID {
			t.Fatalf("%+v, %v", e, err)
		}
		_, err = s.OpenEnrollment(t.Context(), "prja", "web")
		want(t, err, domain.ErrNotFound)
		moved := e
		moved.PinPrefix = "other."
		want(t, s.ApplyOperator(t.Context(), domain.Operator{Enrollments: []domain.Enrollment{moved}}), domain.ErrInvalid)
		e.Secrets = []string{"sec"}
		must(t, s.ApplyOperator(t.Context(), domain.Operator{Enrollments: []domain.Enrollment{e}}))
		if again, err := s.Enrollment(t.Context(), e.ID); err != nil || again.BoundTo != i.ID || len(again.Secrets) != 1 {
			t.Errorf("%+v, %v", again, err)
		}
		_, err = s.Settings(t.Context())
		want(t, err, domain.ErrUnavailable)
	})
}

func TestNewerGenerationsFenceOlderOnes(t *testing.T) {
	contract(t, func(t *testing.T, s *sqlstore.Store) {
		ctx := t.Context()
		i, first := create(t, s, "web")
		_, err := s.Submit(ctx, change(domain.OperationRollout, i.ID, 1, "r"))
		want(t, err, domain.ErrInProgress)
		second, err := s.Submit(ctx, change(domain.OperationStop, i.ID, 1, "s"))
		must(t, err)
		if second.Generation != 2 || second.Desired != domain.DesiredStopped {
			t.Fatalf("%+v", second)
		}
		_, err = s.Submit(ctx, change(domain.OperationStop, i.ID, 1, "t"))
		want(t, err, domain.ErrStale)
		_, err = s.Submit(ctx, change(domain.OperationStop, "spi_none", 1, "u"))
		want(t, err, domain.ErrNotFound)
		foreign := change(domain.OperationStop, i.ID, 2, "v")
		foreign.ProjectID = "prjb"
		_, err = s.Submit(ctx, foreign)
		want(t, err, domain.ErrNotFound)

		late := domain.Observation{ResourceID: "r", Generation: 1, State: domain.DesiredRunning}
		want(t, s.CompleteOperation(ctx, first.ID, late), domain.ErrStale)
		want(t, s.DeferOperation(ctx, first.ID, ""), domain.ErrStale)
		want(t, s.FailOperation(ctx, first.ID, domain.FailureDenied, ""), domain.ErrStale)
		want(t, s.CheckOpen(ctx, first.ID), domain.ErrStale)
		_, err = s.AddUnit(ctx, first.ID, domain.Unit{InstallationID: i.ID, Generation: 1, Component: "web", Name: "x"})
		want(t, err, domain.ErrStale)
		want(t, s.CompleteOperation(ctx, second.ID, late), domain.ErrStale)
		want(t, s.CompleteOperation(ctx, "spo_none", late), domain.ErrNotFound)
		if got, err := s.Installation(ctx, i.ID); err != nil || got.Observed != (domain.Observation{}) || got.ActiveRevision != "" {
			t.Fatalf("a late completion changed it: %+v, %v", got, err)
		}

		reached := domain.Observation{ResourceID: "r", Generation: 2, State: domain.DesiredStopped}
		must(t, s.CompleteOperation(ctx, second.ID, reached))
		want(t, s.CompleteOperation(ctx, second.ID, reached), domain.ErrStale)
		if got, err := s.Installation(ctx, i.ID); err != nil || got.Observed != reached || got.Generation != 2 {
			t.Fatalf("%+v, %v", got, err)
		}
		if left := open(t, s); len(left) != 0 {
			t.Errorf("still open: %+v", left)
		}
		// It never ran, so there is nothing to start again.
		_, err = s.Submit(ctx, change(domain.OperationStart, i.ID, 2, "w"))
		want(t, err, domain.ErrInvalid)
	})
}

func TestDeferredOperationsGoLast(t *testing.T) {
	contract(t, func(t *testing.T, s *sqlstore.Store) {
		_, a := create(t, s, "a")
		time.Sleep(5 * time.Millisecond) // times are kept in milliseconds
		_, b := create(t, s, "b")
		time.Sleep(5 * time.Millisecond)
		must(t, s.DeferOperation(t.Context(), a.ID, domain.FailureUnavailable))
		ops := open(t, s)
		if len(ops) != 2 || ops[0].ID != b.ID || ops[1].ID != a.ID || ops[1].Attempts != 1 ||
			ops[1].Status != domain.OperationBlocked || ops[1].Failure != domain.FailureUnavailable {
			t.Fatalf("%+v", ops)
		}
		must(t, s.DeferOperation(t.Context(), a.ID, ""))
		if o, err := s.Operation(t.Context(), a.ID); err != nil || o.Status != domain.OperationRunning || o.Failure != "" || o.Attempts != 1 {
			t.Errorf("%+v, %v", o, err)
		}
		if one, err := s.OpenOperations(t.Context(), 1); err != nil || len(one) != 1 || one[0].ID != b.ID {
			t.Fatalf("%+v, %v", one, err)
		}
	})
}

func TestUnitsAndPins(t *testing.T) {
	contract(t, func(t *testing.T, s *sqlstore.Store) {
		ctx := t.Context()
		i, o := create(t, s, "web")
		u, err := s.AddUnit(ctx, o.ID, domain.Unit{InstallationID: i.ID, Generation: 1, Component: "web", Revision: o.Revision, Name: "x"})
		must(t, err)
		u.ResourceID, u.Health, u.SecretsMissing, u.StartedAt = "vm_1", domain.UnitHealthy, true, u.CreatedAt
		must(t, s.SaveUnit(ctx, u))
		if again, err := s.AddUnit(ctx, o.ID, domain.Unit{InstallationID: i.ID, Generation: 1, Component: "web", Name: "x"}); err != nil || again != u {
			t.Errorf("got %+v, %v, want %+v", again, err, u)
		}
		must(t, s.RemoveUnit(ctx, u))
		if units, err := s.Units(ctx, i.ID); err != nil || len(units) != 0 {
			t.Errorf("%+v, %v", units, err)
		}
		p := domain.Pin{InstallationID: i.ID, Subject: domain.SubjectDatabase, Purpose: domain.PinRollback, Image: domain.ImageRef{Repository: "pg", Digest: digest}}
		must(t, s.SavePin(ctx, p))
		p.Revision, p.KeepUntil = 3, u.CreatedAt
		must(t, s.SavePin(ctx, p))
		if pins, err := s.Pins(ctx, i.ID); err != nil || len(pins) != 1 || pins[0] != p {
			t.Errorf("%+v, %v", pins, err)
		}
		must(t, s.RemovePin(ctx, p))
		if ids, err := s.SettledInstallations(ctx, "", 10); err != nil || len(ids) != 0 {
			t.Errorf("%v, %v", ids, err)
		}
		must(t, s.FailOperation(ctx, o.ID, domain.FailureNotReady, ""))
		if ids, err := s.SettledInstallations(ctx, "", 10); err != nil || len(ids) != 1 {
			t.Errorf("%v, %v", ids, err)
		}
	})
}

// TestOneOfManyWins changes the same generation from many sides at a time.
func TestOneOfManyWins(t *testing.T) {
	contract(t, func(t *testing.T, s *sqlstore.Store) {
		i, _ := create(t, s, "web")
		var wg sync.WaitGroup
		errs := make([]error, 8)
		for n := range errs {
			wg.Go(func() {
				_, errs[n] = s.Submit(t.Context(), change(domain.OperationStop, i.ID, 1, fmt.Sprint("key", n)))
			})
		}
		wg.Wait()
		won := 0
		for _, err := range errs {
			if err == nil {
				won++
			} else if !errors.Is(err, domain.ErrStale) {
				t.Error(err)
			}
		}
		if won != 1 || len(open(t, s)) != 1 {
			t.Errorf("%d changes won, %d operations are open", won, len(open(t, s)))
		}
	})
}

// TestOpenAtTheSameTime has processes of a rolling deploy migrate together.
func TestOpenAtTheSameTime(t *testing.T) {
	t.Parallel()
	dbtest.Each(t, func(t *testing.T, db string) {
		if !sqlstore.IsPostgres(db) {
			t.Skip("a SQLite file belongs to one process")
		}
		var wg sync.WaitGroup
		for range 3 {
			wg.Go(func() {
				s, err := sqlstore.Open(t.Context(), db)
				if err == nil {
					err = s.Close()
				}
				if err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
	})
}

func TestPingNoticesALostDatabase(t *testing.T) {
	t.Parallel()
	dbtest.Each(t, func(t *testing.T, db string) {
		s, err := sqlstore.Open(t.Context(), db)
		must(t, err)
		must(t, s.Ping(t.Context()))
		if sqlstore.IsPostgres(db) {
			must(t, s.Close())
		} else {
			defer func() { must(t, s.Close()) }()
			must(t, os.Remove(db))
		}
		if s.Ping(t.Context()) == nil {
			t.Error("it still answers")
		}
	})
}
