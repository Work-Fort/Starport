// SPDX-License-Identifier: Apache-2.0

package sqlstore_test

import (
	"database/sql"
	"os"
	"testing"

	"github.com/pressly/goose/v3"

	"github.com/Work-Fort/Starport/internal/domain"
	"github.com/Work-Fort/Starport/internal/infra/dbtest"
	"github.com/Work-Fort/Starport/internal/infra/sqlstore"
)

// slotBefore011 is a slot as the release with migration 10 left it.
const slotBefore011 = `
UPDATE enrollments SET document = '{"id":"enr_old","project_id":"prja","slug":"old","pin_prefix":"old.","pin_credential":"pin-old","pull_credential":"pull",
	"network_cidr":"10.200.0.0/24","ingress_slots":[{"name":"main","endpoint_source":"starport","pylon_route_id":"rt_1","pylon_endpoint_id":"ep_1",
	"host":"old.example.com","listener":{"scope":"private","address":"10.0.0.5","protocol":"https","port":443},"access":{"mode":"authenticated"},
	"proxy_sources":["10.0.0.5"]}]}' WHERE id = 'enr_old';
INSERT INTO ingress_slots (installation_id, name, project_id, endpoint_source, route_id, endpoint_id, host, listener_scope, listener_address,
	listener_protocol, listener_port, access_mode, policy_ref, required_role_id, proxy_sources, updated_at)
	VALUES ('spi_old', 'main', 'prja', 'starport', 'rt_1', 'ep_1', 'old.example.com', 'private', '10.0.0.5', 'https', 443, 'authenticated', '', '', '["10.0.0.5"]', 1)`

// TestExternalPublicVisibilityAfterAnUpgrade: a slot from before is private, until an
// operator says otherwise. It also goes back.
func TestExternalPublicVisibilityAfterAnUpgrade(t *testing.T) {
	t.Parallel()
	dbtest.Each(t, func(t *testing.T, db string) {
		driver, dir, dialect := "sqlite", "migrations/sqlite", goose.DialectSQLite3
		if sqlstore.IsPostgres(db) {
			driver, dir, dialect = "pgx", "migrations/postgres", goose.DialectPostgres
		}
		raw, err := sql.Open(driver, db)
		must(t, err)
		t.Cleanup(func() { _ = raw.Close() })
		p, err := goose.NewProvider(dialect, raw, os.DirFS(dir))
		must(t, err)
		_, err = p.UpTo(t.Context(), 5)
		must(t, err)
		_, err = raw.ExecContext(t.Context(), before005)
		must(t, err)
		_, err = p.UpTo(t.Context(), 10)
		must(t, err)
		_, err = raw.ExecContext(t.Context(), slotBefore011)
		must(t, err)

		open := func() *sqlstore.Store {
			s, err := sqlstore.Open(t.Context(), db)
			must(t, err)
			return s
		}
		expect := func(s *sqlstore.Store, when string, want domain.Visibility) {
			t.Helper()
			slot, err := s.IngressSlot(t.Context(), "spi_old", "main")
			must(t, err)
			e, err := s.Enrollment(t.Context(), "enr_old")
			must(t, err)
			approved, ok := e.Slot("main")
			if slot.Visibility != want || slot.RouteID != "rt_1" || !ok || !approved.Exposes(want) {
				t.Errorf("%s: the slot is %+v, the enrollment has %+v", when, slot, approved)
			}
		}
		s := open()
		expect(s, "upgraded", domain.VisibilityInternalPrivate)
		e, err := s.Enrollment(t.Context(), "enr_old")
		must(t, err)
		for _, v := range []domain.Visibility{domain.VisibilityExternalPublic, domain.VisibilityInternalPrivate, domain.VisibilityExternalPublic} {
			e.IngressSlots[0].Visibility = v
			must(t, s.ApplyOperator(t.Context(), domain.Operator{Enrollments: []domain.Enrollment{e}}))
			expect(s, "applied", v)
		}
		e.IngressSlots[0].Visibility = "" // left out
		must(t, s.ApplyOperator(t.Context(), domain.Operator{Enrollments: []domain.Enrollment{e}}))
		expect(s, "left out", domain.VisibilityInternalPrivate)
		e.IngressSlots[0].Visibility = "from_the_future"
		want(t, s.ApplyOperator(t.Context(), domain.Operator{Enrollments: []domain.Enrollment{e}}), domain.ErrInvalid)
		expect(s, "refused", domain.VisibilityInternalPrivate)
		must(t, s.Close())
		if _, err := raw.ExecContext(t.Context(), `UPDATE ingress_slots SET visibility = 'from_the_future'`); err == nil {
			t.Error("the database takes an unknown visibility")
		}
		_, err = p.DownTo(t.Context(), 10)
		must(t, err)
		s = open()
		expect(s, "there and back", domain.VisibilityInternalPrivate)
		must(t, s.Close())
	})
}
