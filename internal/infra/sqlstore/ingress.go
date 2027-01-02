// SPDX-License-Identifier: Apache-2.0

package sqlstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/Work-Fort/Starport/internal/domain"
)

var (
	_ domain.IngressStore = (*Store)(nil)
	_ domain.SlotApprover = (*Store)(nil)
)

const (
	slotColumns = `installation_id, name, project_id, endpoint_source, route_id, endpoint_id, host, listener_scope, listener_address,
		listener_protocol, listener_port, access_mode, policy_ref, required_role_id, proxy_sources, updated_at,
		upstream_tls_server_name, upstream_tls_ca_source, upstream_tls_issuer_profile, visibility`
	bindingColumns = `installation_id, slot, generation, intent, state, route_id, endpoint_id, host, revision_id, verified,
		route_revision, endpoint_revision, verified_at`
	targetColumns = `protocol, host, port, revision_id, node, workload_id, endpoint_name, intent, active`
	ofSlot        = ` WHERE installation_id = ? AND slot = ?`
)

func scanSlot(scan func(...any) error) (s domain.IngressSlot, err error) {
	var sources string
	var updated int64
	if err := scan(&s.InstallationID, &s.Name, &s.ProjectID, &s.EndpointSource, &s.RouteID, &s.EndpointID, &s.Host,
		&s.Listener.Scope, &s.Listener.Address, &s.Listener.Protocol, &s.Listener.Port,
		&s.Access.Mode, &s.Access.PolicyRef, &s.Access.RequiredRoleID, &sources, &updated,
		&s.ServerName, &s.CASource, &s.IssuerProfile, &s.Visibility); err != nil {
		return s, notFound(err)
	}
	return s, json.Unmarshal([]byte(sources), &s.ProxySources)
}

type storedTarget struct {
	domain.IngressTarget
	active bool
}

func scanTarget(scan func(...any) error) (t storedTarget, err error) {
	var intent string
	var active int
	if err := scan(&t.Address.Protocol, &t.Address.Host, &t.Address.Port, &t.RevisionID, &t.Node, &t.WorkloadID, &t.Endpoint,
		&intent, &active); err != nil {
		return t, err
	}
	t.active = active == 1
	return t, json.Unmarshal([]byte(intent), &t.Intent)
}

func (q querier) slot(ctx context.Context, id domain.InstallationID, name string) (domain.IngressSlot, error) {
	return scanSlot(q.row(ctx, `SELECT `+slotColumns+` FROM ingress_slots WHERE installation_id = ? AND name = ?`, id, name).Scan)
}

// current refuses work for any generation but the present one.
func (q querier) current(ctx context.Context, id domain.InstallationID, generation int64) error {
	i, err := q.installation(ctx, id)
	if err == nil && i.Generation != generation {
		err = fmt.Errorf("installation %s is at generation %d, not %d: %w", id, i.Generation, generation, domain.ErrStale)
	}
	return err
}

// ApproveIngressSlot implements domain.SlotApprover.
func (s *Store) ApproveIngressSlot(ctx context.Context, slot domain.IngressSlot) error {
	return s.tx(ctx, func(q querier) error { return q.approveSlot(ctx, slot) })
}

