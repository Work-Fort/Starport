// SPDX-License-Identifier: Apache-2.0

package sqlstore

import (
	"io/fs"
	"testing"

	"github.com/pressly/goose/v3"

	"github.com/Work-Fort/Starport/internal/infra/dbtest"
)

// TestMigrationsGoBack takes them all back and applies them again.
func TestMigrationsGoBack(t *testing.T) {
	t.Parallel()
	dbtest.Each(t, func(t *testing.T, db string) {
		s, err := Open(t.Context(), db)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close() //nolint:errcheck // test cleanup
		dir, dialect := "migrations/sqlite", goose.DialectSQLite3
		if s.postgres {
			dir, dialect = "migrations/postgres", goose.DialectPostgres
		}
		files, err := fs.Sub(migrations, dir)
		if err != nil {
			t.Fatal(err)
		}
		p, err := goose.NewProvider(dialect, s.write, files)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.DownTo(t.Context(), 0); err != nil {
			t.Fatal(err)
		}
		if err := s.Ping(t.Context()); err == nil {
			t.Error("the tables are still there")
		}
		if err := s.migrate(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := s.Ping(t.Context()); err != nil {
			t.Error(err)
		}
	})
}

func TestSQLiteUsesWAL(t *testing.T) {
	t.Parallel()
	s, err := Open(t.Context(), t.TempDir()+"/a b?.db")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close() //nolint:errcheck // test cleanup
	var mode string
	if err := s.read.QueryRowContext(t.Context(), `PRAGMA journal_mode`).Scan(&mode); err != nil || mode != "wal" {
		t.Errorf("journal mode %q, %v", mode, err)
	}
	if _, err := s.read.ExecContext(t.Context(), `DELETE FROM installations`); err == nil {
		t.Error("the read pool writes")
	}
}
