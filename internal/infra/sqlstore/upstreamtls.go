// SPDX-License-Identifier: Apache-2.0

package sqlstore

import (
	"context"
	"errors"
	"fmt"

	"github.com/Work-Fort/Starport/internal/domain"
)

var _ domain.UpstreamTLSStore = (*Store)(nil)

const (
	upstreamColumns = `id, principal_id, installation_id, slot, generation, component, node_id, workload_id, drive_id, dns_server_name,
		issuer_profile, status, token_hash, token_used <> 0, cert_serial, created_at, retired_at, discarded <> 0`
	issueColumns = `issuer_operation_id, enrollment_id, replaces_serial, csr_fingerprint, csr_pem, status, certificate_pem, ca_pem,
		cert_serial, cert_sha256, not_before, not_after, started_at`
)

func scanUpstream(scan func(...any) error) (e domain.UpstreamEnrollment, err error) {
	var created, retired int64
	err = scan(&e.ID, &e.PrincipalID, &e.InstallationID, &e.Slot, &e.Generation, &e.Component, &e.Node, &e.WorkloadID, &e.DriveID,
		&e.ServerName, &e.Profile, &e.Status, &e.TokenHash, &e.TokenUsed, &e.Serial, &created, &retired, &e.Discarded)
	e.CreatedAt, e.RetiredAt = at(created), since(retired)
	return e, notFound(err)
}

func scanIssue(scan func(...any) error) (i domain.UpstreamIssue, err error) {
	var before, after, started int64
	c := &i.Certificate
	err = scan(&i.OperationID, &i.EnrollmentID, &i.Replaces, &i.CSRFingerprint, &i.CSR, &i.Status, &c.ChainPEM, &c.CAPEM,
		&c.Serial, &c.SHA256, &before, &after, &started)
	c.NotBefore, c.NotAfter, i.StartedAt = since(before), since(after), at(started)
	return i, notFound(err)
}

func (q querier) upstream(ctx context.Context, id string) (domain.UpstreamEnrollment, error) {
	return scanUpstream(q.row(ctx, `SELECT `+upstreamColumns+` FROM upstream_tls_enrollments WHERE id = ?`, id).Scan)
}

// EnsureUpstreamEnrollment implements domain.UpstreamTLSStore.
func (s *Store) EnsureUpstreamEnrollment(ctx context.Context, op domain.OperationID, e domain.UpstreamEnrollment) (out domain.UpstreamEnrollment, err error) {
	err = s.tx(ctx, func(q querier) error {
		o, err := q.open(ctx, op)
		if err != nil {
			return err
		}
		if o.InstallationID != e.InstallationID || o.Generation != e.Generation {
			return fmt.Errorf("an enrollment for another operation is %w", domain.ErrInvalid)
		}
		if err := q.exec(ctx, `INSERT INTO upstream_tls_enrollments (id, principal_id, installation_id, slot, generation, component, node_id,
			workload_id, drive_id, dns_server_name, issuer_profile, status, token_hash, token_used, cert_serial, created_at, retired_at, discarded)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, '', ?, ?, ?, '', 0, '', ?, 0, 0) ON CONFLICT (installation_id, slot, generation) DO NOTHING`,
			newID("ute"), newID("utp"), e.InstallationID, e.Slot, e.Generation, e.Component, e.Node, e.WorkloadID, e.ServerName, e.Profile,
			domain.UpstreamPending, now()); err != nil {
			return err
		}
		out, err = scanUpstream(q.row(ctx, `SELECT `+upstreamColumns+` FROM upstream_tls_enrollments
			WHERE installation_id = ? AND slot = ? AND generation = ?`, e.InstallationID, e.Slot, e.Generation).Scan)
		return err
	})
	return out, err
}

// UpstreamEnrollments implements domain.UpstreamTLSStore.
func (s *Store) UpstreamEnrollments(ctx context.Context, id domain.InstallationID) ([]domain.UpstreamEnrollment, error) {
	return all(ctx, s.reader(), scanUpstream, `SELECT `+upstreamColumns+` FROM upstream_tls_enrollments
		WHERE installation_id = ? ORDER BY generation, slot`, id)
}

// SetUpstreamDrive implements domain.UpstreamTLSStore.
func (s *Store) SetUpstreamDrive(ctx context.Context, id, drive string) error {
	return s.tx(ctx, func(q querier) error {
		return q.change(ctx, fmt.Errorf("another drive of the enrollment %w", domain.ErrConflict),
			`UPDATE upstream_tls_enrollments SET drive_id = ? WHERE id = ? AND drive_id IN ('', ?)`, drive, id, drive)
	})
}

