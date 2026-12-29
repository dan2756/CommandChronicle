// Package store keeps recorded command runs in a SQLite database.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite" // registers the "sqlite" driver

	"github.com/dan2756/cmdtime/internal/keys"
)

// Run is one recorded execution of a command.
type Run struct {
	ID       int64
	Cmd      string
	Start    time.Time
	Duration time.Duration
	Exit     int
	Cwd      string
}

// Failed reports whether the run exited with a non-zero status.
func (r Run) Failed() bool { return r.Exit != 0 }

// migrations[i] upgrades the schema from version i to version i+1.
// Append only; never edit an entry that has shipped.
var migrations = []string{
	`CREATE TABLE runs (
		id          INTEGER PRIMARY KEY,
		key         TEXT    NOT NULL,
		cmd         TEXT    NOT NULL,
		started_at  INTEGER NOT NULL, -- unix milliseconds
		duration_ms INTEGER NOT NULL,
		exit_code   INTEGER NOT NULL,
		cwd         TEXT    NOT NULL DEFAULT ''
	);
	CREATE INDEX runs_key_started ON runs (key, started_at);
	CREATE INDEX runs_started ON runs (started_at);`,
	// cwd_canon is cwd with symlinks resolved, so a filter matches a run
	// whether the shell stored the logical path or the physical one.
	`ALTER TABLE runs ADD COLUMN cwd_canon TEXT NOT NULL DEFAULT '';`,
}

// Store is an open cmdtime database.
type Store struct {
	db *sql.DB
}

// expandHome replaces a leading "~" or "~/" with the current user's home
// directory. Other paths, including "~user", are returned unchanged.
func expandHome(path string) string {
	if path != "~" && !strings.HasPrefix(path, "~/") {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return path
	}
	if path == "~" {
		return home
	}
	return filepath.Join(home, path[2:])
}

