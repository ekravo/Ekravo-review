package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Finding lifecycle (R5/R-08). The reviews table keeps the per-commit JSON blob
// for compatibility with everything that reads a review; the findings and
// finding_events tables are the durable record of what happened to one defect
// across rounds. Rows are keyed by the fingerprint review.Finding.Fingerprint
// produces (file|category|lower(title), no line), so a push that only shifts
// lines does not create a second lifecycle row.

// FindingStatus is the lifecycle state of one fingerprint on one pull request.
type FindingStatus string

const (
	// FindingOpen means the defect is still reported by the latest round.
	FindingOpen FindingStatus = "open"
	// FindingResolved means a later round stopped reporting it.
	FindingResolved FindingStatus = "resolved"
	// FindingWaived means a maintainer accepted it; it no longer blocks.
	FindingWaived FindingStatus = "waived"
)

// Event kinds recorded in finding_events. They are part of the audit trail, so
// they are stable strings rather than an untyped free-for-all.
const (
	EventOpened   = "opened"
	EventCarried  = "carried"
	EventReopened = "reopened"
	EventResolved = "resolved"
	EventWaived   = "waived"
)

// FindingState is the durable lifecycle record for one finding fingerprint on
// one pull request.
type FindingState struct {
	ID           int64         `json:"id"`
	Fingerprint  string        `json:"fingerprint"`
	Repo         string        `json:"repo"`
	PR           int           `json:"pr"`
	File         string        `json:"file"`
	Line         int           `json:"line"`
	Severity     string        `json:"severity"`
	Category     string        `json:"category"`
	Title        string        `json:"title"`
	Status       FindingStatus `json:"status"`
	WaivedBy     string        `json:"waived_by,omitempty"`
	WaivedAt     time.Time     `json:"waived_at,omitempty"`
	WaiverReason string        `json:"waiver_reason,omitempty"`
	FirstSeenSHA string        `json:"first_seen_sha,omitempty"`
	LastSeenSHA  string        `json:"last_seen_sha,omitempty"`
	FirstSeenAt  time.Time     `json:"first_seen_at"`
	LastSeenAt   time.Time     `json:"last_seen_at"`
	// Rounds counts how many review rounds reported this fingerprint. A row
	// created by a waiver alone has 0: no review has observed it yet.
	Rounds int `json:"rounds"`
}