// SetUpstreamToken implements domain.UpstreamTLSStore.
func (s *Store) SetUpstreamToken(ctx context.Context, id, hash string) error {
	return s.tx(ctx, func(q querier) error {
		return q.change(ctx, fmt.Errorf("the enrollment takes no token any more: %w", domain.ErrPermissionDenied),
			`UPDATE upstream_tls_enrollments SET token_hash = ? WHERE id = ? AND status = ? AND token_used = 0`, hash, id, domain.UpstreamPending)
	})
}

// RetireUpstreamEnrollment implements domain.UpstreamTLSStore.
func (s *Store) RetireUpstreamEnrollment(ctx context.Context, id string) error {
	return s.tx(ctx, func(q querier) error {
		return q.exec(ctx, `UPDATE upstream_tls_enrollments SET status = ?, retired_at = ? WHERE id = ? AND status <> ?`,
			domain.UpstreamRetired, now(), id, domain.UpstreamRetired)
	})
}

// DiscardUpstreamEnrollment implements domain.UpstreamTLSStore.
func (s *Store) DiscardUpstreamEnrollment(ctx context.Context, id string) error {
	return s.tx(ctx, func(q querier) error {
		return q.exec(ctx, `UPDATE upstream_tls_enrollments SET discarded = 1 WHERE id = ? AND status = ?`, id, domain.UpstreamRetired)
	})
}