func (q querier) approveSlot(ctx context.Context, slot domain.IngressSlot) (err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("approve ingress slot %q: %w", slot.Name, err)
		}
	}()
	if err := slot.Validate(); err != nil {
		return err
	}
	visibility, err := slot.Visibility.Resolve()
	if err != nil {
		return err
	}
	sources, err := json.Marshal(slot.ProxySources)
	if err != nil {
		return err
	}
	i, err := q.installation(ctx, slot.InstallationID)
	if err != nil {
		return err
	}
	if i.ProjectID != slot.ProjectID {
		return fmt.Errorf("the project of another installation is %w", domain.ErrInvalid)
	}
	taken, err := q.exists(ctx, `SELECT name FROM ingress_slots WHERE (route_id = ? OR endpoint_id = ?
		OR (upstream_tls_server_name <> '' AND upstream_tls_server_name = ?)) AND NOT (installation_id = ? AND name = ?)`,
		slot.RouteID, slot.EndpointID, slot.ServerName, slot.InstallationID, slot.Name)
	if err != nil {
		return err
	}
	if taken {
		return fmt.Errorf("a slot with this route, endpoint or server name %w", domain.ErrConflict)
	}
	before, err := q.slot(ctx, slot.InstallationID, slot.Name)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return err
	}
	if err == nil && (before.RouteID != slot.RouteID || before.EndpointID != slot.EndpointID || before.EndpointSource != slot.EndpointSource) {
		used, err := q.exists(ctx, `SELECT slot FROM ingress_targets`+ofSlot, slot.InstallationID, slot.Name)
		if err != nil {
			return err
		}
		if used {
			return fmt.Errorf("a slot in use, with another route or endpoint, %w", domain.ErrConflict)
		}
	}
	return q.exec(ctx, `INSERT INTO ingress_slots (`+slotColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (installation_id, name) DO UPDATE SET project_id = excluded.project_id, endpoint_source = excluded.endpoint_source,
		route_id = excluded.route_id, endpoint_id = excluded.endpoint_id, host = excluded.host, listener_scope = excluded.listener_scope,
		listener_address = excluded.listener_address, listener_protocol = excluded.listener_protocol, listener_port = excluded.listener_port,
		access_mode = excluded.access_mode, policy_ref = excluded.policy_ref, required_role_id = excluded.required_role_id,
		proxy_sources = excluded.proxy_sources, updated_at = excluded.updated_at,
		upstream_tls_server_name = excluded.upstream_tls_server_name, upstream_tls_ca_source = excluded.upstream_tls_ca_source,
		upstream_tls_issuer_profile = excluded.upstream_tls_issuer_profile, visibility = excluded.visibility`,
		slot.InstallationID, slot.Name, slot.ProjectID, slot.EndpointSource, slot.RouteID, slot.EndpointID, slot.Host,
		slot.Listener.Scope, slot.Listener.Address, slot.Listener.Protocol, slot.Listener.Port,
		slot.Access.Mode, slot.Access.PolicyRef, slot.Access.RequiredRoleID, string(sources), now(),
		slot.ServerName, slot.CASource, slot.IssuerProfile, visibility)
}

// IngressSlot implements domain.IngressStore.
func (s *Store) IngressSlot(ctx context.Context, id domain.InstallationID, name string) (domain.IngressSlot, error) {
	slot, err := s.reader().slot(ctx, id, name)
	if errors.Is(err, domain.ErrNotFound) {
		err = domain.ErrPermissionDenied
	}
	if err != nil {
		return domain.IngressSlot{}, fmt.Errorf("ingress slot %q: %w", name, err)
	}
	return slot, nil
}

// IngressBinding implements domain.IngressStore.
func (s *Store) IngressBinding(ctx context.Context, id domain.InstallationID, slot string) (domain.IngressBinding, error) {
	b, err := scanBinding(s.reader().row(ctx, `SELECT `+bindingColumns+` FROM ingress_bindings`+ofSlot, id, slot).Scan)
	if err != nil {
		err = fmt.Errorf("binding of ingress slot %q: %w", slot, err)
	}
	return b, err
}

func scanBinding(scan func(...any) error) (b domain.IngressBinding, err error) {
	var slot, intent, verified string
	var checked int64
	if err := scan(&b.InstallationID, &slot, &b.Generation, &intent, &b.State, &b.RouteID, &b.EndpointID, &b.Host, &b.RevisionID, &verified,
		&b.RouteRevision, &b.EndpointRevision, &checked); err != nil {
		return b, notFound(err)
	}
	if checked != 0 {
		b.VerifiedAt = at(checked)
	}
	return b, errors.Join(json.Unmarshal([]byte(intent), &b.Intent), json.Unmarshal([]byte(verified), &b.Verified))
}

// IngressTargets implements domain.IngressStore.
func (s *Store) IngressTargets(ctx context.Context, id domain.InstallationID, slot string) (targets []domain.IngressTarget, active *domain.IngressTarget, err error) {
	stored, err := all(ctx, s.reader(), scanTarget, `SELECT `+targetColumns+` FROM ingress_targets`+ofSlot, id, slot)
	if err != nil {
		return nil, nil, fmt.Errorf("targets of ingress slot %q: %w", slot, err)
	}
	for _, t := range stored {
		targets = append(targets, t.IngressTarget)
		if t.active {
			active = &t.IngressTarget
		}
	}
	return targets, active, nil
}

// UnsettledWrite implements domain.IngressStore.
func (s *Store) UnsettledWrite(ctx context.Context, id domain.InstallationID, slot string, revision int64) (bool, error) {
	return s.reader().exists(ctx, `SELECT id FROM endpoint_writes`+ofSlot+` AND base_revision >= ?`, id, slot, revision)
}

// putTarget records what is at an address now. Whether it is active stays.
func (q querier) putTarget(ctx context.Context, id domain.InstallationID, slot string, t domain.IngressTarget) error {
	intent, err := json.Marshal(t.Intent)
	if err != nil {
		return err
	}
	return q.exec(ctx, `INSERT INTO ingress_targets (installation_id, slot, `+targetColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0)
		ON CONFLICT (installation_id, slot, protocol, host, port) DO UPDATE SET revision_id = excluded.revision_id, node = excluded.node,
		workload_id = excluded.workload_id, endpoint_name = excluded.endpoint_name, intent = excluded.intent`,
		id, slot, t.Address.Protocol, t.Address.Host, t.Address.Port, t.RevisionID, t.Node, t.WorkloadID, t.Endpoint, string(intent))
}