// FindingEvent is one entry in a finding's audit trail.
type FindingEvent struct {
	ID          int64     `json:"id"`
	FindingID   int64     `json:"finding_id"`
	Fingerprint string    `json:"fingerprint"`
	Repo        string    `json:"repo"`
	PR          int       `json:"pr"`
	Kind        string    `json:"kind"`
	Actor       string    `json:"actor,omitempty"`
	Note        string    `json:"note,omitempty"`
	HeadSHA     string    `json:"head_sha,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
}

// FindingUpdate is one finding observed in a review round. The store does not
// import the review package, so the caller maps its validated findings onto
// this shape keyed by review.Finding.Fingerprint.
type FindingUpdate struct {
	Fingerprint string
	File        string
	Line        int
	Severity    string
	Category    string
	Title       string
}

// RoundResult is what one review round did to the lifecycle record.
type RoundResult struct {
	// Findings holds the state of every fingerprint this round reported,
	// including carried-forward ones.
	Findings []FindingState
	// Resolved lists open findings this round no longer reports.
	Resolved []FindingState
}

// schemaMigration is one versioned schema change. Each entry is applied once
// and recorded in schema_migrations, so a later chunk can append a migration
// without re-running (or hand-editing) the ones already deployed.
type schemaMigration struct {
	version int
	name    string
	ddl     string
}

// findingsMigrationVersion is the schema version that introduced the findings
// lifecycle tables. It is the first versioned migration in this repository.
const findingsMigrationVersion = 1

// findingsDDL creates the lifecycle tables. Every statement is idempotent so a
// database that already carries the tables from an interrupted migration is
// upgraded, not failed.
const findingsDDL = `
CREATE TABLE IF NOT EXISTS findings (
	id             INTEGER PRIMARY KEY AUTOINCREMENT,
	fingerprint    TEXT    NOT NULL,
	repo           TEXT    NOT NULL,
	pr             INTEGER NOT NULL,
	file           TEXT    NOT NULL DEFAULT '',
	line           INTEGER NOT NULL DEFAULT 0,
	severity       TEXT    NOT NULL DEFAULT '',
	category       TEXT    NOT NULL DEFAULT '',
	title          TEXT    NOT NULL DEFAULT '',
	status         TEXT    NOT NULL DEFAULT 'open',
	waived_by      TEXT    NOT NULL DEFAULT '',
	waived_at      TEXT    NOT NULL DEFAULT '',
	waiver_reason  TEXT    NOT NULL DEFAULT '',
	first_seen_sha TEXT    NOT NULL DEFAULT '',
	last_seen_sha  TEXT    NOT NULL DEFAULT '',
	first_seen_at  TEXT    NOT NULL,
	last_seen_at   TEXT    NOT NULL,
	rounds         INTEGER NOT NULL DEFAULT 1,
	UNIQUE(repo, pr, fingerprint)
);
CREATE INDEX IF NOT EXISTS idx_findings_pr ON findings(repo, pr, status);
CREATE TABLE IF NOT EXISTS finding_events (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	finding_id  INTEGER NOT NULL REFERENCES findings(id) ON DELETE CASCADE,
	fingerprint TEXT    NOT NULL,
	repo        TEXT    NOT NULL,
	pr          INTEGER NOT NULL,
	kind        TEXT    NOT NULL,
	actor       TEXT    NOT NULL DEFAULT '',
	note        TEXT    NOT NULL DEFAULT '',
	head_sha    TEXT    NOT NULL DEFAULT '',
	created_at  TEXT    NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_finding_events_finding ON finding_events(finding_id, id DESC);
CREATE INDEX IF NOT EXISTS idx_finding_events_pr ON finding_events(repo, pr, id DESC);
`

// schemaMigrations is the ordered list of versioned schema changes applied
// after the base reviews/settings schema.
var schemaMigrations = []schemaMigration{
	{version: findingsMigrationVersion, name: "findings_lifecycle", ddl: findingsDDL},
}

// applyMigrations runs every schema migration the database has not recorded
// yet, inside the caller's transaction. A failure rolls the whole upgrade back
// so the database never carries a half-applied version.
func applyMigrations(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS schema_migrations (
	version    INTEGER PRIMARY KEY,
	name       TEXT    NOT NULL,
	applied_at TEXT    NOT NULL
)`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	applied := map[int]bool{}
	rows, err := tx.QueryContext(ctx, `SELECT version FROM schema_migrations`)
	if err != nil {
		return fmt.Errorf("read schema_migrations: %w", err)
	}
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			rows.Close()
			return fmt.Errorf("read schema_migrations: %w", err)
		}
		applied[v] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("read schema_migrations: %w", err)
	}
	rows.Close()

	for _, m := range schemaMigrations {
		if applied[m.version] {
			continue
		}
		if _, err := tx.ExecContext(ctx, m.ddl); err != nil {
			return fmt.Errorf("apply migration %d (%s): %w", m.version, m.name, err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)`,
			m.version, m.name, time.Now().UTC().Format(time.RFC3339)); err != nil {
			return fmt.Errorf("record migration %d (%s): %w", m.version, m.name, err)
		}
	}
	return nil
}

// RecordRound persists one review round: every observed finding is upserted
// (opening, carrying, or reopening it) and every open finding the round no
// longer reports is resolved. Waived rows are never resolved: a waiver is a
// decision a maintainer made, not a state a review round can clear.
func (s *Store) RecordRound(ctx context.Context, repo string, pr int, headSHA string, findings []FindingUpdate) (*RoundResult, error) {
	repo = strings.TrimSpace(repo)
	if repo == "" {
		return nil, errors.New("record findings: repository is empty")
	}
	if pr <= 0 {
		return nil, errors.New("record findings: pull request number must be positive")
	}
	now := time.Now().UTC()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("record findings: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	active := make(map[string]bool, len(findings))
	out := &RoundResult{Findings: make([]FindingState, 0, len(findings)), Resolved: []FindingState{}}
	for _, u := range findings {
		fp := strings.TrimSpace(u.Fingerprint)
		if fp == "" {
			// A finding without a fingerprint cannot be tracked; skipping it
			// keeps the round honest instead of writing an unusable row.
			continue
		}
		active[fp] = true
		state, kind, err := upsertFinding(ctx, tx, repo, pr, headSHA, u, now)
		if err != nil {
			return nil, err
		}
		if err := insertFindingEvent(ctx, tx, state, kind, "", "", headSHA, now); err != nil {
			return nil, err
		}
		out.Findings = append(out.Findings, state)
	}

	open, err := findingsByStatus(ctx, tx, repo, pr, FindingOpen)
	if err != nil {
		return nil, err
	}
	for _, st := range open {
		if active[st.Fingerprint] {
			continue
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE findings SET status = ? WHERE id = ?`, string(FindingResolved), st.ID); err != nil {
			return nil, fmt.Errorf("resolve finding %d: %w", st.ID, err)
		}
		st.Status = FindingResolved
		if err := insertFindingEvent(ctx, tx, st, EventResolved, "", "", headSHA, now); err != nil {
			return nil, err
		}
		out.Resolved = append(out.Resolved, st)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("record findings: %w", err)
	}
	committed = true
	return out, nil
}

