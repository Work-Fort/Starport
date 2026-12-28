// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/Work-Fort/Starport/internal/app"
	"github.com/Work-Fort/Starport/internal/domain"
	"github.com/Work-Fort/Starport/internal/infra/dbtest"
	"github.com/Work-Fort/Starport/internal/infra/sqlstore"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// fakeRuntime outlives the service, as a real one does. It keeps the promises
// of domain.Runtime.
type fakeRuntime struct {
	resources map[domain.InstallationID]domain.Observation
	made      int
	applied   int
	before    func(domain.Operation) error // runs before a change is made
	after     func(domain.Operation) error // runs once it is made
}

func newRuntime() *fakeRuntime {
	return &fakeRuntime{resources: map[domain.InstallationID]domain.Observation{}}
}

func (r *fakeRuntime) Observe(ctx context.Context, id domain.InstallationID) (domain.Observation, error) {
	return r.resources[id], ctx.Err()
}

func (r *fakeRuntime) Apply(_ context.Context, op domain.Operation) (domain.Observation, error) {
	if r.before != nil {
		if err := r.before(op); err != nil {
			return domain.Observation{}, err
		}
	}
	seen := r.resources[op.InstallationID]
	if seen.Generation > op.Generation {
		return seen, domain.ErrStale
	}
	if seen.ResourceID == "" {
		r.made++
		seen.ResourceID = fmt.Sprintf("res_%d", r.made)
	}
	r.applied++
	seen.Generation, seen.State = op.Generation, op.Desired
	r.resources[op.InstallationID] = seen
	if r.after != nil {
		if err := r.after(op); err != nil {
			return domain.Observation{}, err
		}
	}
	return seen, nil
}

// service is the part of the daemon that a restart replaces.
type service struct {
	*testing.T
	db      string
	runtime *fakeRuntime
	store   *sqlstore.Store
	*app.Reconciler
}

func eachService(t *testing.T, test func(s *service)) {
	t.Parallel()
	dbtest.Each(t, func(t *testing.T, db string) {
		s := &service{T: t, db: db, runtime: newRuntime()}
		s.open()
		defer func() { must(t, s.store.Close()) }()
		test(s)
	})
}

func (s *service) open() {
	s.Helper()
	store, err := sqlstore.Open(s.Context(), s.db)
	must(s.T, err)
	s.store, s.Reconciler = store, app.NewReconciler(store, s.runtime)
}

func (s *service) restart() {
	s.Helper()
	must(s.T, s.store.Close())
	s.open()
}

func (s *service) create(name string) domain.Installation {
	s.Helper()
	i, _, err := s.store.CreateInstallation(s.Context(), domain.NewInstallation{ProjectID: "prj_a", Name: name,
		Desired: domain.DesiredRunning, IdempotencyKey: name})
	must(s.T, err)
	return i
}

// expect checks what was recorded, and how much is left to do.
func (s *service) expect(id domain.InstallationID, observed domain.Observation, pending int) {
	s.Helper()
	i, err := s.store.Installation(s.Context(), id)
	must(s.T, err)
	if i.Observed != observed {
		s.Errorf("observed %+v, want %+v", i.Observed, observed)
	}
	ops, err := s.store.PendingOperations(s.Context(), 10)
	must(s.T, err)
	if len(ops) != pending {
		s.Errorf("%d operations are pending, want %d", len(ops), pending)
	}
}

func TestReconcileStartsAndStops(t *testing.T) {
	eachService(t, func(s *service) {
		i := s.create("web")
		must(s.T, s.Pass(s.Context()))
		s.expect(i.ID, domain.Observation{ResourceID: "res_1", Generation: 1, State: domain.DesiredRunning}, 0)
		_, err := s.store.SetDesired(s.Context(), i.ID, 1, domain.DesiredStopped)
		must(s.T, err)
		must(s.T, s.Pass(s.Context()))
		s.expect(i.ID, domain.Observation{ResourceID: "res_1", Generation: 2, State: domain.DesiredStopped}, 0)
		must(s.T, s.Pass(s.Context()))
		if s.runtime.applied != 2 {
			s.Errorf("applied %d times, want 2", s.runtime.applied)
		}
	})
}

// TestReconcileAfterARestart stops the service at each point of an operation.
func TestReconcileAfterARestart(t *testing.T) {
	for name, stopAt := range map[string]func(r *fakeRuntime, stop func(domain.Operation) error){
		"before the change": func(r *fakeRuntime, stop func(domain.Operation) error) { r.before = stop },
		"after the change":  func(r *fakeRuntime, stop func(domain.Operation) error) { r.after = stop },
	} {
		t.Run(name, func(t *testing.T) {
			eachService(t, func(s *service) {
				i := s.create("web")
				ctx, cancel := context.WithCancel(s.Context())
				defer cancel()
				stopAt(s.runtime, func(domain.Operation) error { cancel(); return ctx.Err() })
				if err := s.Pass(ctx); !errors.Is(err, context.Canceled) {
					s.Fatalf("got %v", err)
				}
				s.expect(i.ID, domain.Observation{}, 1)

				s.runtime.before, s.runtime.after = nil, nil
				s.restart()
				must(s.T, s.Pass(s.Context()))
				s.expect(i.ID, domain.Observation{ResourceID: "res_1", Generation: 1, State: domain.DesiredRunning}, 0)
				if s.runtime.made != 1 || s.runtime.applied != 1 {
					s.Errorf("made %d resources in %d changes, want one", s.runtime.made, s.runtime.applied)
				}
			})
		})
	}
}

// TestReconcileWhileTheGoalMoves changes the desired state during a change.
func TestReconcileWhileTheGoalMoves(t *testing.T) {
	eachService(t, func(s *service) {
		i := s.create("web")
		s.runtime.after = func(domain.Operation) error {
			s.runtime.after = nil
			_, err := s.store.SetDesired(s.Context(), i.ID, 1, domain.DesiredStopped)
			return err
		}
		must(s.T, s.Pass(s.Context()))
		s.expect(i.ID, domain.Observation{}, 1) // the late result was refused
		s.restart()
		must(s.T, s.Pass(s.Context()))
		s.expect(i.ID, domain.Observation{ResourceID: "res_1", Generation: 2, State: domain.DesiredStopped}, 0)
	})
}

func TestReconcileRetriesFailures(t *testing.T) {
	eachService(t, func(s *service) {
		bad, good := s.create("bad"), s.create("good")
		broken := errors.New("no capacity")
		s.runtime.before = func(op domain.Operation) error {
			if op.InstallationID == bad.ID {
				return broken
			}
			return nil
		}
		for range 2 {
			if err := s.Pass(s.Context()); !errors.Is(err, broken) {
				s.Fatalf("got %v", err)
			}
			s.restart()
		}
		s.expect(bad.ID, domain.Observation{}, 1)
		s.expect(good.ID, domain.Observation{ResourceID: "res_1", Generation: 1, State: domain.DesiredRunning}, 1)
		ops, err := s.store.PendingOperations(s.Context(), 10)
		must(s.T, err)
		if len(ops) != 1 || ops[0].Attempts != 2 {
			s.Errorf("%+v", ops)
		}
		s.runtime.before = nil
		must(s.T, s.Pass(s.Context()))
		s.expect(bad.ID, domain.Observation{ResourceID: "res_2", Generation: 1, State: domain.DesiredRunning}, 0)
	})
}
