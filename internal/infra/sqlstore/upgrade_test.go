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

// TestUpgradeFromV020 has a database that v0.2.0 made, where the ingress tables
// already refer to the installations that 005 replaces. It also goes back.
func TestUpgradeFromV020(t *testing.T) {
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
		_, err = p.UpTo(t.Context(), 4)
		must(t, err)

		for range 2 {
			s, err := sqlstore.Open(t.Context(), db)
			must(t, err)
			i, _ := create(t, s, "web")
			slot := domain.IngressSlot{InstallationID: i.ID, Name: "main", ProjectID: i.ProjectID, EndpointSource: "starport", RouteID: "rt_1", EndpointID: "ep_1",
				Host: "web.example.com", Listener: domain.Listener{Scope: domain.ScopePrivate, Address: "10.0.0.5", Protocol: domain.ProtocolHTTPS, Port: 443},
				Access: domain.Access{Mode: domain.AccessAuthenticated}, ProxySources: []string{"10.0.0.5"}}
			must(t, s.ApproveIngressSlot(t.Context(), slot))
			must(t, s.Close())
			// Slots still refer to installations. SQLite only checks that if asked.
			conn, err := raw.Conn(t.Context())
			must(t, err)
			if driver == "sqlite" {
				_, err = conn.ExecContext(t.Context(), `PRAGMA foreign_keys = ON`)
				must(t, err)
			}
			if _, err := conn.ExecContext(t.Context(), `UPDATE ingress_slots SET installation_id = 'spi_none'`); err == nil {
				t.Error("a slot of no installation was accepted")
			}
			_, err = conn.ExecContext(t.Context(), `DELETE FROM ingress_slots`)
			must(t, err)
			must(t, conn.Close())
			_, err = p.DownTo(t.Context(), 4)
			must(t, err)
		}
	})
}