// upsertFinding writes one observed finding and reports which lifecycle event
// the write represents.
func upsertFinding(ctx context.Context, tx *sql.Tx, repo string, pr int, headSHA string, u FindingUpdate, now time.Time) (FindingState, string, error) {
	fp := strings.TrimSpace(u.Fingerprint)
	previous, err := findingByFingerprint(ctx, tx, repo, pr, fp)
	if err != nil {
		return FindingState{}, "", err
	}

	stamp := now.Format(time.RFC3339)
	kind := EventOpened
	status := string(FindingOpen)
	if previous != nil {
		status = string(previous.Status)
		switch previous.Status {
		case FindingResolved:
			// The defect came back: reopen it rather than inventing a second row.
			status = string(FindingOpen)
			kind = EventReopened
		case FindingWaived:
			// A waiver outlives rounds: the maintainer accepted this defect.
			status = string(FindingWaived)
			kind = EventCarried
		default:
			kind = EventCarried
		}
	}

	if previous == nil {
		if _, err := tx.ExecContext(ctx, `
INSERT INTO findings (fingerprint, repo, pr, file, line, severity, category, title, status,
	first_seen_sha, last_seen_sha, first_seen_at, last_seen_at, rounds)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1)`,
			fp, repo, pr, strings.TrimSpace(u.File), u.Line, string(u.Severity),
			strings.TrimSpace(u.Category), strings.TrimSpace(u.Title), status,
			headSHA, headSHA, stamp, stamp); err != nil {
			return FindingState{}, "", fmt.Errorf("insert finding %s: %w", fp, err)
		}
	} else {
		if _, err := tx.ExecContext(ctx, `
UPDATE findings
SET file = ?, line = ?, severity = ?, category = ?, title = ?, status = ?,
	last_seen_sha = ?, last_seen_at = ?, rounds = rounds + 1
WHERE id = ?`,
			strings.TrimSpace(u.File), u.Line, string(u.Severity),
			strings.TrimSpace(u.Category), strings.TrimSpace(u.Title), status,
			headSHA, stamp, previous.ID); err != nil {
			return FindingState{}, "", fmt.Errorf("update finding %s: %w", fp, err)
		}
	}

	state, err := findingByFingerprint(ctx, tx, repo, pr, fp)
	if err != nil {
		return FindingState{}, "", err
	}
	if state == nil {
		return FindingState{}, "", fmt.Errorf("finding %s vanished after write", fp)
	}
	return *state, kind, nil
}

