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

// before005 is an installation that runs, as the release with migration 5 left it.
const before005 = `
INSERT INTO enrollments (id, project_id, slug, installation_id, document) VALUES ('enr_old', 'prja', 'old', 'spi_old',
	'{"id":"enr_old","project_id":"prja","slug":"old","pin_prefix":"old.","pin_credential":"pin-old","pull_credential":"pull","network_cidr":"10.200.0.0/24"}');
INSERT INTO installations (id, project_id, slug, display_name, enrollment_id, desired, generation, active_revision_id, resource_id, observed_generation,
	observed_state, created_at, updated_at, created_by, updated_by)
	VALUES ('spi_old', 'prja', 'old', 'Old', 'enr_old', 'running', 1, 'spr_old', 'net_1', 1, 'running', 1, 1, 'user:ann', 'user:ann');
INSERT INTO revisions (id, installation_id, project_id, sequence, document, created_at, created_by) VALUES ('spr_old', 'spi_old', 'prja', 1, '{"components":[]}', 1, 'user:ann');
INSERT INTO operations (id, project_id, installation_id, kind, generation, desired, revision_id, idempotency_key, status, created_at, updated_at, created_by)
	VALUES ('spo_old', 'prja', 'spi_old', 'deploy', 1, 'running', 'spr_old', 'k', 'succeeded', 1, 1, 'user:ann')`

// TestDatabasesAfterEarlierReleases opens databases with migration 4, as v0.2.0
// made them, and 5. It goes back to 5 as well.
func TestDatabasesAfterEarlierReleases(t *testing.T) {
	t.Parallel()
	for _, version := range []int64{4, 5} {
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
			_, err = p.UpTo(t.Context(), version)
			must(t, err)
			if version == 5 {
				_, err = raw.ExecContext(t.Context(), before005)
				must(t, err)
			}

			s, err := sqlstore.Open(t.Context(), db)
			must(t, err)
			fresh, _ := create(t, s, "web")
			_, err = s.Database(t.Context(), fresh.ID)
			want(t, err, domain.ErrNotFound)
			if version == 5 {
				i, err := s.Installation(t.Context(), "spi_old")
				if err != nil || i.Slug != "old" || i.UninstallRequested || !i.UninstalledAt.IsZero() || i.Observed.State != domain.DesiredRunning {
					t.Fatalf("%+v, %v", i, err)
				}
				o, err := s.Submit(t.Context(), change(domain.OperationUninstall, i.ID, 1, "gone"))
				must(t, err)
				want(t, s.FinishUninstall(t.Context(), i.ID), domain.ErrStale) // it still runs
				must(t, s.CompleteOperation(t.Context(), o.ID, domain.Observation{Generation: 2, State: domain.DesiredStopped}))
				must(t, s.FinishUninstall(t.Context(), i.ID))
			}
			must(t, s.Close())
			_, err = p.DownTo(t.Context(), 5)
			must(t, err)
			_, err = p.Up(t.Context())
			must(t, err)
		})
	}
}
