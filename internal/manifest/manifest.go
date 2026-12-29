// Package manifest manages the per-migration SQLite database and entry state machine.
package manifest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"sync"
	"time"

	_ "modernc.org/sqlite" // Pure-Go SQLite driver (no cgo).
)

// State represents the lifecycle state of a Takeout entry in the manifest.
type State string

// Legal entry lifecycle states.
const (
	StatePending  State = "pending"
	StateSending  State = "sending"
	StateLanded   State = "landed"
	StateDated    State = "dated"
	StateVerified State = "verified"
	StateFailed   State = "failed"
)

// ErrIllegalTransition is returned when an entry state transition is not permitted.
var ErrIllegalTransition = errors.New("illegal entry state transition")

// ErrNotFound is returned when a requested manifest record does not exist.
var ErrNotFound = errors.New("manifest record not found")

// AllStates lists every valid entry state.
var AllStates = []State{
	StatePending,
	StateSending,
	StateLanded,
	StateDated,
	StateVerified,
	StateFailed,
}

// CanTransition reports whether moving an entry from `from` to `to` is allowed.
func CanTransition(from, to State) bool {
	switch from {
	case StatePending:
		return to == StateSending
	case StateSending:
		return to == StateLanded || to == StatePending || to == StateFailed
	case StateLanded:
		return to == StateDated || to == StateVerified || to == StateFailed
	case StateDated:
		return to == StateVerified || to == StateFailed
	case StateFailed:
		return to == StatePending
	case StateVerified:
		return false
	default:
		return false
	}
}

// Part represents one Takeout zip archive registered in the manifest.
type Part struct {
	ID               int64
	Path             string
	GroupNum         int
	PartIndex        int
	Size             int64
	CentralDirSHA256 string
	AddedAt          time.Time
}

// Entry represents a unique Takeout file identity (name, size, crc32).
type Entry struct {
	ID         int64
	PartID     int64
	Name       string
	Size       int64
	CRC32      uint32
	ZipTime    time.Time
	DestPath   string
	State      State
	Attempts   int
	LastError  string
	LandedPath string
	UpdatedAt  time.Time
}

// TransitionUpdate holds optional metadata updated alongside a state transition.
type TransitionUpdate struct {
	LastError  string
	LandedPath string
	IncAttempt bool
}

// DB wraps the SQLite manifest database with serialized write access.
type DB struct {
	sql *sql.DB
	mu  sync.Mutex
}

const schemaVersion = 2

var partNameRe = regexp.MustCompile(`takeout-[^-]+-(\d+)-(\d+)\.zip$`)

// ParsePartFilename extracts the Takeout group number (<n>) and 1-based part index (NNN)
// from a filename matching takeout-<timestamp>-<n>-NNN.zip.
func ParsePartFilename(p string) (groupNum, partIndex int, ok bool) {
	base := filepath.Base(p)
	m := partNameRe.FindStringSubmatch(base)
	if m == nil {
		return 0, 0, false
	}
	g, err1 := strconv.Atoi(m[1])
	idx, err2 := strconv.Atoi(m[2])
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return g, idx, true
}

// Open opens (or creates) the SQLite manifest at dbPath, enables WAL mode, and runs schema migrations.
func Open(ctx context.Context, dbPath string) (*DB, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		return nil, fmt.Errorf("create manifest directory: %w", err)
	}
	sqldb, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %q: %w", dbPath, err)
	}
	// SQLite WAL works best with a single writer connection in-process.
	sqldb.SetMaxOpenConns(1)

	d := &DB{sql: sqldb}
	if err := d.init(ctx); err != nil {
		_ = sqldb.Close()
		return nil, err
	}
	return d, nil
}

// Close closes the underlying SQLite database.
func (d *DB) Close() error {
	return d.sql.Close()
}