// insertFindingEvent appends one audit-trail row.
func insertFindingEvent(ctx context.Context, tx *sql.Tx, st FindingState, kind, actor, note, headSHA string, now time.Time) error {
	if _, err := tx.ExecContext(ctx, `
INSERT INTO finding_events (finding_id, fingerprint, repo, pr, kind, actor, note, head_sha, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		st.ID, st.Fingerprint, st.Repo, st.PR, kind, actor, note, headSHA,
		now.Format(time.RFC3339)); err != nil {
		return fmt.Errorf("record finding event %s for %s: %w", kind, st.Fingerprint, err)
	}
	return nil
}

// findingColumns is the projection every finding read uses.
const findingColumns = `id, fingerprint, repo, pr, file, line, severity, category, title,
	status, waived_by, waived_at, waiver_reason, first_seen_sha, last_seen_sha,
	first_seen_at, last_seen_at, rounds`

func scanFinding(row scanner) (*FindingState, error) {
	var st FindingState
	var status, waivedAt, firstSeenAt, lastSeenAt string
	if err := row.Scan(&st.ID, &st.Fingerprint, &st.Repo, &st.PR, &st.File, &st.Line,
		&st.Severity, &st.Category, &st.Title, &status, &st.WaivedBy, &waivedAt,
		&st.WaiverReason, &st.FirstSeenSHA, &st.LastSeenSHA, &firstSeenAt,
		&lastSeenAt, &st.Rounds); err != nil {
		return nil, err
	}
	st.Status = FindingStatus(status)
	st.WaivedAt, _ = time.Parse(time.RFC3339, waivedAt)
	st.FirstSeenAt, _ = time.Parse(time.RFC3339, firstSeenAt)
	st.LastSeenAt, _ = time.Parse(time.RFC3339, lastSeenAt)
	return &st, nil
}

func findingByFingerprint(ctx context.Context, tx *sql.Tx, repo string, pr int, fingerprint string) (*FindingState, error) {
	row := tx.QueryRowContext(ctx,
		`SELECT `+findingColumns+` FROM findings WHERE repo = ? AND pr = ? AND fingerprint = ?`,
		repo, pr, fingerprint)
	st, err := scanFinding(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load finding %s: %w", fingerprint, err)
	}
	return st, nil
}

func findingsByStatus(ctx context.Context, tx *sql.Tx, repo string, pr int, status FindingStatus) ([]FindingState, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT `+findingColumns+` FROM findings WHERE repo = ? AND pr = ? AND status = ? ORDER BY id`,
		repo, pr, string(status))
	if err != nil {
		return nil, fmt.Errorf("list findings: %w", err)
	}
	defer rows.Close()

	var out []FindingState
	for rows.Next() {
		st, err := scanFinding(rows)
		if err != nil {
			return nil, fmt.Errorf("list findings: %w", err)
		}
		out = append(out, *st)
	}
	return out, rows.Err()
}

