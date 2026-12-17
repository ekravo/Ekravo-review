package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ekravo/Ekravo-review/v2/internal/textutil"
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
	ID                int64         `json:"id"`
	Fingerprint       string        `json:"fingerprint"`
	Repo              string        `json:"repo"`
	PR                int           `json:"pr"`
	File              string        `json:"file"`
	Path              string        `json:"path"`
	Line              int           `json:"line"`
	Severity          string        `json:"severity"`
	Category          string        `json:"category"`
	Title             string        `json:"title"`
	Body              string        `json:"body,omitempty"`
	Evidence          string        `json:"evidence,omitempty"`
	Status            FindingStatus `json:"status"`
	WaivedBy          string        `json:"waived_by,omitempty"`
	WaivedAt          time.Time     `json:"waived_at,omitempty"`
	WaiverReason      string        `json:"waiver_reason,omitempty"`
	ReviewID          int64         `json:"review_id,omitempty"`
	FirstSeenSHA      string        `json:"first_seen_sha,omitempty"`
	LastSeenSHA       string        `json:"last_seen_sha,omitempty"`
	FirstSeenReviewID int64         `json:"first_seen_review_id,omitempty"`
	LastSeenReviewID  int64         `json:"last_seen_review_id,omitempty"`
	ResolvedReviewID  int64         `json:"resolved_review_id,omitempty"`
	FirstSeenAt       time.Time     `json:"first_seen_at"`
	LastSeenAt        time.Time     `json:"last_seen_at"`
	CreatedAt         time.Time     `json:"created_at"`
	UpdatedAt         time.Time     `json:"updated_at"`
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
	// Body and Evidence are the human-readable detail and the verification
	// note, persisted so a lifecycle row is useful on its own.
	Body     string
	Evidence string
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

// reviewLifecycleMigrationVersion adds review-scoped finding columns, the
// review_events audit trail, and the waivers table. It upgrades an existing
// database in place: the R5 tables stay usable, so history is never dropped.
const reviewLifecycleMigrationVersion = 2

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

// reviewLifecycleDDL extends findings with review identity and the optional
// detail fields, then adds the review-scoped audit trail and the waivers table.
// ALTER TABLE is safe here because the migration is versioned and runs inside
// one transaction: a failure rolls back every statement.
const reviewLifecycleDDL = `
ALTER TABLE findings ADD COLUMN review_id INTEGER NOT NULL DEFAULT 0;
ALTER TABLE findings ADD COLUMN path TEXT NOT NULL DEFAULT '';
ALTER TABLE findings ADD COLUMN body TEXT NOT NULL DEFAULT '';
ALTER TABLE findings ADD COLUMN evidence TEXT NOT NULL DEFAULT '';
ALTER TABLE findings ADD COLUMN first_seen_review_id INTEGER NOT NULL DEFAULT 0;
ALTER TABLE findings ADD COLUMN last_seen_review_id INTEGER NOT NULL DEFAULT 0;
ALTER TABLE findings ADD COLUMN resolved_review_id INTEGER NOT NULL DEFAULT 0;
ALTER TABLE findings ADD COLUMN created_at TEXT NOT NULL DEFAULT '';
ALTER TABLE findings ADD COLUMN updated_at TEXT NOT NULL DEFAULT '';
UPDATE findings SET path = file WHERE path = '';
UPDATE findings SET created_at = first_seen_at WHERE created_at = '';
UPDATE findings SET updated_at = last_seen_at WHERE updated_at = '';
CREATE INDEX IF NOT EXISTS idx_findings_last_seen ON findings(last_seen_review_id);
CREATE TABLE IF NOT EXISTS review_events (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	review_id  INTEGER NOT NULL DEFAULT 0,
	type       TEXT    NOT NULL,
	payload    TEXT    NOT NULL DEFAULT '{}',
	created_at TEXT    NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_review_events_review ON review_events(review_id, id DESC);
CREATE TABLE IF NOT EXISTS waivers (
	fingerprint TEXT PRIMARY KEY,
	reason      TEXT NOT NULL DEFAULT '',
	created_by  TEXT NOT NULL DEFAULT '',
	expires_at  TEXT NOT NULL DEFAULT '',
	created_at  TEXT NOT NULL
);
CREATE TRIGGER IF NOT EXISTS findings_fingerprint_length
BEFORE INSERT ON findings
WHEN length(NEW.fingerprint) > 256
BEGIN
	SELECT RAISE(ABORT, 'invalid finding fingerprint');
END;
`

