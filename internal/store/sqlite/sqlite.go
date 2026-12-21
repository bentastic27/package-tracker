// Package sqlite implements tracker.Store with an embedded SQLite database.
package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/bentastic27/package-tracker/internal/tracker"
	sqlitedriver "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

const (
	driverName      = "sqlite"
	schemaVersion   = 1
	timeFormat      = time.RFC3339Nano
	createTrackings = `
CREATE TABLE trackings (
	id TEXT PRIMARY KEY,
	provider TEXT NOT NULL CHECK (provider IN ('usps', 'ups', 'fedex')),
	description TEXT NOT NULL,
	last_checked TEXT NOT NULL
) STRICT`
)

var memoryDatabaseID atomic.Uint64

// Store is a SQLite-backed tracker.Store. It uses one connection because this
// application performs only tiny, short-lived queries; serializing access also
// keeps SQLite's writer contention (and in-memory test databases) simple.
type Store struct {
	db *sql.DB
}

// Open opens or creates the database at path and applies its schema.
func Open(path string) (*Store, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("sqlite path is empty")
	}

	if path != ":memory:" {
		absolute, err := filepath.Abs(path)
		if err != nil {
			return nil, fmt.Errorf("resolve sqlite path: %w", err)
		}
		if err := os.MkdirAll(filepath.Dir(absolute), 0o750); err != nil {
			return nil, fmt.Errorf("create sqlite directory: %w", err)
		}
		path = absolute
	}

	db, err := sql.Open(driverName, dataSourceName(path))
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	store := &Store{db: db}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("connect to sqlite: %w", err)
	}
	if err := store.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return store, nil
}

func dataSourceName(path string) string {
	query := url.Values{}
	for _, pragma := range []string{
		"busy_timeout(5000)",
		"journal_mode(WAL)",
		"synchronous(NORMAL)",
	} {
		query.Add("_pragma", pragma)
	}
	// Acquire the write lock when a transaction begins rather than on its first
	// write. That makes SQLite's busy_timeout apply to the lock upgrade too.
	query.Set("_txlock", "immediate")

	if path == ":memory:" {
		// Every store gets a private named in-memory database. This keeps tests
		// isolated while still letting the driver apply the DSN pragmas.
		id := memoryDatabaseID.Add(1)
		return "file:package-tracker-memory-" + strconv.FormatUint(id, 10) +
			"?mode=memory&" + query.Encode()
	}

	u := url.URL{Scheme: "file", Path: path, RawQuery: query.Encode()}
	return u.String()
}

func (s *Store) migrate(ctx context.Context) error {
	var version int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return fmt.Errorf("read sqlite schema version: %w", err)
	}

	switch version {
	case schemaVersion:
		return nil
	case 0:
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("begin sqlite migration: %w", err)
		}
		defer func() { _ = tx.Rollback() }()

		if _, err := tx.ExecContext(ctx, createTrackings); err != nil {
			return fmt.Errorf("create trackings table: %w", err)
		}
		if _, err := tx.ExecContext(ctx, "PRAGMA user_version = "+strconv.Itoa(schemaVersion)); err != nil {
			return fmt.Errorf("set sqlite schema version: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit sqlite migration: %w", err)
		}
		return nil
	default:
		return fmt.Errorf("sqlite schema version %d is newer than supported version %d", version, schemaVersion)
	}
}

// List returns all trackings ordered the same way the original UI displayed
// them: alphabetically by description, then by ID for a stable tie-break.
func (s *Store) List(ctx context.Context) ([]tracker.Tracking, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, provider, description, last_checked
FROM trackings
ORDER BY description COLLATE NOCASE, id`)
	if err != nil {
		return nil, fmt.Errorf("list trackings: %w", err)
	}
	defer rows.Close()

	trackings := make([]tracker.Tracking, 0)
	for rows.Next() {
		tracking, err := scanTracking(rows)
		if err != nil {
			return nil, err
		}
		trackings = append(trackings, tracking)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list trackings: %w", err)
	}
	return trackings, nil
}

// Get returns one tracking or tracker.ErrNotFound.
func (s *Store) Get(ctx context.Context, id string) (tracker.Tracking, error) {
	tracking, err := scanTracking(s.db.QueryRowContext(ctx, `
SELECT id, provider, description, last_checked
FROM trackings
WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return tracker.Tracking{}, fmt.Errorf("%w: %q", tracker.ErrNotFound, id)
	}
	if err != nil {
		return tracker.Tracking{}, fmt.Errorf("get tracking %q: %w", id, err)
	}
	return tracking, nil
}

