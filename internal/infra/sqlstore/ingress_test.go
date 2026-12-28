// SPDX-License-Identifier: Apache-2.0

package sqlstore_test

import (
	"testing"

	"github.com/Work-Fort/Starport/internal/domain"
	"github.com/Work-Fort/Starport/internal/infra/sqlstore"
)

func target(revision, host string) domain.IngressTarget {
	return domain.IngressTarget{RevisionID: revision, Node: "n", WorkloadID: "vm_" + revision, Endpoint: "front",
		Intent:  domain.IngressIntent{Slot: "main", Component: "web", Port: "http", Visibility: domain.VisibilityInternalPrivate},
		Address: domain.Address{Protocol: domain.ProtocolHTTP, Host: host, Port: 30000}}
}

func TestEndpointWritesAndGenerations(t *testing.T) {
	contract(t, func(t *testing.T, s *sqlstore.Store) {
		ctx := t.Context()
		i, _ := create(t, s, "web")
		slot := domain.IngressSlot{InstallationID: i.ID, Name: "main", ProjectID: i.ProjectID, EndpointSource: "starport", RouteID: "rt_1", EndpointID: "ep_1",
			Host: "web.example.com", Listener: domain.Listener{Scope: domain.ScopePrivate, Address: "10.0.0.5", Protocol: domain.ProtocolHTTPS, Port: 443},
			Access: domain.Access{Mode: domain.AccessAuthenticated}, ProxySources: []string{"10.0.0.5"}}
		must(t, s.ApproveIngressSlot(ctx, slot))
		_, err := s.IngressBinding(ctx, i.ID, "main")
		want(t, err, domain.ErrNotFound)

		old, candidate := target("spr_1", "10.0.1.1"), target("spr_2", "10.0.1.2")
		write := domain.EndpointWrite{InstallationID: i.ID, Slot: "main", Generation: 1, BaseRevision: 5}
		id, err := s.BeginEndpointWrite(ctx, write, &old)
		must(t, err)
		bound := domain.IngressBinding{InstallationID: i.ID, Generation: 1, Intent: old.Intent, State: domain.BindingBound, RevisionID: "spr_1", EndpointRevision: 5}
		want(t, s.RecordBinding(ctx, bound, old), domain.ErrStale) // the write may still happen
		must(t, s.EndEndpointWrite(ctx, id))
		must(t, s.RecordBinding(ctx, bound, old))
		_, err = s.BeginEndpointWrite(ctx, write, &candidate)
		must(t, err)

		_, err = s.Submit(ctx, change(domain.OperationStop, i.ID, 1, "stop"))
		must(t, err)
		_, err = s.BeginEndpointWrite(ctx, write, nil)
		want(t, err, domain.ErrStale)
		want(t, s.RecordBinding(ctx, bound, old), domain.ErrStale)

		// The newer generation finds the write, and everything it could lead to.
		for revision, unsettled := range map[int64]bool{5: true, 6: false} {
			if got, err := s.UnsettledWrite(ctx, i.ID, "main", revision); err != nil || got != unsettled {
				t.Errorf("unsettled at %d: %t, %v", revision, got, err)
			}
		}
		targets, active, err := s.IngressTargets(ctx, i.ID, "main")
		if err != nil || len(targets) != 2 || active == nil || *active != old {
			t.Fatalf("%+v, active %+v, %v", targets, active, err)
		}
		bound.Generation = 2
		want(t, s.RecordBinding(ctx, bound, old), domain.ErrStale)
		bound.EndpointRevision = 6
		must(t, s.RecordBinding(ctx, bound, old))
		if targets, active, err = s.IngressTargets(ctx, i.ID, "main"); err != nil || len(targets) != 1 || active == nil || *active != old {
			t.Fatalf("%+v, active %+v, %v", targets, active, err)
		}
	})
}