// active reports whether certificates may be given out for e now: its generation runs or
// is being rolled out, and an operator still allows its slot exactly this identity.
func (q querier) active(ctx context.Context, e domain.UpstreamEnrollment) (bool, error) {
	if e.Status == domain.UpstreamRetired {
		return false, nil
	}
	i, err := q.installation(ctx, e.InstallationID)
	if err != nil {
		return false, err
	}
	if i.UninstallRequested || i.Desired != domain.DesiredRunning {
		return false, nil
	}
	if i.Observed.State != domain.DesiredRunning || i.Observed.Generation != e.Generation {
		o, err := q.openOperation(ctx, e.InstallationID)
		if errors.Is(err, domain.ErrNotFound) || err == nil && o.Generation != e.Generation {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
	allowed, err := scanEnrollment(q.row(ctx, `SELECT installation_id, document FROM enrollments WHERE id = ?`, i.EnrollmentID).Scan)
	if errors.Is(err, domain.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	slot, ok := allowed.Slot(e.Slot)
	return ok && allowed.BoundTo == i.ID && slot.UpstreamTLS == domain.UpstreamTLS{ServerName: e.ServerName,
		CASource: domain.CASourceInternal, IssuerProfile: e.Profile}, nil
}

func retiredIssue(enrollment string) domain.UpstreamIssue {
	return domain.UpstreamIssue{EnrollmentID: enrollment, Status: domain.UpstreamRetired}
}

// BeginUpstreamIssue implements domain.UpstreamTLSStore. Submit and the retirement take
// the same write lock, so nothing is retired in between.
func (s *Store) BeginUpstreamIssue(ctx context.Context, r domain.UpstreamRequest, serverName string) (issue domain.UpstreamIssue, fresh bool, err error) {
	err = s.tx(ctx, func(q querier) error {
		e, err := q.upstream(ctx, r.EnrollmentID)
		if errors.Is(err, domain.ErrNotFound) {
			return fmt.Errorf("no such enrollment: %w", domain.ErrPermissionDenied)
		}
		if err != nil {
			return err
		}
		if err := e.Bound(r, serverName); err != nil {
			return err
		}
		active, err := q.active(ctx, e)
		if err != nil {
			return err
		}
		if !active {
			issue = retiredIssue(e.ID)
			return nil
		}
		replaces := ""
		if r.Renew {
			if replaces = r.Serial; replaces == "" {
				return fmt.Errorf("no serial to renew: %w", domain.ErrPermissionDenied)
			}
		}
		prior, err := scanIssue(q.row(ctx, `SELECT `+issueColumns+` FROM upstream_tls_issues WHERE enrollment_id = ? AND replaces_serial = ?`,
			e.ID, replaces).Scan)
		found := &prior
		if errors.Is(err, domain.ErrNotFound) {
			found = nil
		} else if err != nil {
			return err
		}
		if fresh, err = e.Decide(r, found); err != nil {
			return err
		}
		if !fresh {
			issue = prior
			return nil
		}
		issue = domain.UpstreamIssue{OperationID: newID("uto"), EnrollmentID: e.ID, Replaces: replaces, CSRFingerprint: r.CSRFingerprint,
			CSR: r.CSR, Status: domain.UpstreamUnknown, StartedAt: at(now())}
		if err := q.exec(ctx, `INSERT INTO upstream_tls_issues (`+issueColumns+`) VALUES (?, ?, ?, ?, ?, ?, '', '', '', '', 0, 0, ?)`,
			issue.OperationID, issue.EnrollmentID, issue.Replaces, issue.CSRFingerprint, issue.CSR, issue.Status, issue.StartedAt.UnixMilli()); err != nil {
			return err
		}
		if r.Renew {
			return nil // the present certificate stays good
		}
		return q.exec(ctx, `UPDATE upstream_tls_enrollments SET token_used = 1, status = ? WHERE id = ?`, domain.UpstreamUnknown, e.ID)
	})
	if err != nil {
		return domain.UpstreamIssue{}, false, fmt.Errorf("enrollment %q: %w", r.EnrollmentID, err)
	}
	return issue, fresh, nil
}

func (q querier) issue(ctx context.Context, operation string) (domain.UpstreamIssue, error) {
	return scanIssue(q.row(ctx, `SELECT `+issueColumns+` FROM upstream_tls_issues WHERE issuer_operation_id = ?`, operation).Scan)
}

// FinishUpstreamIssue implements domain.UpstreamTLSStore.
func (s *Store) FinishUpstreamIssue(ctx context.Context, operation string, c domain.UpstreamCertificate) (issue domain.UpstreamIssue, err error) {
	err = s.tx(ctx, func(q querier) error {
		if issue, err = q.issue(ctx, operation); err != nil {
			return err
		}
		if issue.Status == domain.UpstreamIssued && issue.Certificate.SHA256 != c.SHA256 {
			return fmt.Errorf("another certificate of this operation %w", domain.ErrConflict)
		}
		e, err := q.upstream(ctx, issue.EnrollmentID)
		if err != nil {
			return err
		}
		active, err := q.active(ctx, e)
		if err != nil {
			return err
		}
		if issue.Status != domain.UpstreamIssued {
			// Also if it is of no use any more, so that it is known what was issued.
			if err := q.exec(ctx, `UPDATE upstream_tls_issues SET status = ?, certificate_pem = ?, ca_pem = ?, cert_serial = ?, cert_sha256 = ?,
				not_before = ?, not_after = ? WHERE issuer_operation_id = ?`, domain.UpstreamIssued, c.ChainPEM, c.CAPEM, c.Serial, c.SHA256,
				c.NotBefore.UnixMilli(), c.NotAfter.UnixMilli(), operation); err != nil {
				return err
			}
			if err := q.exec(ctx, `UPDATE upstream_tls_enrollments SET cert_serial = ?, status = CASE WHEN status = ? THEN status ELSE ? END WHERE id = ?`,
				c.Serial, domain.UpstreamRetired, domain.UpstreamIssued, e.ID); err != nil {
				return err
			}
		}
		if !active {
			issue = retiredIssue(e.ID)
			return nil
		}
		issue, err = q.issue(ctx, operation)
		return err
	})
	if err != nil {
		return domain.UpstreamIssue{}, fmt.Errorf("issue %q: %w", operation, err)
	}
	return issue, nil
}

// AbandonUpstreamIssue implements domain.UpstreamTLSStore.
func (s *Store) AbandonUpstreamIssue(ctx context.Context, operation string) error {
	return s.tx(ctx, func(q querier) error {
		issue, err := q.issue(ctx, operation)
		if err != nil {
			return err
		}
		if issue.Status != domain.UpstreamUnknown {
			return fmt.Errorf("a certificate of this operation %w", domain.ErrConflict)
		}
		if issue.Replaces == "" {
			// Nothing was signed with the token.
			if err := q.exec(ctx, `UPDATE upstream_tls_enrollments SET token_used = 0, status = CASE WHEN status = ? THEN status ELSE ? END WHERE id = ?`,
				domain.UpstreamRetired, domain.UpstreamPending, issue.EnrollmentID); err != nil {
				return err
			}
		}
		return q.exec(ctx, `DELETE FROM upstream_tls_issues WHERE issuer_operation_id = ?`, operation)
	})
}