// schemaMigrations is the ordered list of versioned schema changes applied
// after the base reviews/settings schema.
var schemaMigrations = []schemaMigration{
	{version: findingsMigrationVersion, name: "findings_lifecycle", ddl: findingsDDL},
	{version: reviewLifecycleMigrationVersion, name: "review_lifecycle", ddl: reviewLifecycleDDL},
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
	reviewID := s.reviewIDForHead(ctx, repo, pr, headSHA)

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
		w, err := upsertFinding(ctx, tx, repo, pr, headSHA, reviewID, u, now)
		if err != nil {
			return nil, err
		}
		kind := EventCarried
		switch {
		case w.Created:
			kind = EventOpened
		case w.Previous == FindingResolved:
			kind = EventReopened
		}
		if err := insertFindingEvent(ctx, tx, w.State, kind, "", "", headSHA, now); err != nil {
			return nil, err
		}
		out.Findings = append(out.Findings, w.State)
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
			`UPDATE findings SET status = ?, resolved_review_id = ?, updated_at = ? WHERE id = ?`,
			string(FindingResolved), reviewID, now.Format(time.RFC3339), st.ID); err != nil {
			return nil, fmt.Errorf("resolve finding %d: %w", st.ID, err)
		}
		st.Status = FindingResolved
		st.ResolvedReviewID = reviewID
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

// findingWrite is the outcome of writing one observed finding. The caller maps
// Created/Previous onto its own event vocabulary.
type findingWrite struct {
	State    FindingState
	Created  bool
	Previous FindingStatus
}

// waiverRow is one persisted waiver as read from the waivers table.
type waiverRow struct {
	Fingerprint string
	Reason      string
	CreatedBy   string
	ExpiresAt   string
	CreatedAt   string
}

// active reports whether the waiver still applies at now. An empty expiry
// means the waiver never expires.
func (w waiverRow) active(now time.Time) bool {
	if strings.TrimSpace(w.ExpiresAt) == "" {
		return true
	}
	expires, err := time.Parse(time.RFC3339, w.ExpiresAt)
	if err != nil {
		// An unparseable expiry must not silently waive forever: fail closed
		// and let the finding block again.
		return false
	}
	return now.Before(expires)
}

// querier is the read/write surface shared by *sql.DB and *sql.Tx, so the
// waiver helpers work both inside a round transaction and on their own.
type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// loadWaivers reads every waiver keyed by fingerprint. The table is small and
// a review round needs all of them, so one query beats a lookup per finding.
func loadWaivers(ctx context.Context, q querier) (map[string]waiverRow, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT fingerprint, reason, created_by, expires_at, created_at FROM waivers`)
	if err != nil {
		return nil, fmt.Errorf("load waivers: %w", err)
	}
	defer rows.Close()

	out := map[string]waiverRow{}
	for rows.Next() {
		var w waiverRow
		if err := rows.Scan(&w.Fingerprint, &w.Reason, &w.CreatedBy, &w.ExpiresAt, &w.CreatedAt); err != nil {
			return nil, fmt.Errorf("load waivers: %w", err)
		}
		out[w.Fingerprint] = w
	}
	return out, rows.Err()
}

// upsertFinding writes one observed finding and reports whether it created or
// updated a row. A fingerprint covered by an active waiver is stored as waived
// even when a review still reports it; a row whose only waiver has expired is
// reopened so it blocks again.
func upsertFinding(ctx context.Context, tx *sql.Tx, repo string, pr int, headSHA string, reviewID int64, u FindingUpdate, now time.Time) (findingWrite, error) {
	fp := strings.TrimSpace(u.Fingerprint)
	previous, err := findingByFingerprint(ctx, tx, repo, pr, fp)
	if err != nil {
		return findingWrite{}, err
	}
	waivers, err := loadWaivers(ctx, tx)
	if err != nil {
		return findingWrite{}, err
	}

	stamp := now.Format(time.RFC3339)
	status := FindingOpen
	waivedBy, waivedAt, reason := "", "", ""
	if w, ok := waivers[fp]; ok {
		if w.active(now) {
			status = FindingWaived
			waivedBy = w.CreatedBy
			waivedAt = w.CreatedAt
			reason = w.Reason
		}
	} else if previous != nil && previous.Status == FindingWaived {
		// A waiver recorded through the command path has no waivers row; it is
		// a durable acceptance and must survive later rounds.
		status = FindingWaived
		waivedBy = previous.WaivedBy
		waivedAt = formatTime(previous.WaivedAt)
		reason = previous.WaiverReason
	}

	path := strings.TrimSpace(u.File)
	if previous == nil {
		if _, err := tx.ExecContext(ctx, `
INSERT INTO findings (fingerprint, repo, pr, file, path, line, severity, category, title,
	body, evidence, status, waived_by, waived_at, waiver_reason, review_id,
	first_seen_sha, last_seen_sha, first_seen_review_id, last_seen_review_id,
	first_seen_at, last_seen_at, created_at, updated_at, rounds)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1)`,
			fp, repo, pr, path, path, u.Line, string(u.Severity),
			strings.TrimSpace(u.Category), strings.TrimSpace(u.Title),
			u.Body, u.Evidence, string(status), waivedBy, waivedAt, reason, reviewID,
			headSHA, headSHA, reviewID, reviewID, stamp, stamp, stamp, stamp); err != nil {
			return findingWrite{}, fmt.Errorf("insert finding %s: %w", fp, err)
		}
	} else {
		if _, err := tx.ExecContext(ctx, `