// WaiveFinding records that a maintainer accepted a finding, so it no longer
// blocks the verdict or an auto-merge. Who waived it and when is persisted, and
// the waiver is written to the audit trail. The row is created if a review
// round has not recorded it yet, so a waiver can be issued right after an
// upgrade.
func (s *Store) WaiveFinding(ctx context.Context, repo string, pr int, fingerprint, actor, reason, headSHA string) (FindingState, error) {
	fp := strings.TrimSpace(fingerprint)
	if fp == "" {
		return FindingState{}, errors.New("waive finding: fingerprint is empty")
	}
	repo = strings.TrimSpace(repo)
	if repo == "" {
		return FindingState{}, errors.New("waive finding: repository is empty")
	}
	if pr <= 0 {
		return FindingState{}, errors.New("waive finding: pull request number must be positive")
	}
	actor = strings.TrimSpace(actor)
	if actor == "" {
		actor = "unknown"
	}
	reason = strings.Join(strings.Fields(reason), " ")
	if len(reason) > 500 {
		reason = reason[:500]
	}
	now := time.Now().UTC()
	stamp := now.Format(time.RFC3339)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return FindingState{}, fmt.Errorf("waive finding: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	if _, err := tx.ExecContext(ctx, `
INSERT INTO findings (fingerprint, repo, pr, status, waived_by, waived_at, waiver_reason,
	first_seen_sha, last_seen_sha, first_seen_at, last_seen_at, rounds)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0)
ON CONFLICT(repo, pr, fingerprint) DO UPDATE SET
	status        = excluded.status,
	waived_by     = excluded.waived_by,
	waived_at     = excluded.waived_at,
	waiver_reason = excluded.waiver_reason`,
		fp, repo, pr, string(FindingWaived), actor, stamp, reason,
		headSHA, headSHA, stamp, stamp); err != nil {
		return FindingState{}, fmt.Errorf("waive finding %s: %w", fp, err)
	}

	state, err := findingByFingerprint(ctx, tx, repo, pr, fp)
	if err != nil {
		return FindingState{}, err
	}
	if state == nil {
		return FindingState{}, fmt.Errorf("waive finding %s: row missing after write", fp)
	}
	if err := insertFindingEvent(ctx, tx, *state, EventWaived, actor, reason, headSHA, now); err != nil {
		return FindingState{}, err
	}

	if err := tx.Commit(); err != nil {
		return FindingState{}, fmt.Errorf("waive finding: %w", err)
	}
	committed = true
	return *state, nil
}

// WaivedFindings returns the waived lifecycle rows for a pull request.
func (s *Store) WaivedFindings(ctx context.Context, repo string, pr int) ([]FindingState, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+findingColumns+` FROM findings WHERE repo = ? AND pr = ? AND status = ? ORDER BY id`,
		strings.TrimSpace(repo), pr, string(FindingWaived))
	if err != nil {
		return nil, fmt.Errorf("list waivers: %w", err)
	}
	defer rows.Close()

	out := []FindingState{}
	for rows.Next() {
		st, err := scanFinding(rows)
		if err != nil {
			return nil, fmt.Errorf("list waivers: %w", err)
		}
		out = append(out, *st)
	}
	return out, rows.Err()
}

// WaivedFingerprints maps every waived fingerprint on a pull request to the
// login that waived it. This is the shape the verdict needs: a finding whose
// fingerprint is present here must not block.
func (s *Store) WaivedFingerprints(ctx context.Context, repo string, pr int) (map[string]string, error) {
	waived, err := s.WaivedFindings(ctx, repo, pr)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(waived))
	for _, st := range waived {
		out[st.Fingerprint] = st.WaivedBy
	}
	return out, nil
}

// FindingStates returns every lifecycle row for a pull request, oldest first.
func (s *Store) FindingStates(ctx context.Context, repo string, pr int) ([]FindingState, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+findingColumns+` FROM findings WHERE repo = ? AND pr = ? ORDER BY id`,
		strings.TrimSpace(repo), pr)
	if err != nil {
		return nil, fmt.Errorf("list findings: %w", err)
	}
	defer rows.Close()

	out := []FindingState{}
	for rows.Next() {
		st, err := scanFinding(rows)
		if err != nil {
			return nil, fmt.Errorf("list findings: %w", err)
		}
		out = append(out, *st)
	}
	return out, rows.Err()
}

// FindingEvents returns a pull request's audit trail, newest first.
func (s *Store) FindingEvents(ctx context.Context, repo string, pr, limit int) ([]FindingEvent, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT id, finding_id, fingerprint, repo, pr, kind, actor, note, head_sha, created_at
FROM finding_events WHERE repo = ? AND pr = ? ORDER BY id DESC LIMIT ?`,
		strings.TrimSpace(repo), pr, limit)
	if err != nil {
		return nil, fmt.Errorf("list finding events: %w", err)
	}
	defer rows.Close()

	out := []FindingEvent{}
	for rows.Next() {
		var e FindingEvent
		var createdAt string
		if err := rows.Scan(&e.ID, &e.FindingID, &e.Fingerprint, &e.Repo, &e.PR,
			&e.Kind, &e.Actor, &e.Note, &e.HeadSHA, &createdAt); err != nil {
			return nil, fmt.Errorf("list finding events: %w", err)
		}
		e.CreatedAt, _ = time.Parse(time.RFC3339, createdAt)
		out = append(out, e)
	}
	return out, rows.Err()
}