func (d *DB) init(ctx context.Context) error {
	pragmas := []string{
		"PRAGMA journal_mode = WAL;",
		"PRAGMA foreign_keys = ON;",
		"PRAGMA busy_timeout = 5000;",
		"PRAGMA synchronous = NORMAL;",
	}
	for _, p := range pragmas {
		if _, err := d.sql.ExecContext(ctx, p); err != nil {
			return fmt.Errorf("apply %q: %w", p, err)
		}
	}

	var version int
	if err := d.sql.QueryRowContext(ctx, "PRAGMA user_version;").Scan(&version); err != nil {
		return fmt.Errorf("read user_version: %w", err)
	}
	if version > schemaVersion {
		return fmt.Errorf("manifest schema version %d is newer than supported version %d", version, schemaVersion)
	}
	if version < 1 {
		if err := d.migrateV1(ctx); err != nil {
			return err
		}
	}
	if version < 2 {
		if err := d.migrateV2(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (d *DB) migrateV2(ctx context.Context) error {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin v2 migration: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	stmts := []string{
		`CREATE TABLE IF NOT EXISTS meta (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL
		);`,
		`PRAGMA user_version = 2;`,
	}
	for _, s := range stmts {
		if _, err := tx.ExecContext(ctx, s); err != nil {
			return fmt.Errorf("v2 migration stmt failed: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit v2 migration: %w", err)
	}
	return nil
}

func (d *DB) migrateV1(ctx context.Context) error {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin v1 migration: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	stmts := []string{
		`CREATE TABLE parts (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			path TEXT NOT NULL,
			group_num INTEGER NOT NULL DEFAULT 0,
			part_index INTEGER NOT NULL DEFAULT 0,
			size INTEGER NOT NULL,
			central_dir_sha256 TEXT NOT NULL UNIQUE,
			added_at INTEGER NOT NULL
		);`,
		`CREATE TABLE entries (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			part_id INTEGER NOT NULL REFERENCES parts(id),
			name TEXT NOT NULL,
			size INTEGER NOT NULL,
			crc32 INTEGER NOT NULL,
			zip_time INTEGER NOT NULL,
			dest_path TEXT NOT NULL DEFAULT '',
			state TEXT NOT NULL,
			attempts INTEGER NOT NULL DEFAULT 0,
			last_error TEXT NOT NULL DEFAULT '',
			landed_path TEXT NOT NULL DEFAULT '',
			updated_at INTEGER NOT NULL,
			UNIQUE(name, size, crc32)
		);`,
		`CREATE TABLE entry_sources (
			entry_id INTEGER NOT NULL REFERENCES entries(id) ON DELETE CASCADE,
			part_id INTEGER NOT NULL REFERENCES parts(id) ON DELETE CASCADE,
			PRIMARY KEY (entry_id, part_id)
		);`,
		`CREATE INDEX idx_entries_state_part ON entries(state, part_id, id);`,
		`CREATE INDEX idx_entry_sources_part ON entry_sources(part_id, entry_id);`,
		`PRAGMA user_version = 1;`,
	}
	for _, s := range stmts {
		if _, err := tx.ExecContext(ctx, s); err != nil {
			return fmt.Errorf("v1 migration stmt failed: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit v1 migration: %w", err)
	}
	return nil
}

// AddPart records a Takeout part if its central-directory digest has not been seen before.
// Returns the part ID and whether it was newly inserted.
func (d *DB) AddPart(ctx context.Context, p Part) (int64, bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	var existingID int64
	err := d.sql.QueryRowContext(ctx,
		`SELECT id FROM parts WHERE central_dir_sha256 = ?`,
		p.CentralDirSHA256,
	).Scan(&existingID)
	if err == nil {
		return existingID, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, false, fmt.Errorf("lookup part: %w", err)
	}

	addedAt := p.AddedAt
	if addedAt.IsZero() {
		addedAt = time.Now().UTC()
	}
	res, err := d.sql.ExecContext(ctx,
		`INSERT INTO parts (path, group_num, part_index, size, central_dir_sha256, added_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		p.Path, p.GroupNum, p.PartIndex, p.Size, p.CentralDirSHA256, addedAt.Unix(),
	)
	if err != nil {
		return 0, false, fmt.Errorf("insert part: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, false, fmt.Errorf("part last insert id: %w", err)
	}
	return id, true, nil
}

// AddEntry records an entry from partID. If an entry with the same (name, size, crc32)
// already exists, no duplicate entry is created and partID is recorded as an additional source.
// Returns the entry ID and whether it was newly created.
func (d *DB) AddEntry(ctx context.Context, e Entry) (int64, bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, fmt.Errorf("begin add entry: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	id, created, err := addEntryTx(ctx, tx, e)
	if err != nil {
		return 0, false, err
	}
	if err := tx.Commit(); err != nil {
		return 0, false, fmt.Errorf("commit add entry: %w", err)
	}
	return id, created, nil
}

func addEntryTx(ctx context.Context, tx *sql.Tx, e Entry) (int64, bool, error) {
	var existingID int64
	err := tx.QueryRowContext(ctx,
		`SELECT id FROM entries WHERE name = ? AND size = ? AND crc32 = ?`,
		e.Name, e.Size, int64(e.CRC32),
	).Scan(&existingID)
	if err == nil {
		if _, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO entry_sources (entry_id, part_id) VALUES (?, ?)`,
			existingID, e.PartID,
		); err != nil {
			return 0, false, fmt.Errorf("record entry source: %w", err)
		}
		return existingID, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, false, fmt.Errorf("lookup entry: %w", err)
	}

	now := time.Now().UTC().Unix()
	state := e.State
	if state == "" {
		state = StatePending
	}
	res, err := tx.ExecContext(ctx,
		`INSERT INTO entries (part_id, name, size, crc32, zip_time, dest_path, state, attempts, last_error, landed_path, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.PartID, e.Name, e.Size, int64(e.CRC32), e.ZipTime.UTC().Unix(), e.DestPath, string(state),
		e.Attempts, e.LastError, e.LandedPath, now,
	)
	if err != nil {
		return 0, false, fmt.Errorf("insert entry: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, false, fmt.Errorf("entry last insert id: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO entry_sources (entry_id, part_id) VALUES (?, ?)`,
		id, e.PartID,
	); err != nil {
		return 0, false, fmt.Errorf("insert entry source: %w", err)
	}
	return id, true, nil
}

// Transition moves entryID to the target state after validating the state machine rule.
func (d *DB) Transition(ctx context.Context, entryID int64, to State, upd TransitionUpdate) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transition: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var rawState string
	var attempts int
	var lastError, landedPath string
	err = tx.QueryRowContext(ctx,
		`SELECT state, attempts, last_error, landed_path FROM entries WHERE id = ?`,
		entryID,
	).Scan(&rawState, &attempts, &lastError, &landedPath)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: entry %d", ErrNotFound, entryID)
	}
	if err != nil {
		return fmt.Errorf("read entry %d: %w", entryID, err)
	}

	from := State(rawState)
	if !CanTransition(from, to) {
		return fmt.Errorf("%w: %s -> %s (entry %d)", ErrIllegalTransition, from, to, entryID)
	}

	if upd.IncAttempt {
		attempts++
	}
	if upd.LastError != "" || to == StatePending || to == StateLanded || to == StateDated || to == StateVerified {
		lastError = upd.LastError
	}
	if upd.LandedPath != "" {
		landedPath = upd.LandedPath
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE entries SET state = ?, attempts = ?, last_error = ?, landed_path = ?, updated_at = ? WHERE id = ?`,
		string(to), attempts, lastError, landedPath, time.Now().UTC().Unix(), entryID,
	); err != nil {
		return fmt.Errorf("update entry %d: %w", entryID, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit transition: %w", err)
	}
	return nil
}

// EntrySources returns the part IDs that contain entryID.
func (d *DB) EntrySources(ctx context.Context, entryID int64) ([]int64, error) {
	rows, err := d.sql.QueryContext(ctx,
		`SELECT part_id FROM entry_sources WHERE entry_id = ? ORDER BY part_id`,
		entryID,
	)
	if err != nil {
		return nil, fmt.Errorf("query entry sources: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var ids []int64
	for rows.Next() {
		var pid int64
		if err := rows.Scan(&pid); err != nil {
			return nil, err
		}
		ids = append(ids, pid)
	}
	return ids, rows.Err()
}

// NextPending returns up to limit pending entries ordered by part group, part index, and entry ID.
func (d *DB) NextPending(ctx context.Context, limit int) ([]Entry, error) {
	rows, err := d.sql.QueryContext(ctx,
		`SELECT e.id, e.part_id, e.name, e.size, e.crc32, e.zip_time, e.dest_path,
		        e.state, e.attempts, e.last_error, e.landed_path, e.updated_at
		   FROM entries e
		   JOIN parts p ON p.id = e.part_id
		  WHERE e.state = ?
		  ORDER BY p.group_num, p.part_index, p.id, e.id
		  LIMIT ?`,
		string(StatePending), limit,
	)
	if err != nil {
		return nil, fmt.Errorf("query next pending: %w", err)
	}
	defer func() { _ = rows.Close() }()
	return scanEntries(rows)
}

// SendingEntries returns all entries currently in the sending state (for crash recovery).
func (d *DB) SendingEntries(ctx context.Context) ([]Entry, error) {
	rows, err := d.sql.QueryContext(ctx,
		`SELECT id, part_id, name, size, crc32, zip_time, dest_path,
		        state, attempts, last_error, landed_path, updated_at
		   FROM entries
		  WHERE state = ?
		  ORDER BY id`,
		string(StateSending),
	)
	if err != nil {
		return nil, fmt.Errorf("query sending entries: %w", err)
	}
	defer func() { _ = rows.Close() }()
	return scanEntries(rows)
}

// EntriesByState returns all entries currently in the given state, ordered by part and id.
func (d *DB) EntriesByState(ctx context.Context, state State) ([]Entry, error) {
	rows, err := d.sql.QueryContext(ctx,
		`SELECT e.id, e.part_id, e.name, e.size, e.crc32, e.zip_time, e.dest_path,
		        e.state, e.attempts, e.last_error, e.landed_path, e.updated_at
		   FROM entries e
		   JOIN parts p ON p.id = e.part_id
		  WHERE e.state = ?
		  ORDER BY p.group_num, p.part_index, p.id, e.id`,
		string(state),
	)
	if err != nil {
		return nil, fmt.Errorf("query entries by state %s: %w", state, err)
	}
	defer func() { _ = rows.Close() }()
	return scanEntries(rows)
}

// PartByID looks up a single registered part by ID.
func (d *DB) PartByID(ctx context.Context, id int64) (Part, error) {
	var p Part
	var addedUnix int64
	err := d.sql.QueryRowContext(ctx,
		`SELECT id, path, group_num, part_index, size, central_dir_sha256, added_at
		   FROM parts WHERE id = ?`,
		id,
	).Scan(&p.ID, &p.Path, &p.GroupNum, &p.PartIndex, &p.Size, &p.CentralDirSHA256, &addedUnix)
	if errors.Is(err, sql.ErrNoRows) {
		return Part{}, fmt.Errorf("%w: part %d", ErrNotFound, id)
	}
	if err != nil {
		return Part{}, fmt.Errorf("query part %d: %w", id, err)
	}
	p.AddedAt = time.Unix(addedUnix, 0).UTC()
	return p, nil
}

// EntriesByPart returns all entries associated with partID via entry_sources.
func (d *DB) EntriesByPart(ctx context.Context, partID int64) ([]Entry, error) {
	rows, err := d.sql.QueryContext(ctx,
		`SELECT e.id, e.part_id, e.name, e.size, e.crc32, e.zip_time, e.dest_path,
		        e.state, e.attempts, e.last_error, e.landed_path, e.updated_at
		   FROM entries e
		   JOIN entry_sources s ON s.entry_id = e.id
		  WHERE s.part_id = ?
		  ORDER BY e.id`,
		partID,
	)
	if err != nil {
		return nil, fmt.Errorf("query entries by part: %w", err)
	}
	defer func() { _ = rows.Close() }()
	return scanEntries(rows)
}

// StateCounts returns the number of entries in each state.
func (d *DB) StateCounts(ctx context.Context) (map[State]int, error) {
	rows, err := d.sql.QueryContext(ctx, `SELECT state, COUNT(*) FROM entries GROUP BY state`)
	if err != nil {
		return nil, fmt.Errorf("query state counts: %w", err)
	}
	defer func() { _ = rows.Close() }()

	counts := make(map[State]int, len(AllStates))
	for rows.Next() {
		var s string
		var n int
		if err := rows.Scan(&s, &n); err != nil {
			return nil, err
		}
		counts[State(s)] = n
	}
	return counts, rows.Err()
}

// StateStat holds entry and byte counts for one manifest state.
type StateStat struct {
	Count int   `json:"count"`
	Bytes int64 `json:"bytes"`
}

// SetMeta stores a key-value pair in the manifest meta table.
func (d *DB) SetMeta(ctx context.Context, key, value string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, err := d.sql.ExecContext(ctx,
		`INSERT INTO meta (key, value) VALUES (?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		key, value,
	)
	if err != nil {
		return fmt.Errorf("set meta %q: %w", key, err)
	}
	return nil
}

// GetMeta retrieves a value from the manifest meta table, returning ("", nil) if unset.
func (d *DB) GetMeta(ctx context.Context, key string) (string, error) {
	var val string
	err := d.sql.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, key).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("get meta %q: %w", key, err)
	}
	return val, nil
}

// StateStats returns entry and byte counts grouped by state.
func (d *DB) StateStats(ctx context.Context) (map[State]StateStat, error) {
	rows, err := d.sql.QueryContext(ctx, `SELECT state, COUNT(*), COALESCE(SUM(size), 0) FROM entries GROUP BY state`)
	if err != nil {
		return nil, fmt.Errorf("query state stats: %w", err)
	}
	defer func() { _ = rows.Close() }()

	stats := make(map[State]StateStat, len(AllStates))
	for rows.Next() {
		var s string
		var st StateStat
		if err := rows.Scan(&s, &st.Count, &st.Bytes); err != nil {
			return nil, err
		}
		stats[State(s)] = st
	}
	return stats, rows.Err()
}

// RecentFailures returns up to limit failed entries ordered most recently updated first.
func (d *DB) RecentFailures(ctx context.Context, limit int) ([]Entry, error) {
	rows, err := d.sql.QueryContext(ctx,
		`SELECT id, part_id, name, size, crc32, zip_time, dest_path,
		        state, attempts, last_error, landed_path, updated_at
		   FROM entries
		  WHERE state = ?
		  ORDER BY updated_at DESC, id DESC
		  LIMIT ?`,
		string(StateFailed), limit,
	)
	if err != nil {
		return nil, fmt.Errorf("query recent failures: %w", err)
	}
	defer func() { _ = rows.Close() }()
	return scanEntries(rows)
}

// ListParts returns all registered parts ordered by group_num, part_index, and id.
func (d *DB) ListParts(ctx context.Context) ([]Part, error) {
	rows, err := d.sql.QueryContext(ctx,
		`SELECT id, path, group_num, part_index, size, central_dir_sha256, added_at
		   FROM parts
		  ORDER BY group_num, part_index, id`,
	)
	if err != nil {
		return nil, fmt.Errorf("list parts: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []Part
	for rows.Next() {
		var p Part
		var addedUnix int64
		if err := rows.Scan(&p.ID, &p.Path, &p.GroupNum, &p.PartIndex, &p.Size, &p.CentralDirSHA256, &addedUnix); err != nil {
			return nil, err
		}
		p.AddedAt = time.Unix(addedUnix, 0).UTC()
		out = append(out, p)
	}
	return out, rows.Err()
}

func scanEntries(rows *sql.Rows) ([]Entry, error) {
	var out []Entry
	for rows.Next() {
		var e Entry
		var crc64, zipUnix, updUnix int64
		var stateStr string
		if err := rows.Scan(
			&e.ID, &e.PartID, &e.Name, &e.Size, &crc64, &zipUnix, &e.DestPath,
			&stateStr, &e.Attempts, &e.LastError, &e.LandedPath, &updUnix,
		); err != nil {
			return nil, err
		}
		e.CRC32 = uint32(crc64)
		e.ZipTime = time.Unix(zipUnix, 0).UTC()
		e.State = State(stateStr)
		e.UpdatedAt = time.Unix(updUnix, 0).UTC()
		out = append(out, e)
	}
	return out, rows.Err()
}
