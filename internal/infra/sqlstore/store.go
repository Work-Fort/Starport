// SPDX-License-Identifier: Apache-2.0

// Package sqlstore keeps Starport's state in SQLite or PostgreSQL. Both run the
// same queries; only the migrations and the write lock differ.
package sqlstore

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib" // database/sql driver
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"
	_ "modernc.org/sqlite" // database/sql driver

	"github.com/Work-Fort/Starport/internal/domain"
)

//go:embed migrations/*/*.sql
var migrations embed.FS

const (
	maxConns = 8
	// writeLock is the advisory lock that every write to PostgreSQL takes.
	writeLock = 0x73746172706f7274
)

// Store implements the storage ports.
//
// Writes run one at a time: SQLite allows no more, and on PostgreSQL an
// advisory lock does the same, so that a name or a generation can be checked
// and used in one transaction without another getting in between.
type Store struct {
	write    *sql.DB
	read     *sql.DB
	postgres bool
	path     string
	file     os.FileInfo // the SQLite file that was opened
}

var (
	_ domain.Pinger             = (*Store)(nil)
	_ domain.Authority          = (*Store)(nil)
	_ domain.InstallationStore  = (*Store)(nil)
	_ domain.InstallationLister = (*Store)(nil)
	_ domain.OperationQueue     = (*Store)(nil)
	_ domain.RuntimeStore       = (*Store)(nil)
	_ domain.UninstallStore     = (*Store)(nil)
	_ domain.DatabaseStore      = (*Store)(nil)
	_ domain.TaskStore          = (*Store)(nil)
	_ domain.JobStore           = (*Store)(nil)
	_ domain.Approvals          = (*Store)(nil)
	_ domain.AdvisoryStore      = (*Store)(nil)
)

// IsPostgres reports whether db is a PostgreSQL URL and not a file.
func IsPostgres(db string) bool {
	return strings.HasPrefix(db, "postgres://") || strings.HasPrefix(db, "postgresql://")
}

// Open opens a PostgreSQL URL or a SQLite file, which is created if needed,
// and brings its schema up to date.
func Open(ctx context.Context, db string) (*Store, error) {
	s := &Store{postgres: IsPostgres(db)}
	var err error
	if s.postgres {
		err = s.openPostgres(db)
	} else {
		err = s.openSQLite(db)
	}
	if err == nil {
		err = s.migrate(ctx)
	}
	if err != nil {
		return nil, errors.Join(err, s.Close())
	}
	return s, nil
}

func (s *Store) openPostgres(dsn string) error {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return errors.New("open database: the PostgreSQL URL is malformed") // the cause may quote its password
	}
	db.SetMaxOpenConns(2 * maxConns)
	db.SetMaxIdleConns(maxConns)
	db.SetConnMaxIdleTime(5 * time.Minute)
	s.write, s.read = db, db
	return nil
}

func (s *Store) openSQLite(path string) error {
	path, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create database directory: %w", err)
	}
	// SQLite gives its sidecar files the mode of the database.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	if err := f.Close(); err != nil {
		return err
	}
	s.path = path
	if s.file, err = os.Stat(path); err != nil {
		return err
	}
	if s.write, err = openPool(path, 1, "journal_mode(wal)", "synchronous(full)", "foreign_keys(on)"); err != nil {
		return err
	}
	s.read, err = openPool(path, maxConns, "query_only(on)")
	return err
}

func openPool(path string, conns int, pragmas ...string) (*sql.DB, error) {
	// busy_timeout comes first, so that it covers the other pragmas.
	q := url.Values{"_pragma": append([]string{"busy_timeout(5000)"}, pragmas...), "_txlock": {"immediate"}}
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: q.Encode()}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	db.SetMaxOpenConns(conns)
	db.SetMaxIdleConns(conns)
	return db, nil
}