UPDATE findings
SET file = ?, path = ?, line = ?, severity = ?, category = ?, title = ?, body = ?,
	evidence = ?, status = ?, waived_by = ?, waived_at = ?, waiver_reason = ?,
	review_id = ?, last_seen_sha = ?, last_seen_review_id = ?, last_seen_at = ?,
	updated_at = ?, rounds = rounds + 1
WHERE id = ?`,
			path, path, u.Line, string(u.Severity), strings.TrimSpace(u.Category),
			strings.TrimSpace(u.Title), u.Body, u.Evidence, string(status),
			waivedBy, waivedAt, reason, reviewID, headSHA, reviewID, stamp, stamp,
			previous.ID); err != nil {
			return findingWrite{}, fmt.Errorf("update finding %s: %w", fp, err)
		}
	}

	state, err := findingByFingerprint(ctx, tx, repo, pr, fp)
	if err != nil {
		return findingWrite{}, err
	}
	if state == nil {
		return findingWrite{}, fmt.Errorf("finding %s vanished after write", fp)
	}
	w := findingWrite{State: *state, Created: previous == nil}
	if previous != nil {
		w.Previous = previous.Status
	}
	return w, nil
}

// formatTime renders a time as the RFC3339 text the schema stores. A zero
// time becomes the empty string so "never" round-trips.
func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// reviewIDForHead resolves the review row a legacy RecordRound call belongs to.
// A database with no matching row returns 0; lifecycle writes then stay
// PR-scoped but unlinked, which is what the pre-R8a callers expect.
func (s *Store) reviewIDForHead(ctx context.Context, repo string, pr int, headSHA string) int64 {
	var id int64
	if err := s.db.QueryRowContext(ctx,
		`SELECT id FROM reviews WHERE repo = ? AND pr = ? AND head_sha = ?`, repo, pr, headSHA).Scan(&id); err != nil {
		return 0
	}
	return id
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
const findingColumns = `id, fingerprint, repo, pr, file, path, line, severity, category, title,
	body, evidence, status, waived_by, waived_at, waiver_reason, review_id,
	first_seen_sha, last_seen_sha, first_seen_review_id, last_seen_review_id,
	resolved_review_id, first_seen_at, last_seen_at, created_at, updated_at, rounds`

func scanFinding(row scanner) (*FindingState, error) {
	var st FindingState
	var status, waivedAt, firstSeenAt, lastSeenAt, createdAt, updatedAt string
	if err := row.Scan(&st.ID, &st.Fingerprint, &st.Repo, &st.PR, &st.File, &st.Path,
		&st.Line, &st.Severity, &st.Category, &st.Title, &st.Body, &st.Evidence,
		&status, &st.WaivedBy, &waivedAt, &st.WaiverReason, &st.ReviewID,
		&st.FirstSeenSHA, &st.LastSeenSHA, &st.FirstSeenReviewID,
		&st.LastSeenReviewID, &st.ResolvedReviewID, &firstSeenAt, &lastSeenAt,
		&createdAt, &updatedAt, &st.Rounds); err != nil {
		return nil, err
	}
	st.Status = FindingStatus(status)
	st.WaivedAt, _ = time.Parse(time.RFC3339, waivedAt)
	st.FirstSeenAt, _ = time.Parse(time.RFC3339, firstSeenAt)
	st.LastSeenAt, _ = time.Parse(time.RFC3339, lastSeenAt)
	st.CreatedAt, _ = time.Parse(time.RFC3339, createdAt)
	st.UpdatedAt, _ = time.Parse(time.RFC3339, updatedAt)
	if st.Path == "" {
		st.Path = st.File
	}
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
		reason = textutil.TruncateBytes(reason, 500)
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
// fingerprint is present here must not block. A finding whose waiver has
// expired is omitted, so it blocks again without waiting for a new round.
func (s *Store) WaivedFingerprints(ctx context.Context, repo string, pr int) (map[string]string, error) {
	waived, err := s.WaivedFindings(ctx, repo, pr)
	if err != nil {
		return nil, err
	}
	rows, err := loadWaivers(ctx, s.db)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	out := make(map[string]string, len(waived)+len(rows))
	// An active waiver applies even before a review has observed the finding,
	// so a maintainer can accept a fingerprint ahead of the next round.
	for fp, w := range rows {
		if w.active(now) {
			out[fp] = w.CreatedBy
		}
	}
	for _, st := range waived {
		if w, ok := rows[st.Fingerprint]; ok && !w.active(now) {
			continue
		}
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
