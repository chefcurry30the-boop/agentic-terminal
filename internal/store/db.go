// Package store owns durable coordinator state. In M1 we only open the
// database in WAL mode and create the schema; lease/agent state still lives
// in memory. M2 wires persistence onto these tables.
package store

import (
	"database/sql"
	"fmt"

	_ "modernc.org/sqlite" // pure-Go SQLite driver, no CGO
)

// Open opens (or creates) the SQLite database at path in WAL mode, applies
// pragmas for low-latency local access, and creates the coordinator schema
// if it does not already exist.
func Open(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(ON)")
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}
	// Single connection: modernc.org/sqlite serializes writes best with one
	// conn, and this keeps the coordinator's write-through path free of
	// SQLITE_BUSY contention. The gate's read path stays in-memory, so this
	// only affects persistence (off the hot read path).
	db.SetMaxOpenConns(1)
	if err := initSchema(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init schema: %w", err)
	}
	if err := migrateSchema(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate schema: %w", err)
	}
	return db, nil
}

// initSchema creates the tables M2 will persist into. Idempotent.
func initSchema(db *sql.DB) error {
	const ddl = `
CREATE TABLE IF NOT EXISTS agents (
    id             TEXT PRIMARY KEY,
    vendor         TEXT NOT NULL,
    native_session TEXT NOT NULL,
    task_title     TEXT NOT NULL DEFAULT '',
    stage          TEXT NOT NULL DEFAULT 'explore',
    worktree       TEXT NOT NULL DEFAULT '',
    branch         TEXT NOT NULL DEFAULT '',
    started_at     INTEGER NOT NULL,
    last_heartbeat INTEGER NOT NULL,
    alive          INTEGER NOT NULL DEFAULT 1,
    paused         INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS leases (
    path       TEXT PRIMARY KEY,
    agent_id   TEXT NOT NULL,
    claimed_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL,
    last_write INTEGER NOT NULL,
    FOREIGN KEY (agent_id) REFERENCES agents(id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS bus_events (
    seq       INTEGER PRIMARY KEY AUTOINCREMENT,
    ts        INTEGER NOT NULL,
    agent_id  TEXT NOT NULL DEFAULT '',
    type      TEXT NOT NULL,
    path      TEXT NOT NULL DEFAULT '',
    payload   TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS cost_ledger (
    agent_id  TEXT NOT NULL,
    ts        INTEGER NOT NULL,
    cost_usd  REAL NOT NULL DEFAULT 0,
    in_tokens INTEGER NOT NULL DEFAULT 0,
    out_tokens INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (agent_id, ts)
);

CREATE INDEX IF NOT EXISTS idx_leases_agent ON leases(agent_id);
CREATE INDEX IF NOT EXISTS idx_bus_agent ON bus_events(agent_id, ts);
`
	_, err := db.Exec(ddl)
	return err
}

// migrateSchema adds columns introduced after M2 to pre-existing databases.
// CREATE TABLE IF NOT EXISTS won't add columns to an existing table, so for each
// additive column we check PRAGMA table_info and ALTER TABLE if missing. Each
// step is idempotent and guarded by an existence check so it is safe to run on
// both fresh and old databases. New columns default to the value the M2 schema
// would have produced, so a restart reloads identical state.
func migrateSchema(db *sql.DB) error {
	addColIfMissing := func(table, col, def string) error {
		rows, err := db.Query(fmt.Sprintf("PRAGMA table_info(%s)", table))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var cid int
			var name, ctype string
			var notnull, pk int
			var dflt any
			if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
				return err
			}
			if name == col {
				return nil // already present
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		_, err = db.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, col, def))
		return err
	}
	// paused: MG operator-pause flag (0=running, 1=paused-by-operator). Older
	// M2-era databases lack this column; fresh ones get it from initSchema.
	return addColIfMissing("agents", "paused", "INTEGER NOT NULL DEFAULT 0")
}