// Create inserts a tracking. A duplicate ID is rejected rather than silently
// overwriting an existing parcel.
func (s *Store) Create(ctx context.Context, tracking tracker.Tracking) error {
	tracking = tracking.Normalize()
	if err := validate(tracking); err != nil {
		return err
	}
	if tracking.LastChecked.IsZero() {
		tracking.LastChecked = time.Now().UTC()
	} else {
		tracking.LastChecked = tracking.LastChecked.UTC()
	}

	if _, err := s.db.ExecContext(ctx, `
INSERT INTO trackings (id, provider, description, last_checked)
VALUES (?, ?, ?, ?)`,
		tracking.ID, tracking.Provider, tracking.Description, tracking.LastChecked.Format(timeFormat),
	); err != nil {
		if isDuplicateIDError(err) {
			return fmt.Errorf("%w: %q", tracker.ErrAlreadyExists, tracking.ID)
		}
		return fmt.Errorf("create tracking: %w", err)
	}
	return nil
}

// Update edits a tracking. Changing its ID is a rename and happens atomically;
// it will not overwrite a different tracking that already owns the new ID.
func (s *Store) Update(ctx context.Context, originalID string, tracking tracker.Tracking) error {
	tracking = tracking.Normalize()
	if err := validate(tracking); err != nil {
		return err
	}
	tracking.LastChecked = time.Now().UTC()

	result, err := s.db.ExecContext(ctx, `
UPDATE trackings
SET id = ?, provider = ?, description = ?, last_checked = ?
WHERE id = ?`,
		tracking.ID, tracking.Provider, tracking.Description, tracking.LastChecked.Format(timeFormat), originalID,
	)
	if err != nil {
		if isDuplicateIDError(err) {
			return fmt.Errorf("%w: %q", tracker.ErrAlreadyExists, tracking.ID)
		}
		return fmt.Errorf("update tracking: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("check updated tracking: %w", err)
	}
	if affected == 0 {
		return fmt.Errorf("%w: %q", tracker.ErrNotFound, originalID)
	}
	return nil
}

// Delete removes a tracking or returns tracker.ErrNotFound.
func (s *Store) Delete(ctx context.Context, id string) error {
	result, err := s.db.ExecContext(ctx, "DELETE FROM trackings WHERE id = ?", id)
	if err != nil {
		return fmt.Errorf("delete tracking: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("check deleted tracking: %w", err)
	}
	if affected == 0 {
		return fmt.Errorf("%w: %q", tracker.ErrNotFound, id)
	}
	return nil
}

// Ping verifies that the database can execute a lightweight query.
func (s *Store) Ping(ctx context.Context) error {
	var one int
	if err := s.db.QueryRowContext(ctx, "SELECT 1").Scan(&one); err != nil {
		return fmt.Errorf("ping sqlite: %w", err)
	}
	return nil
}

// Close releases the database connection.
func (s *Store) Close() error {
	if err := s.db.Close(); err != nil {
		return fmt.Errorf("close sqlite: %w", err)
	}
	return nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanTracking(row rowScanner) (tracker.Tracking, error) {
	var tracking tracker.Tracking
	var provider string
	var lastChecked string
	if err := row.Scan(&tracking.ID, &provider, &tracking.Description, &lastChecked); err != nil {
		return tracker.Tracking{}, err
	}
	tracking.Provider = tracker.Provider(provider)
	parsed, err := time.Parse(timeFormat, lastChecked)
	if err != nil {
		return tracker.Tracking{}, fmt.Errorf("parse last_checked for %q: %w", tracking.ID, err)
	}
	tracking.LastChecked = parsed.UTC()
	return tracking, nil
}

func validate(tracking tracker.Tracking) error {
	if errs := tracking.Validate(); len(errs) > 0 {
		return fmt.Errorf("invalid tracking: %w", errs)
	}
	return nil
}

// isDuplicateIDError reports whether err is SQLite's primary-key collision for
// the trackings.id column. Reading the extended result code avoids parsing the
// driver's human-readable error message.
func isDuplicateIDError(err error) bool {
	var sqliteErr *sqlitedriver.Error
	if !errors.As(err, &sqliteErr) {
		return false
	}
	code := sqliteErr.Code()
	return code == sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY || code == sqlite3.SQLITE_CONSTRAINT_UNIQUE
}
