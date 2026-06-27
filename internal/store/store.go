package store

import (
	"database/sql"
	"fmt"
)

// Store wraps a *sql.DB with coordinator persistence methods. It is the only
// package that touches SQLite; the coordinator calls into it with row structs
// using int64 unix-nano timestamps so there is no dependency cycle (store does
// not import the coordinator package).
type Store struct {
	db *sql.DB
}

// New wraps an already-open database (see Open).
func New(db *sql.DB) *Store {
	return &Store{db: db}
}

// LeaseRow is the persisted shape of a coordinator lease.
type LeaseRow struct {
	Path      string
	AgentID   string
	ClaimedAt int64 // unix-nano; 0 = unset
	ExpiresAt int64 // unix-nano; 0 = no expiry
	LastWrite int64 // unix-nano
}

// AgentRow is the persisted shape of a coordinator agent.
type AgentRow struct {
	ID            string
	Vendor        string
	NativeSession string
	TaskTitle     string
	Stage         string
	Worktree      string
	Branch        string
	StartedAt     int64
	LastHeartbeat int64
	Alive         bool
	Paused        bool // MG: operator-pause flag (kill-switch or per-agent pause)
}

// UpsertLease inserts or replaces a lease row keyed by path.
func (s *Store) UpsertLease(r LeaseRow) error {
	_, err := s.db.Exec(`INSERT INTO leases(path,agent_id,claimed_at,expires_at,last_write)
VALUES(?,?,?,?,?)
ON CONFLICT(path) DO UPDATE SET
  agent_id=excluded.agent_id,
  claimed_at=excluded.claimed_at,
  expires_at=excluded.expires_at,
  last_write=excluded.last_write`,
		r.Path, r.AgentID, r.ClaimedAt, r.ExpiresAt, r.LastWrite)
	return err
}

// DeleteLease removes a single lease row by path.
func (s *Store) DeleteLease(path string) error {
	_, err := s.db.Exec(`DELETE FROM leases WHERE path=?`, path)
	return err
}

// DeleteLeasesByAgent removes every lease held by an agent; returns the count.
func (s *Store) DeleteLeasesByAgent(agentID string) (int64, error) {
	res, err := s.db.Exec(`DELETE FROM leases WHERE agent_id=?`, agentID)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// LoadLeases returns all persisted lease rows.
func (s *Store) LoadLeases() ([]LeaseRow, error) {
	rows, err := s.db.Query(`SELECT path,agent_id,claimed_at,expires_at,last_write FROM leases`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LeaseRow
	for rows.Next() {
		var r LeaseRow
		if err := rows.Scan(&r.Path, &r.AgentID, &r.ClaimedAt, &r.ExpiresAt, &r.LastWrite); err != nil {
			return nil, fmt.Errorf("scan lease: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// UpsertAgent inserts or replaces an agent row keyed by id.
func (s *Store) UpsertAgent(r AgentRow) error {
	alive := 0
	if r.Alive {
		alive = 1
	}
	paused := 0
	if r.Paused {
		paused = 1
	}
	_, err := s.db.Exec(`INSERT INTO agents(id,vendor,native_session,task_title,stage,worktree,branch,started_at,last_heartbeat,alive,paused)
VALUES(?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(id) DO UPDATE SET
  vendor=excluded.vendor,
  native_session=excluded.native_session,
  task_title=excluded.task_title,
  stage=excluded.stage,
  worktree=excluded.worktree,
  branch=excluded.branch,
  started_at=excluded.started_at,
  last_heartbeat=excluded.last_heartbeat,
  alive=excluded.alive,
  paused=excluded.paused`,
		r.ID, r.Vendor, r.NativeSession, r.TaskTitle, r.Stage, r.Worktree, r.Branch,
		r.StartedAt, r.LastHeartbeat, alive, paused)
	return err
}

// TouchHeartbeat updates only the last_heartbeat column (cheap, called often).
func (s *Store) TouchHeartbeat(id string, ts int64) error {
	_, err := s.db.Exec(`UPDATE agents SET last_heartbeat=? WHERE id=?`, ts, id)
	return err
}

// SetStage updates only the stage column.
func (s *Store) SetStage(id, stage string) error {
	_, err := s.db.Exec(`UPDATE agents SET stage=? WHERE id=?`, stage, id)
	return err
}

// MarkAgentDead flips alive=0 for an agent.
func (s *Store) MarkAgentDead(id string) error {
	_, err := s.db.Exec(`UPDATE agents SET alive=0 WHERE id=?`, id)
	return err
}

// SetPaused sets the operator-pause flag for one agent (MG).
func (s *Store) SetPaused(id string, paused bool) error {
	v := 0
	if paused {
		v = 1
	}
	_, err := s.db.Exec(`UPDATE agents SET paused=? WHERE id=?`, v, id)
	return err
}

// SetPausedAll sets the operator-pause flag for every alive agent (MG kill-switch).
// Returns the number of rows changed.
func (s *Store) SetPausedAll(paused bool) (int64, error) {
	v := 0
	if paused {
		v = 1
	}
	res, err := s.db.Exec(`UPDATE agents SET paused=? WHERE alive=1`, v)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// RecordCost appends a running-cost snapshot to the cost_ledger (MG #6, FR2).
// Keyed by (agent_id, ts) so a re-reported cost at the same instant upserts
// rather than duplicates. Token counts are 0 from the claude statusline hook
// (which only carries cost); a future richer hook can fill them in.
func (s *Store) RecordCost(agentID string, ts int64, costUSD float64) error {
	_, err := s.db.Exec(`INSERT INTO cost_ledger(agent_id,ts,cost_usd,in_tokens,out_tokens)
VALUES(?,?,?,?,?)
ON CONFLICT(agent_id,ts) DO UPDATE SET cost_usd=excluded.cost_usd, in_tokens=excluded.in_tokens, out_tokens=excluded.out_tokens`,
		agentID, ts, costUSD, 0, 0)
	return err
}

// LoadAgents returns all persisted agent rows.
func (s *Store) LoadAgents() ([]AgentRow, error) {
	rows, err := s.db.Query(`SELECT id,vendor,native_session,task_title,stage,worktree,branch,started_at,last_heartbeat,alive,paused FROM agents`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AgentRow
	for rows.Next() {
		var r AgentRow
		var alive, paused int
		if err := rows.Scan(&r.ID, &r.Vendor, &r.NativeSession, &r.TaskTitle, &r.Stage,
			&r.Worktree, &r.Branch, &r.StartedAt, &r.LastHeartbeat, &alive, &paused); err != nil {
			return nil, fmt.Errorf("scan agent: %w", err)
		}
		r.Alive = alive != 0
		r.Paused = paused != 0
		out = append(out, r)
	}
	return out, rows.Err()
}