// BeginEndpointWrite implements domain.IngressStore. Submit takes the same
// write lock: a generation either finds the write, or prevents it.
func (s *Store) BeginEndpointWrite(ctx context.Context, w domain.EndpointWrite, target *domain.IngressTarget) (string, error) {
	id := newID("epw")
	err := s.tx(ctx, func(q querier) error {
		if err := q.current(ctx, w.InstallationID, w.Generation); err != nil {
			return err
		}
		if target != nil {
			if err := q.putTarget(ctx, w.InstallationID, w.Slot, *target); err != nil {
				return err
			}
		}
		return q.exec(ctx, `INSERT INTO endpoint_writes (id, installation_id, slot, generation, base_revision, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
			id, w.InstallationID, w.Slot, w.Generation, w.BaseRevision, now())
	})
	if err != nil {
		return "", fmt.Errorf("begin an endpoint write: %w", err)
	}
	return id, nil
}

// EndEndpointWrite implements domain.IngressStore.
func (s *Store) EndEndpointWrite(ctx context.Context, id string) error {
	return s.tx(ctx, func(q querier) error { return q.exec(ctx, `DELETE FROM endpoint_writes WHERE id = ?`, id) })
}

// RecordBinding implements domain.IngressStore.
func (s *Store) RecordBinding(ctx context.Context, b domain.IngressBinding, t domain.IngressTarget) error {
	intent, err := json.Marshal(b.Intent)
	if err != nil {
		return err
	}
	verified, err := json.Marshal(b.Verified)
	if err != nil {
		return err
	}
	id, slot := b.InstallationID, b.Intent.Slot
	var verifiedAt int64
	if !b.VerifiedAt.IsZero() {
		verifiedAt = b.VerifiedAt.UnixMilli()
	}
	return s.tx(ctx, func(q querier) error {
		if err := q.current(ctx, id, b.Generation); err != nil {
			return err
		}
		// Pylon refuses these from now on: the endpoint has moved past them.
		if err := q.exec(ctx, `DELETE FROM endpoint_writes`+ofSlot+` AND base_revision < ?`, id, slot, b.EndpointRevision); err != nil {
			return err
		}
		if b.State == domain.BindingBound {
			unsettled, err := q.exists(ctx, `SELECT id FROM endpoint_writes`+ofSlot, id, slot)
			if err != nil {
				return err
			}
			if unsettled {
				return fmt.Errorf("another write of the endpoint is under way: %w", domain.ErrStale)
			}
			if err := q.exec(ctx, `DELETE FROM ingress_targets`+ofSlot, id, slot); err != nil {
				return err
			}
			if err := q.putTarget(ctx, id, slot, t); err != nil {
				return err
			}
			if err := q.exec(ctx, `UPDATE ingress_targets SET active = 1`+ofSlot, id, slot); err != nil {
				return err
			}
		}
		if err := q.exec(ctx, `DELETE FROM ingress_bindings`+ofSlot, id, slot); err != nil {
			return err
		}
		return q.exec(ctx, `INSERT INTO ingress_bindings (`+bindingColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, slot, b.Generation, string(intent), b.State, b.RouteID, b.EndpointID, b.Host, b.RevisionID, string(verified),
			b.RouteRevision, b.EndpointRevision, verifiedAt)
	})
}