// DefaultPath returns the database location: $CMDTIME_DB if set, otherwise
// $XDG_DATA_HOME/cmdtime/cmdtime.db, falling back to ~/.local/share.
// A leading "~" in CMDTIME_DB is expanded, so a quoted "~/..." path still
// lands in the home directory.
func DefaultPath() (string, error) {
	if p := os.Getenv("CMDTIME_DB"); p != "" {
		return expandHome(p), nil
	}
	if dir := os.Getenv("XDG_DATA_HOME"); filepath.IsAbs(dir) {
		return filepath.Join(dir, "cmdtime", "cmdtime.db"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("cannot locate database: %w (set CMDTIME_DB)", err)
	}
	return filepath.Join(home, ".local", "share", "cmdtime", "cmdtime.db"), nil
}

// Open opens (creating if needed) the database at path and brings its
// schema up to date. Several processes may have the same database open:
// WAL mode and a busy timeout let concurrent shells record at once.
func Open(path string) (*Store, error) {
	if strings.Contains(path, "?") {
		return nil, fmt.Errorf("database path %q must not contain '?'", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	dsn := path + "?_pragma=busy_timeout(5000)" +
		"&_pragma=journal_mode(WAL)" +
		"&_pragma=synchronous(NORMAL)" +
		"&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	if err := s.migrate(context.Background()); err != nil {
		db.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	return s, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// queryRower is satisfied by both *sql.DB and *sql.Tx.
type queryRower interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func schemaVersion(ctx context.Context, q queryRower) (int, error) {
	var v int
	err := q.QueryRowContext(ctx, `SELECT version FROM schema_version`).Scan(&v)
	return v, err
}

func (s *Store) migrate(ctx context.Context) error {
	// Fast path: most opens find the schema current and need no write lock.
	if v, err := schemaVersion(ctx, s.db); err == nil && v == len(migrations) {
		return nil
	}

	tx, err := s.db.BeginTx(ctx, nil) // BEGIN IMMEDIATE, see Open
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_version (version INTEGER NOT NULL)`); err != nil {
		return err
	}
	v, err := schemaVersion(ctx, tx)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_version (version) VALUES (0)`); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if v > len(migrations) {
		return fmt.Errorf("schema version %d is newer than this cmdtime supports (%d); upgrade cmdtime", v, len(migrations))
	}
	for ; v < len(migrations); v++ {
		if _, err := tx.ExecContext(ctx, migrations[v]); err != nil {
			return fmt.Errorf("migrate to schema version %d: %w", v+1, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE schema_version SET version = ?`, v); err != nil {
		return err
	}
	return tx.Commit()
}

// Add stores r and returns its id.
func (s *Store) Add(ctx context.Context, r Run) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO runs (key, cmd, started_at, duration_ms, exit_code, cwd, cwd_canon) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		keys.Normalize(r.Cmd), r.Cmd, r.Start.UnixMilli(), r.Duration.Milliseconds(), r.Exit, r.Cwd, canonicalCwd(r.Cwd))
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// Filter selects runs. The zero Filter selects everything.
type Filter struct {
	Key         string        // only runs of this command (compared after keys.Normalize)
	Since       time.Time     // only runs started at or after this; zero means no bound
	Before      time.Time     // only runs started before this; zero means no bound
	Cwd         string        // only runs in this directory or below it; symlinks match too
	MinDuration time.Duration // only runs that took at least this long
	Limit       int           // at most this many runs; 0 means no limit
}

// where returns the SQL condition for f, with its arguments.
func (f Filter) where() (string, []any) {
	var conds []string
	var args []any
	if f.Key != "" {
		conds = append(conds, `key = ?`)
		args = append(args, keys.Normalize(f.Key))
	}
	if !f.Since.IsZero() {
		conds = append(conds, `started_at >= ?`)
		args = append(args, f.Since.UnixMilli())
	}
	if !f.Before.IsZero() {
		conds = append(conds, `started_at < ?`)
		args = append(args, f.Before.UnixMilli())
	}
	if f.Cwd != "" {
		if cond, a := cwdCond(f.Cwd); cond != "" {
			conds = append(conds, cond)
			args = append(args, a...)
		}
	}
	if f.MinDuration > 0 {
		conds = append(conds, `duration_ms >= ?`)
		args = append(args, f.MinDuration.Milliseconds())
	}
	if len(conds) == 0 {
		return "", nil
	}
	return ` WHERE ` + strings.Join(conds, ` AND `), args
}

// canonicalCwd resolves symlinks in cwd. The original path is kept for
// display; this is the extra name queries match against. A path that
// cannot be resolved (it was removed, or it never existed) is stored as
// given, so the two names stay equal.
func canonicalCwd(cwd string) string {
	if cwd == "" {
		return ""
	}
	resolved, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return cwd
	}
	return resolved
}

// cwdCond matches f.Cwd, its symlink target, and $PWD when that names the
// same directory. The shell hook records the logical $PWD, while --cwd .
// is the physical working directory from getcwd; both have to hit.
//
// Each directory matches itself or anything under it. '0' sorts right after
// '/', so the range covers exactly the paths starting with "dir/" without
// LIKE's wildcard escaping. Root matches everything, so it adds no condition.
func cwdCond(cwd string) (string, []any) {
	dirs := cwdAliases(filepath.Clean(cwd))
	for _, d := range dirs {
		if d == "/" {
			return "", nil
		}
	}
	var parts []string
	var args []any
	for _, d := range dirs {
		for _, col := range []string{"cwd", "cwd_canon"} {
			parts = append(parts, `(`+col+` = ? OR (`+col+` >= ? AND `+col+` < ?))`)
			args = append(args, d, d+"/", d+"0")
		}
	}
	if len(parts) == 0 {
		return "", nil
	}
	return "(" + strings.Join(parts, " OR ") + ")", args
}

// cwdAliases lists the names dir is also known by: itself, its symlink
// target, and $PWD when that is the same directory.
func cwdAliases(dir string) []string {
	seen := map[string]struct{}{}
	var out []string
	add := func(p string) {
		p = filepath.Clean(p)
		if p == "" {
			return
		}
		if _, ok := seen[p]; ok {
			return
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	add(dir)
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		add(resolved)
	}
	if pwd := os.Getenv("PWD"); filepath.IsAbs(pwd) {
		if same, err := sameFile(pwd, dir); err == nil && same {
			add(pwd)
		}
	}
	return out
}

func sameFile(a, b string) (bool, error) {
	ia, err := os.Stat(a)
	if err != nil {
		return false, err
	}
	ib, err := os.Stat(b)
	if err != nil {
		return false, err
	}
	return os.SameFile(ia, ib), nil
}

// Count returns how many runs match f, ignoring f.Limit.
func (s *Store) Count(ctx context.Context, f Filter) (int, error) {
	where, args := f.where()
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM runs`+where, args...).Scan(&n)
	return n, err
}

// Prune deletes the runs that started before t and returns how many
// were deleted.
func (s *Store) Prune(ctx context.Context, t time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM runs WHERE started_at < ?`, t.UnixMilli())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// Query returns the runs matching f, newest first.
func (s *Store) Query(ctx context.Context, f Filter) ([]Run, error) {
	where, args := f.where()
	q := `SELECT id, cmd, started_at, duration_ms, exit_code, cwd FROM runs` + where +
		` ORDER BY started_at DESC, id DESC`
	if f.Limit > 0 {
		q += ` LIMIT ?`
		args = append(args, f.Limit)
	}

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var runs []Run
	for rows.Next() {
		var r Run
		var start, ms int64
		if err := rows.Scan(&r.ID, &r.Cmd, &start, &ms, &r.Exit, &r.Cwd); err != nil {
			return nil, err
		}
		r.Start = time.UnixMilli(start)
		r.Duration = time.Duration(ms) * time.Millisecond
		runs = append(runs, r)
	}
	return runs, rows.Err()
}
