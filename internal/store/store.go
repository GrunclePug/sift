// Package store manages SQLite persistence and domain queries for sift.
package store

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
	"slices"
	"strconv"
	"strings"
	"time"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// ErrNotFound reports a missing domain record.
var ErrNotFound = errors.New("not found")

// Store holds the serialized writer and the read-only SQLite pool.
type Store struct {
	write   *sql.DB
	read    *sql.DB
	changes changeFeed
}

// Open opens (or creates) the SQLite database at path and applies pending migrations.
func Open(ctx context.Context, path string) (*Store, error) {
	dsn, err := databaseURL(path)
	if err != nil {
		return nil, err
	}
	isPath := !strings.HasPrefix(path, "file:")
	if isPath {
		if err := os.MkdirAll(filepath.Dir(dsn.Path), 0o700); err != nil {
			return nil, fmt.Errorf("create db directory: %w", err)
		}
	}

	writeURL := dsn
	params := writeURL.Query()
	params["_pragma"] = append(params["_pragma"], "journal_mode(WAL)", "busy_timeout(5000)", "synchronous(NORMAL)", "foreign_keys(ON)")
	params.Set("_txlock", "immediate")
	writeURL.RawQuery = params.Encode()
	write, err := openPool(ctx, writeURL.String(), 1)
	if err != nil {
		return nil, fmt.Errorf("open sqlite writer: %w", err)
	}
	if isPath {
		_ = os.Chmod(dsn.Path, 0o600)
	}

	s := &Store{write: write}
	if err := s.migrate(ctx); err != nil {
		_ = write.Close()
		return nil, fmt.Errorf("migrate db: %w", err)
	}

	params = dsn.Query()
	params.Set("mode", "ro")
	params.Set("_pragma", "busy_timeout(5000)")
	params.Del("_txlock")
	dsn.RawQuery = params.Encode()
	s.read, err = openPool(ctx, dsn.String(), 4)
	if err != nil {
		_ = write.Close()
		return nil, fmt.Errorf("open sqlite reader: %w", err)
	}
	return s, nil
}

func openPool(ctx context.Context, dsn string, size int) (*sql.DB, error) {
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(size)
	db.SetMaxIdleConns(size)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

// Close closes the reader before the writer.
func (s *Store) Close() error {
	readErr := s.read.Close()
	return errors.Join(readErr, s.write.Close())
}

// Ping verifies connectivity to both pools.
func (s *Store) Ping(ctx context.Context) error {
	return errors.Join(s.read.PingContext(ctx), s.write.PingContext(ctx))
}

func databaseURL(path string) (url.URL, error) {
	if strings.HasPrefix(path, "file:") {
		dsn, err := url.Parse(path)
		if err != nil {
			return url.URL{}, fmt.Errorf("parse sqlite URI: %w", err)
		}
		opaque, err := url.PathUnescape(dsn.Opaque)
		if err != nil {
			return url.URL{}, fmt.Errorf("decode sqlite URI path: %w", err)
		}
		if (opaque == "" && dsn.Path == "") || opaque == ":memory:" || dsn.Query().Get("mode") == "memory" {
			return url.URL{}, errors.New("sqlite requires an on-disk database file")
		}
		return *dsn, nil
	}
	if path == "" || path == ":memory:" {
		return url.URL{}, errors.New("sqlite requires an on-disk database file")
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return url.URL{}, fmt.Errorf("resolve sqlite path: %w", err)
	}
	return url.URL{Scheme: "file", Path: absolute}, nil
}

type migration struct {
	version int
	name    string
	sql     string
}

func (s *Store) migrate(ctx context.Context) error {
	entries, err := fs.ReadDir(migrationFS, "migrations")
	if err != nil {
		return fmt.Errorf("read migrations dir: %w", err)
	}
	migs := make([]migration, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		prefix, _, ok := strings.Cut(entry.Name(), "_")
		if !ok {
			return fmt.Errorf("invalid migration filename %q", entry.Name())
		}
		ver, err := strconv.Atoi(prefix)
		if err != nil || ver <= 0 {
			return fmt.Errorf("invalid migration version in %q", entry.Name())
		}
		body, err := migrationFS.ReadFile("migrations/" + entry.Name())
		if err != nil {
			return fmt.Errorf("read migration %s: %w", entry.Name(), err)
		}
		migs = append(migs, migration{version: ver, name: entry.Name(), sql: string(body)})
	}
	slices.SortFunc(migs, func(a, b migration) int { return a.version - b.version })

	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin migrations: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var current int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&current); err != nil {
		return fmt.Errorf("read user_version: %w", err)
	}

	for _, m := range migs {
		if m.version <= current {
			continue
		}
		if _, err := tx.ExecContext(ctx, m.sql); err != nil {
			return fmt.Errorf("exec migration %s: %w", m.name, err)
		}
		if m.version == 6 {
			if err := restoreAddresses(ctx, tx); err != nil {
				return fmt.Errorf("exec migration %s: %w", m.name, err)
			}
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", m.version)); err != nil {
			return fmt.Errorf("set user_version %d: %w", m.version, err)
		}
	}
	return tx.Commit()
}

func nowUTC() string {
	return time.Now().UTC().Format(time.RFC3339)
}

// Slugify converts a display name into a lowercase ASCII hyphen-separated slug.
func Slugify(input string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(input)) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			prevDash = false
		default:
			if b.Len() > 0 && !prevDash {
				b.WriteByte('-')
				prevDash = true
			}
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "item"
	}
	return out
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