func (s *Store) migrate(ctx context.Context) error {
	dir, dialect := "migrations/sqlite", goose.DialectSQLite3
	if s.postgres {
		dir, dialect = "migrations/postgres", goose.DialectPostgres
	}
	files, err := fs.Sub(migrations, dir)
	if err != nil {
		return err
	}
	var options []goose.ProviderOption
	if s.postgres {
		// During a rolling deploy two processes may start at a time.
		locker, err := lock.NewPostgresSessionLocker()
		if err != nil {
			return fmt.Errorf("prepare migrations: %w", err)
		}
		options = append(options, goose.WithSessionLocker(locker))
	}
	p, err := goose.NewProvider(dialect, s.write, files, options...)
	if err != nil {
		return fmt.Errorf("prepare migrations: %w", err)
	}
	if _, err := p.Up(ctx); err != nil {
		return fmt.Errorf("migrate database: %w", err)
	}
	return nil
}

// Close closes every connection.
func (s *Store) Close() error {
	var errs []error
	if s.read != nil && s.read != s.write {
		errs = append(errs, s.read.Close())
	}
	if s.write != nil {
		errs = append(errs, s.write.Close())
	}
	return errors.Join(errs...)
}

// Ping implements domain.Pinger. A deleted SQLite file would go on answering,
// so it also checks that the file is still the one that was opened.
func (s *Store) Ping(ctx context.Context) error {
	if !s.postgres {
		file, err := os.Stat(s.path)
		if err != nil {
			return err
		}
		if !os.SameFile(file, s.file) {
			return errors.New("the database file was replaced")
		}
	}
	var n int
	return s.read.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT id FROM installations LIMIT 1) AS found`).Scan(&n)
}

func newID(prefix string) string { return prefix + "_" + uuid.NewString() }

func now() int64 { return time.Now().UnixMilli() }

func at(ms int64) time.Time { return time.UnixMilli(ms).UTC() }

// rebind writes the placeholders as PostgreSQL wants them. No query has a
// question mark of another kind.
func (s *Store) rebind(q string) string {
	if !s.postgres {
		return q
	}
	var b strings.Builder
	n := 0
	for _, c := range q {
		if c == '?' {
			n++
			b.WriteString("$" + strconv.Itoa(n))
			continue
		}
		b.WriteRune(c)
	}
	return b.String()
}

// querier is what reads need: the read pool, or a transaction.
type querier struct {
	s  *Store
	db interface {
		QueryContext(context.Context, string, ...any) (*sql.Rows, error)
		QueryRowContext(context.Context, string, ...any) *sql.Row
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	}
}

func (s *Store) reader() querier { return querier{s, s.read} }

func (q querier) row(ctx context.Context, query string, args ...any) *sql.Row {
	return q.db.QueryRowContext(ctx, q.s.rebind(query), args...)
}

func (q querier) exec(ctx context.Context, query string, args ...any) error {
	_, err := q.db.ExecContext(ctx, q.s.rebind(query), args...)
	return err
}

// change is exec for a statement that has to change something. If it doesn't, the
// error is otherwise.
func (q querier) change(ctx context.Context, otherwise error, query string, args ...any) error {
	r, err := q.db.ExecContext(ctx, q.s.rebind(query), args...)
	if err != nil {
		return err
	}
	if n, err := r.RowsAffected(); err != nil || n > 0 {
		return err
	}
	return otherwise
}

func (q querier) exists(ctx context.Context, query string, args ...any) (bool, error) {
	var n int
	err := q.row(ctx, `SELECT COUNT(*) FROM (`+query+`) AS found`, args...).Scan(&n)
	return n > 0, err
}

func all[T any](ctx context.Context, q querier, scan func(func(...any) error) (T, error), query string, args ...any) (out []T, err error) {
	rows, err := q.db.QueryContext(ctx, q.s.rebind(query), args...)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		v, err := scan(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func notFound(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ErrNotFound
	}
	return err
}

// tx runs fn in a write transaction, alone.
func (s *Store) tx(ctx context.Context, fn func(querier) error) (err error) {
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback() // err says what went wrong
		}
	}()
	if s.postgres {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, int64(writeLock)); err != nil {
			return err
		}
	}
	if err := fn(querier{s, tx}); err != nil {
		return err
	}
	return tx.Commit()
}
