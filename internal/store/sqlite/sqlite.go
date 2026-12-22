// Package sqlite implements store.Store on top of embedded SQLite databases.
// The schemas are managed by goose migrations embedded in migrations/ (the
// activity database) and capture_migrations/ (the captures database) and
// applied when a store is opened.
package sqlite

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"strings"

	"github.com/pressly/goose/v3"
	_ "modernc.org/sqlite"

	"github.com/mostlygeek/llama-swap/internal/store"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

//go:embed capture_migrations/*.sql
var captureMigrationFS embed.FS

// Store is a store.Store backed by two SQLite databases: one for activity and
// cache rows, and a separate one for request/response captures, so large
// capture blobs never share a file with the activity log.
type Store struct {
	db         pools
	capturesDB pools
	inMemory   bool
	activity   *activityRepository
	cache      *cacheRepository
	keyValue   *keyValueRepository
	captures   *captureRepository
	toolCalls  *toolCallRepository
}

var _ store.Store = (*Store)(nil)

// New opens a SQLite store and applies pending migrations. path is the
// activity database and capturesPath the captures database; an empty path
// keeps that database in memory, lost on Close.
//
// The two databases are independent: activity rows name their capture by
// capture ID, and a missing capture is not an error.
func New(path, capturesPath string) (*Store, error) {
	ctx := context.Background()

	db, err := openDB(ctx, path, migrationFS, "migrations")
	if err != nil {
		return nil, err
	}
	capturesDB, err := openDB(ctx, capturesPath, captureMigrationFS, "capture_migrations")
	if err != nil {
		db.Close() // #nosec G104 -- best-effort close on an error path; the original error is returned
		return nil, fmt.Errorf("captures: %w", err)
	}

	fail := func(err error) (*Store, error) {
		capturesDB.Close() // #nosec G104 -- best-effort close on an error path; the original error is returned
		db.Close()         // #nosec G104 -- best-effort close on an error path; the original error is returned
		return nil, err
	}

	captures, err := newCaptureRepository(ctx, capturesDB)
	if err != nil {
		return fail(err)
	}
	s := &Store{
		db:         db,
		capturesDB: capturesDB,
		inMemory:   db.read == db.write,
		activity:   &activityRepository{db: db.write, read: db.read},
		cache:      &cacheRepository{db: db.write, read: db.read},
		keyValue:   &keyValueRepository{db: db.write, read: db.read},
		toolCalls:  &toolCallRepository{db: db.write, read: db.read},
		captures:   captures,
	}
	// Drop cache rows that expired while the process was not running, so a
	// long-lived database does not accumulate them.
	if err := s.cache.Prune(ctx); err != nil {
		return fail(err)
	}
	return s, nil
}

// pools holds the connections to one database. write has a single
// connection, which serializes writers. In WAL mode readers do not block the
// writer, so read is a separate pool of read-only connections and a slow
// query never queues ahead of an insert. An in-memory database exists only
// on its one connection, so read and write are the same pool there.
type pools struct {
	write *sql.DB
	read  *sql.DB
}

func (p pools) Close() error {
	if p.read == p.write {
		return p.write.Close()
	}
	return errors.Join(p.read.Close(), p.write.Close())
}

// maxReadConns bounds the reader pool of an on-disk database.
const maxReadConns = 4

// openDB opens the SQLite database at path, or an in-memory one when path is
// empty, and applies the migrations in dir of migrations.
func openDB(ctx context.Context, path string, migrations fs.FS, dir string) (pools, error) {
	dsn := strings.TrimSpace(path)
	diskFile := dsn != ""
	if !diskFile {
		dsn = ":memory:"
	}
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	// Pragmas in the DSN apply to every connection the pool opens, including
	// one that replaces a broken connection.
	dsn += sep + "_pragma=busy_timeout(5000)"

	write, err := sql.Open("sqlite", dsn)
	if err != nil {
		return pools{}, fmt.Errorf("open sqlite store: %w", err)
	}
	write.SetMaxOpenConns(1)
	if !diskFile {
		if err := runMigrations(ctx, write, migrations, dir); err != nil {
			write.Close() // #nosec G104 -- best-effort close on an error path; the original error is returned
			return pools{}, err
		}
		return pools{write: write, read: write}, nil
	}

	var mode string
	if err := write.QueryRowContext(ctx, `PRAGMA journal_mode = WAL`).Scan(&mode); err != nil {
		write.Close() // #nosec G104 -- best-effort close on an error path; the original error is returned
		return pools{}, fmt.Errorf("enable sqlite store WAL mode: %w", err)
	}
	if !strings.EqualFold(mode, "wal") {
		write.Close() // #nosec G104 -- best-effort close on an error path; the original error is returned
		return pools{}, fmt.Errorf("enable sqlite store WAL mode: got %q", mode)
	}
	if err := runMigrations(ctx, write, migrations, dir); err != nil {
		write.Close() // #nosec G104 -- best-effort close on an error path; the original error is returned
		return pools{}, err
	}

	read, err := sql.Open("sqlite", dsn+"&_pragma=query_only(1)")
	if err != nil {
		write.Close() // #nosec G104 -- best-effort close on an error path; the original error is returned
		return pools{}, fmt.Errorf("open sqlite store readers: %w", err)
	}
	read.SetMaxOpenConns(maxReadConns)
	read.SetMaxIdleConns(maxReadConns)
	return pools{write: write, read: read}, nil
}

func runMigrations(ctx context.Context, db *sql.DB, migrationsFS fs.FS, dir string) error {
	migrations, err := fs.Sub(migrationsFS, dir)
	if err != nil {
		return fmt.Errorf("sqlite store migrations: %w", err)
	}
	// A database created by this fork's pre-port store has goose version
	// rows up to 5 for migrations that are no longer in the embedded set;
	// Up applies everything above the recorded maximum (6+), which carries
	// the rest of the schema. Fresh databases apply all files in order.
	provider, err := goose.NewProvider(goose.DialectSQLite3, db, migrations)
	if err != nil {
		return fmt.Errorf("sqlite store migrations: %w", err)
	}
	if _, err := provider.Up(ctx); err != nil {
		return fmt.Errorf("sqlite store migrations up: %w", err)
	}
	return nil
}

// Activity implements store.Store.
func (s *Store) Activity() store.ActivityRepository {
	return s.activity
}

// Cache implements store.Store.
func (s *Store) Cache() store.CacheRepository {
	return s.cache
}

// KeyValue implements store.Store.
func (s *Store) KeyValue() store.KeyValueRepository {
	return s.keyValue
}

// Captures implements store.Store.
func (s *Store) Captures() store.CaptureRepository {
	return s.captures
}

// ToolCalls implements store.Store.
func (s *Store) ToolCalls() store.ToolCallRepository {
	return s.toolCalls
}

// IsInMemory implements store.Store.
func (s *Store) IsInMemory() bool {
	return s.inMemory
}

// Close implements store.Store.
func (s *Store) Close() error {
	if s == nil || s.db.write == nil {
		return nil
	}
	return errors.Join(s.db.Close(), s.capturesDB.Close())
}
