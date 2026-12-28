// SPDX-License-Identifier: Apache-2.0

package sqlstore_test

import (
	"errors"
	"os"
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

func request(name string) domain.NewInstallation {
	return domain.NewInstallation{ProjectID: "prj_a", Name: name, Desired: domain.DesiredRunning, IdempotencyKey: "key-" + name}
}

func create(t *testing.T, s *sqlstore.Store, name string) (domain.Installation, domain.Operation) {
	t.Helper()
	i, o, err := s.CreateInstallation(t.Context(), request(name))
	must(t, err)
	return i, o
}

func pending(t *testing.T, s *sqlstore.Store) []domain.Operation {
	t.Helper()
	ops, err := s.PendingOperations(t.Context(), 10)
	must(t, err)
	return ops
}

func TestCreate(t *testing.T) {
	contract(t, func(t *testing.T, s *sqlstore.Store) {
		i, o := create(t, s, "web")
		if !strings.HasPrefix(string(i.ID), "ins_") || !strings.HasPrefix(string(o.ID), "op_") || i.Generation != 1 ||
			o.InstallationID != i.ID || o.Generation != 1 || o.Status != domain.OperationPending || i.Observed != (domain.Observation{}) {
			t.Fatalf("%+v %+v", i, o)
		}
		again, sameOp := create(t, s, "web")
		if again != i || sameOp != o {
			t.Errorf("the repeated request returned %+v %+v, want %+v %+v", again, sameOp, i, o)
		}
		if read, err := s.Installation(t.Context(), i.ID); err != nil || read != i {
			t.Errorf("read %+v, %v", read, err)
		}

		other := request("web")
		other.Desired = domain.DesiredStopped
		_, _, err := s.CreateInstallation(t.Context(), other)
		want(t, err, domain.ErrIdempotencyMismatch)
		other = request("web")
		other.IdempotencyKey = "another"
		_, _, err = s.CreateInstallation(t.Context(), other)
		want(t, err, domain.ErrConflict)
		// Names and keys belong to a project.
		other = request("web")
		other.ProjectID = "prj_b"
		if b, _, err := s.CreateInstallation(t.Context(), other); err != nil || b.ID == i.ID {
			t.Errorf("project B got %+v, %v", b, err)
		}
		if n := len(pending(t, s)); n != 2 {
			t.Errorf("%d operations are pending, want 2", n)
		}
		_, err = s.Installation(t.Context(), "ins_none")
		want(t, err, domain.ErrNotFound)
	})
}

func TestRefusesInvalidRequests(t *testing.T) {
	contract(t, func(t *testing.T, s *sqlstore.Store) {
		for _, spoil := range []func(*domain.NewInstallation){
			func(n *domain.NewInstallation) { n.ProjectID = "" },
			func(n *domain.NewInstallation) { n.Name = "" },
			func(n *domain.NewInstallation) { n.IdempotencyKey = "" },
			func(n *domain.NewInstallation) { n.Desired = "paused" },
		} {
			n := request("web")
			spoil(&n)
			_, _, err := s.CreateInstallation(t.Context(), n)
			want(t, err, domain.ErrInvalid)
		}
		i, _ := create(t, s, "web")
		_, err := s.SetDesired(t.Context(), i.ID, 1, "")
		want(t, err, domain.ErrInvalid)
	})
}

func TestNewerGenerationsFenceOlderOnes(t *testing.T) {
	contract(t, func(t *testing.T, s *sqlstore.Store) {
		ctx := t.Context()
		i, first := create(t, s, "web")
		second, err := s.SetDesired(ctx, i.ID, 1, domain.DesiredStopped)
		must(t, err)
		if second.Generation != 2 {
			t.Fatalf("%+v", second)
		}
		_, err = s.SetDesired(ctx, i.ID, 1, domain.DesiredRunning)
		want(t, err, domain.ErrStale)
		_, err = s.SetDesired(ctx, "ins_none", 1, domain.DesiredRunning)
		want(t, err, domain.ErrNotFound)

		late := domain.Observation{ResourceID: "r", Generation: 1, State: domain.DesiredRunning}
		want(t, s.CompleteOperation(ctx, first.ID, late), domain.ErrStale)
		want(t, s.RetryOperation(ctx, first.ID), domain.ErrStale)
		want(t, s.CompleteOperation(ctx, second.ID, late), domain.ErrStale)
		want(t, s.CompleteOperation(ctx, "op_none", late), domain.ErrNotFound)
		if got, err := s.Installation(ctx, i.ID); err != nil || got.Observed != (domain.Observation{}) {
			t.Fatalf("a late completion changed it: %+v, %v", got, err)
		}

		reached := domain.Observation{ResourceID: "r", Generation: 2, State: domain.DesiredStopped}
		must(t, s.CompleteOperation(ctx, second.ID, reached))
		want(t, s.CompleteOperation(ctx, second.ID, reached), domain.ErrStale)
		if got, err := s.Installation(ctx, i.ID); err != nil || got.Observed != reached || got.Generation != 2 {
			t.Fatalf("%+v, %v", got, err)
		}
		if left := pending(t, s); len(left) != 0 {
			t.Errorf("still pending: %+v", left)
		}
	})
}

func TestRetriesGoLast(t *testing.T) {
	contract(t, func(t *testing.T, s *sqlstore.Store) {
		_, a := create(t, s, "a")
		time.Sleep(5 * time.Millisecond) // times are kept in milliseconds
		_, b := create(t, s, "b")
		time.Sleep(5 * time.Millisecond)
		must(t, s.RetryOperation(t.Context(), a.ID))
		ops := pending(t, s)
		if len(ops) != 2 || ops[0].ID != b.ID || ops[1].ID != a.ID || ops[1].Attempts != 1 {
			t.Fatalf("%+v", ops)
		}
		if one, err := s.PendingOperations(t.Context(), 1); err != nil || len(one) != 1 || one[0].ID != b.ID {
			t.Fatalf("%+v, %v", one, err)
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
			wg.Go(func() { _, errs[n] = s.SetDesired(t.Context(), i.ID, 1, domain.DesiredStopped) })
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
		if won != 1 || len(pending(t, s)) != 1 {
			t.Errorf("%d changes won, %d operations are pending", won, len(pending(t, s)))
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
