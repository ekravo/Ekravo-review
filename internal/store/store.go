// Package store persists review state so restarts never re-review a commit or
// stack duplicate comments on a PR. It also backs the embedded dashboard.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"
)

// Review is one review attempt for a (repo, PR, head SHA).
type Review struct {
	ID           int64  `json:"id"`
	Repo         string `json:"repo"`
	PR           int    `json:"pr"`
	Title        string `json:"title"`
	URL          string `json:"url"`
	HeadSHA      string `json:"head_sha"`
	ReviewID     int64  `json:"review_id"`
	Verdict      string `json:"verdict"`
	Findings     int    `json:"findings"`
	FindingsJSON string `json:"-"`
	// MaxSeverity is the worst finding severity, precomputed on write so the
	// dashboard list can rank reviews without reading the findings blob. It is
	// never part of the JSON payload; the list endpoint exposes it as
	// "severity" instead.
	MaxSeverity      string `json:"-"`
	Model            string `json:"model"`
	DurationMS       int64  `json:"duration_ms"`
	PromptTokens     int    `json:"prompt_tokens"`
	CompletionTokens int    `json:"completion_tokens"`
	ContextFiles     int    `json:"context_files"`
	ContextChars     int    `json:"context_chars"`
	ContextMS        int64  `json:"context_ms"`
	Files            int    `json:"files"`
	Additions        int    `json:"additions"`
	Deletions        int    `json:"deletions"`
	Merged           bool   `json:"merged"`
	State            string `json:"state"`
	// MachineJSON is the hidden machine contract rendered into the posted
	// review body. It is stored so the dashboard API can expose the same
	// status, coverage, and findings an agent reads from GitHub.
	MachineJSON string    `json:"-"`
	CreatedAt   time.Time `json:"created_at"`
}

// Store wraps the SQLite database.
type Store struct {
	db  *sql.DB
	log *slog.Logger

	// learnMu guards learnReady and learnErr. A failed schema initialisation
	// must be retryable, so we cannot use sync.Once here.
	learnMu    sync.Mutex
	learnReady bool
	learnErr   error

	// overviewMu guards the memoised dashboard totals. The totals query is an
	// unconditional aggregate over every review ever recorded and the dashboard
	// requests it on every refresh, so one result is reused for
	// overviewTotalsTTL.
	overviewMu     sync.Mutex
	overviewCached Totals
	overviewAt     time.Time
	// overviewQueries counts executions of the totals aggregate. Tests use it to
	// prove the memoisation actually skips the query.
	overviewQueries atomic.Int64
}

// Open creates the database and applies the schema. The database file is
// created with 0600 permissions and any path containing a ".." segment after
// cleaning is rejected so a misconfigured path cannot escape the operator's
// intended directory.
func Open(path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("database path is empty")
	}
	cleaned := filepath.Clean(path)
	if hasPathTraversal(cleaned) {
		return nil, fmt.Errorf("database path %q contains a parent-directory segment", path)
	}
	if err := ensureDBFile(cleaned); err != nil {
		return nil, err
	}
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)", cleaned)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", cleaned, err)
	}
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(4)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("ping %s: %w", cleaned, err)
	}

	s := &Store{db: db, log: slog.Default()}
	if err := s.migrate(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// hasPathTraversal returns true when any path segment is the literal "..".
// filepath.Clean has already collapsed redundant segments, so this catches
// remaining traversal attempts such as a leading "../etc".
func hasPathTraversal(p string) bool {
	sep := string(filepath.Separator)
	for _, part := range strings.Split(p, sep) {
		if part == ".." {
			return true
		}
	}
	return false
}

// ensureDBFile creates the database file with 0600 permissions if it does not
// exist, and tightens the permissions of an existing file that is readable or
// writable by group or world.
func ensureDBFile(path string) error {
	dir := filepath.Dir(path)
	if dir != "" && dir != "." && dir != string(filepath.Separator) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create database directory %s: %w", dir, err)
		}
	}
	info, err := os.Stat(path)
	switch {
	case os.IsNotExist(err):
		f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
		if err != nil {
			return fmt.Errorf("create database file %s: %w", path, err)
		}
		_ = f.Close()
		return nil
	case err != nil:
		return fmt.Errorf("stat database file %s: %w", path, err)
	}
	mode := info.Mode().Perm()
	if mode&0o077 != 0 {
		if err := os.Chmod(path, 0o600); err != nil {
			return fmt.Errorf("database file %s has permissions %o: %w", path, mode, err)
		}
	}
	return nil
}

func (s *Store) migrate(ctx context.Context) error {
	// Run every schema change inside a single transaction. A failure rolls
	// back the whole migration so an interrupted upgrade does not leave the
	// database half-upgraded.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin migration: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	if _, err := tx.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS reviews (
	id            INTEGER PRIMARY KEY AUTOINCREMENT,
	repo          TEXT    NOT NULL,
	pr            INTEGER NOT NULL,
	title         TEXT    NOT NULL DEFAULT '',
	url           TEXT    NOT NULL DEFAULT '',
	head_sha      TEXT    NOT NULL,
	review_id     INTEGER NOT NULL DEFAULT 0,
	verdict       TEXT    NOT NULL DEFAULT '',
	findings      INTEGER NOT NULL DEFAULT 0,
	findings_json TEXT    NOT NULL DEFAULT '',
	max_severity  TEXT    NOT NULL DEFAULT '',
	model         TEXT    NOT NULL DEFAULT '',
	duration_ms   INTEGER NOT NULL DEFAULT 0,
	files         INTEGER NOT NULL DEFAULT 0,
	additions     INTEGER NOT NULL DEFAULT 0,
	deletions     INTEGER NOT NULL DEFAULT 0,
	merged        INTEGER NOT NULL DEFAULT 0,
	state         TEXT    NOT NULL DEFAULT '',
	machine_json  TEXT    NOT NULL DEFAULT '',
	prompt_tokens     INTEGER NOT NULL DEFAULT 0,
	completion_tokens INTEGER NOT NULL DEFAULT 0,
	context_files     INTEGER NOT NULL DEFAULT 0,
	context_chars     INTEGER NOT NULL DEFAULT 0,
	context_ms        INTEGER NOT NULL DEFAULT 0,
	created_at    TEXT    NOT NULL,
	UNIQUE(repo, pr, head_sha)
);
CREATE INDEX IF NOT EXISTS idx_reviews_pr ON reviews(repo, pr, id DESC);
CREATE INDEX IF NOT EXISTS idx_reviews_created ON reviews(created_at DESC);
CREATE TABLE IF NOT EXISTS settings (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
`); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}

	// Older databases predate the dashboard columns. Add anything missing
	// instead of dropping the table, so upgrades keep their history.
	existing := map[string]bool{}
	rows, err := tx.QueryContext(ctx, `PRAGMA table_info(reviews)`)
	if err != nil {
		return fmt.Errorf("inspect schema: %w", err)
	}
	for rows.Next() {
		var cid, notNull, pk int
		var name, typ string
		var dflt any
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			rows.Close()
			return fmt.Errorf("inspect schema: %w", err)
		}
		existing[name] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	columns := []struct{ name, ddl string }{
		{"title", "TEXT NOT NULL DEFAULT ''"},
		{"url", "TEXT NOT NULL DEFAULT ''"},
		{"findings_json", "TEXT NOT NULL DEFAULT ''"},
		{"max_severity", "TEXT NOT NULL DEFAULT ''"},
		{"duration_ms", "INTEGER NOT NULL DEFAULT 0"},
		{"files", "INTEGER NOT NULL DEFAULT 0"},
		{"additions", "INTEGER NOT NULL DEFAULT 0"},
		{"deletions", "INTEGER NOT NULL DEFAULT 0"},
		{"merged", "INTEGER NOT NULL DEFAULT 0"},
		{"state", "TEXT NOT NULL DEFAULT ''"},
		{"machine_json", "TEXT NOT NULL DEFAULT ''"},
		{"prompt_tokens", "INTEGER NOT NULL DEFAULT 0"},
		{"completion_tokens", "INTEGER NOT NULL DEFAULT 0"},
		{"context_files", "INTEGER NOT NULL DEFAULT 0"},
		{"context_chars", "INTEGER NOT NULL DEFAULT 0"},
		{"context_ms", "INTEGER NOT NULL DEFAULT 0"},
	}
	for _, c := range columns {
		if existing[c.name] {
			continue
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("ALTER TABLE reviews ADD COLUMN %s %s", c.name, c.ddl)); err != nil {
			return fmt.Errorf("add column %s: %w", c.name, err)
		}
	}
	// An upgraded database has findings blobs but no precomputed severity.
	// Backfill it once so the dashboard list keeps ranking old reviews without
	// reading their blobs again.
	if !existing["max_severity"] {
		if err := backfillMaxSeverity(ctx, tx); err != nil {
			return err
		}
	}
	// Versioned schema changes (the findings lifecycle tables) are applied after
	// the base schema so an upgrade records exactly which versions it carries.
	if err := applyMigrations(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit migration: %w", err)
	}
	committed = true
	return nil
}

// backfillMaxSeverity fills max_severity for rows written before the column
// existed. Rows without findings are skipped; the default already matches.
func backfillMaxSeverity(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx,
		`SELECT id, findings_json FROM reviews WHERE findings_json <> ''`)
	if err != nil {
		return fmt.Errorf("backfill severity: %w", err)
	}
	type pending struct {
		id       int64
		severity string
	}
	var updates []pending
	for rows.Next() {
		var id int64
		var raw string
		if err := rows.Scan(&id, &raw); err != nil {
			rows.Close()
			return fmt.Errorf("backfill severity: %w", err)
		}
		if sev := HighestSeverity(raw); sev != "" {
			updates = append(updates, pending{id: id, severity: sev})
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("backfill severity: %w", err)
	}
	rows.Close()

	for _, u := range updates {
		if _, err := tx.ExecContext(ctx,
			`UPDATE reviews SET max_severity = ? WHERE id = ?`, u.severity, u.id); err != nil {
			return fmt.Errorf("backfill severity for review %d: %w", u.id, err)
		}
	}
	return nil
}

// SetLogger replaces the structured logger used for operational warnings.
// It defaults to slog.Default() when Open is called. Passing nil restores the
// default so callers never have to nil-check the field.
func (s *Store) SetLogger(log *slog.Logger) {
	if log == nil {
		log = slog.Default()
	}
	s.log = log
}

// Close releases the database handle.
func (s *Store) Close() error { return s.db.Close() }

// Ping verifies the database is still usable (used by /readyz).
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

// SaveReview upserts the record for a commit.
func (s *Store) SaveReview(ctx context.Context, r *Review) error {
	if r.CreatedAt.IsZero() {
		r.CreatedAt = time.Now().UTC()
	}
	merged := 0
	if r.Merged {
		merged = 1
	}
	r.MaxSeverity = HighestSeverity(r.FindingsJSON)
	_, err := s.db.ExecContext(ctx, `
INSERT INTO reviews (repo, pr, title, url, head_sha, review_id, verdict, findings,
	findings_json, max_severity, model, duration_ms, files, additions, deletions, merged, state,
	machine_json, prompt_tokens, completion_tokens, context_files, context_chars, context_ms, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(repo, pr, head_sha) DO UPDATE SET
	title         = excluded.title,
	url           = excluded.url,
	review_id     = excluded.review_id,
	verdict       = excluded.verdict,
	findings      = excluded.findings,
	findings_json = excluded.findings_json,
	max_severity  = excluded.max_severity,
	model         = excluded.model,
	duration_ms   = excluded.duration_ms,
	files         = excluded.files,
	additions     = excluded.additions,
	deletions     = excluded.deletions,
	merged        = CASE WHEN excluded.merged = 1 THEN 1 ELSE reviews.merged END,
	state         = CASE WHEN reviews.state IN ('merged', 'closed') THEN reviews.state ELSE excluded.state END,
	machine_json      = excluded.machine_json,
	prompt_tokens     = excluded.prompt_tokens,
	completion_tokens = excluded.completion_tokens,
	context_files     = excluded.context_files,
	context_chars     = excluded.context_chars,
	context_ms        = excluded.context_ms,
	created_at    = excluded.created_at`,
		r.Repo, r.PR, r.Title, r.URL, r.HeadSHA, r.ReviewID, r.Verdict, r.Findings,
		r.FindingsJSON, r.MaxSeverity, r.Model, r.DurationMS, r.Files, r.Additions, r.Deletions,
		merged, r.State, r.MachineJSON, r.PromptTokens, r.CompletionTokens, r.ContextFiles, r.ContextChars,
		r.ContextMS, r.CreatedAt.Format(time.RFC3339))
	if err != nil {
		return fmt.Errorf("save review: %w", err)
	}
	// Return the row id so the caller can attach the durable lifecycle records
	// to this exact review instead of guessing from (repo, pr, head_sha).
	if err := s.db.QueryRowContext(ctx,
		`SELECT id FROM reviews WHERE repo = ? AND pr = ? AND head_sha = ?`,
		r.Repo, r.PR, r.HeadSHA).Scan(&r.ID); err != nil {
		return fmt.Errorf("save review: read id: %w", err)
	}
	return nil
}

// MarkMerged records that the reviewed commit was merged.
func (s *Store) MarkMerged(ctx context.Context, repo string, pr int, sha string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE reviews SET merged = 1, state = 'merged' WHERE repo = ? AND pr = ? AND head_sha = ?`,
		repo, pr, sha)
	if err != nil {
		return fmt.Errorf("mark merged: %w", err)
	}
	return nil
}

// SetPRState records the GitHub state of a pull request on every review row for
// it. "merged" and "closed" move the review out of the active review queue. An
// empty state is a no-op so a caller that has not yet learned the GitHub state
// cannot wipe a live "open"/"merged"/"closed" row.
func (s *Store) SetPRState(ctx context.Context, repo string, pr int, state string) error {
	state = strings.TrimSpace(state)
	if state == "" {
		return nil
	}
	switch state {
	case "open", "merged", "closed":
	default:
		return fmt.Errorf("invalid PR state %q", state)
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE reviews SET state = ? WHERE repo = ? AND pr = ?`, state, repo, pr)
	if err != nil {
		return fmt.Errorf("set PR state: %w", err)
	}
	return nil
}

// PRRef identifies a pull request that has been reviewed at least once.
type PRRef struct {
	Repo string `json:"repo"`
	PR   int    `json:"pr"`
}

// UnknownPRStates lists reviewed PRs whose state predates state tracking,
// newest first. The app reconciles them against GitHub after an upgrade.
func (s *Store) UnknownPRStates(ctx context.Context, limit int) ([]PRRef, error) {
	if limit <= 0 {
		limit = 200
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT repo, pr FROM reviews WHERE state = '' GROUP BY repo, pr ORDER BY MAX(id) DESC LIMIT ?`,
		limit)
	if err != nil {
		return nil, fmt.Errorf("unknown PR states: %w", err)
	}
	defer rows.Close()

	var out []PRRef
	for rows.Next() {
		var ref PRRef
		if err := rows.Scan(&ref.Repo, &ref.PR); err != nil {
			return nil, fmt.Errorf("unknown PR states: %w", err)
		}
		out = append(out, ref)
	}
	return out, rows.Err()
}

// IsReviewed reports whether this exact commit was already handled.
func (s *Store) IsReviewed(ctx context.Context, repo string, pr int, sha string) (bool, error) {
	var one int
	err := s.db.QueryRowContext(ctx,
		`SELECT 1 FROM reviews WHERE repo = ? AND pr = ? AND head_sha = ? LIMIT 1`,
		repo, pr, sha).Scan(&one)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("is reviewed: %w", err)
	}
	return true, nil
}

// reviewSummaryColumns is the dashboard list projection. It deliberately omits
// findings and findings_json: the blob can run to hundreds of KB per row, and a
// dashboard page reads up to 100 rows. max_severity carries the one value the
// list needs from the blob, so the query never touches it.
const reviewSummaryColumns = `id, repo, pr, title, url, head_sha, review_id, verdict, findings,
	max_severity, model, duration_ms, files, additions, deletions, merged, state, machine_json,
	prompt_tokens, completion_tokens, context_files, context_chars, context_ms, created_at`

// reviewColumns is the full projection, used by the single-review paths that
// need the stored findings.
const reviewColumns = `id, repo, pr, title, url, head_sha, review_id, verdict, findings,
	findings_json, max_severity, model, duration_ms, files, additions, deletions, merged, state, machine_json,
	prompt_tokens, completion_tokens, context_files, context_chars, context_ms, created_at`

type scanner interface {
	Scan(dest ...any) error
}

func scanReview(row scanner) (*Review, error) {
	var r Review
	var createdAt string
	var merged int
	if err := row.Scan(&r.ID, &r.Repo, &r.PR, &r.Title, &r.URL, &r.HeadSHA, &r.ReviewID,
		&r.Verdict, &r.Findings, &r.FindingsJSON, &r.MaxSeverity, &r.Model, &r.DurationMS,
		&r.Files, &r.Additions, &r.Deletions, &merged, &r.State, &r.MachineJSON,
		&r.PromptTokens, &r.CompletionTokens, &r.ContextFiles, &r.ContextChars,
		&r.ContextMS, &createdAt); err != nil {
		return nil, err
	}
	r.Merged = merged == 1
	r.CreatedAt, _ = time.Parse(time.RFC3339, createdAt)
	return &r, nil
}

// scanReviewSummary reads a reviewSummaryColumns row. FindingsJSON is left empty
// because the query does not read it; callers that need it must use ReviewByID
// or LatestReview.
func scanReviewSummary(row scanner) (*Review, error) {
	var r Review
	var createdAt string
	var merged int
	if err := row.Scan(&r.ID, &r.Repo, &r.PR, &r.Title, &r.URL, &r.HeadSHA, &r.ReviewID,
		&r.Verdict, &r.Findings, &r.MaxSeverity, &r.Model, &r.DurationMS,
		&r.Files, &r.Additions, &r.Deletions, &merged, &r.State, &r.MachineJSON,
		&r.PromptTokens, &r.CompletionTokens, &r.ContextFiles, &r.ContextChars,
		&r.ContextMS, &createdAt); err != nil {
		return nil, err
	}
	r.Merged = merged == 1
	r.CreatedAt, _ = time.Parse(time.RFC3339, createdAt)
	return &r, nil
}

// LatestReview returns the most recent record for a PR.
func (s *Store) LatestReview(ctx context.Context, repo string, pr int) (*Review, bool, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+reviewColumns+` FROM reviews WHERE repo = ? AND pr = ? ORDER BY id DESC LIMIT 1`,
		repo, pr)
	r, err := scanReview(row)
	if err == sql.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("latest review: %w", err)
	}
	return r, true, nil
}

// LatestReviewForHead returns the newest review that actually applies to
// headSHA. An exact head match always wins: it is the previous round of a
// forced recheck of the same commit. Otherwise a review is eligible only when
// isAncestor confirms its head is an ancestor of headSHA, so a force-push that
// rewrote history cannot make a review from the discarded branch the base for
// an incremental review or carry-forward step.
//
// headSHA empty preserves the legacy PR-only behaviour. A nil isAncestor means
// only an exact match is accepted; callers that cannot establish ancestry must
// fall back to a full review rather than trusting the newest row.
func (s *Store) LatestReviewForHead(ctx context.Context, repo string, pr int, headSHA string, isAncestor func(string) bool) (*Review, bool, error) {
	if strings.TrimSpace(headSHA) == "" {
		return s.LatestReview(ctx, repo, pr)
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+reviewColumns+` FROM reviews WHERE repo = ? AND pr = ? ORDER BY id DESC`, repo, pr)
	if err != nil {
		return nil, false, fmt.Errorf("latest review for head: %w", err)
	}
	defer rows.Close()

	var candidates []*Review
	for rows.Next() {
		r, err := scanReview(rows)
		if err != nil {
			return nil, false, fmt.Errorf("latest review for head: %w", err)
		}
		candidates = append(candidates, r)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("latest review for head: %w", err)
	}

	for _, r := range candidates {
		if r.HeadSHA == headSHA {
			return r, true, nil
		}
	}
	if isAncestor == nil {
		return nil, false, nil
	}
	for _, r := range candidates {
		if r.HeadSHA != "" && isAncestor(r.HeadSHA) {
			return r, true, nil
		}
	}
	return nil, false, nil
}

// ReviewByID loads one review, including its stored findings.
func (s *Store) ReviewByID(ctx context.Context, id int64) (*Review, bool, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+reviewColumns+` FROM reviews WHERE id = ?`, id)
	r, err := scanReview(row)
	if err == sql.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("review %d: %w", id, err)
	}
	return r, true, nil
}

// ReviewFilter narrows a review listing.
type ReviewFilter struct {
	Verdict string
	Query   string
	Sort    string
	Limit   int
	Offset  int
}

// ListReviews returns newest-first reviews and the total matching the filter.
// The rows carry summary columns only: FindingsJSON is always empty, so callers
// that need the stored findings must load the review by ID.
func (s *Store) ListReviews(ctx context.Context, f ReviewFilter) ([]Review, int, error) {
	where := []string{"1=1"}
	args := []any{}

	if v := strings.ToLower(strings.TrimSpace(f.Verdict)); v != "" && v != "all" {
		where = append(where, "verdict = ?")
		args = append(args, v)
	}
	if q := strings.TrimSpace(f.Query); q != "" {
		like := "%" + q + "%"
		where = append(where, "(repo LIKE ? OR title LIKE ? OR CAST(pr AS TEXT) LIKE ?)")
		args = append(args, like, like, like)
	}

	order := "id DESC"
	if strings.EqualFold(strings.TrimSpace(f.Sort), "repo") {
		order = "repo COLLATE NOCASE ASC, id DESC"
	}

	clause := strings.Join(where, " AND ")
	var total int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM reviews WHERE `+clause, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count reviews: %w", err)
	}

	limit := f.Limit
	if limit <= 0 {
		limit = 25
	}
	if limit > 100 {
		limit = 100
	}
	offset := f.Offset
	if offset < 0 {
		offset = 0
	}

	queryArgs := append(append([]any{}, args...), limit, offset)
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+reviewSummaryColumns+` FROM reviews WHERE `+clause+` ORDER BY `+order+` LIMIT ? OFFSET ?`,
		queryArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("list reviews: %w", err)
	}
	defer rows.Close()

	out := make([]Review, 0, limit)
	for rows.Next() {
		r, err := scanReviewSummary(rows)
		if err != nil {
			return nil, 0, fmt.Errorf("list reviews: %w", err)
		}
		out = append(out, *r)
	}
	return out, total, rows.Err()
}

// ReviewCounts groups matching reviews by verdict. The dashboard uses it for
// the Now/Next column totals without paging through the whole history.
func (s *Store) ReviewCounts(ctx context.Context, query string) (map[string]int, error) {
	where := "1=1"
	args := []any{}
	if q := strings.TrimSpace(query); q != "" {
		like := "%" + q + "%"
		where = "(repo LIKE ? OR title LIKE ? OR CAST(pr AS TEXT) LIKE ?)"
		args = append(args, like, like, like)
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT verdict, COUNT(*) FROM reviews WHERE `+where+` GROUP BY verdict`, args...)
	if err != nil {
		return nil, fmt.Errorf("count reviews by verdict: %w", err)
	}
	defer rows.Close()

	out := map[string]int{}
	for rows.Next() {
		var verdict string
		var count int
		if err := rows.Scan(&verdict, &count); err != nil {
			return nil, fmt.Errorf("count reviews by verdict: %w", err)
		}
		out[verdict] = count
	}
	return out, rows.Err()
}

// ActiveReviewCounts groups reviews that are still live by verdict. Merged and
// closed pull requests are excluded so Now/Next totals stay actionable, and so
// are "skipped" rows: a review that had nothing to look at is finished work,
// not an open item that would inflate the Now column forever.
func (s *Store) ActiveReviewCounts(ctx context.Context, query string) (map[string]int, error) {
	where := "state NOT IN ('merged', 'closed') AND verdict <> 'skipped'"
	args := []any{}
	if q := strings.TrimSpace(query); q != "" {
		like := "%" + q + "%"
		where += " AND (repo LIKE ? OR title LIKE ? OR CAST(pr AS TEXT) LIKE ?)"
		args = append(args, like, like, like)
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT verdict, COUNT(*) FROM reviews WHERE `+where+` GROUP BY verdict`, args...)
	if err != nil {
		return nil, fmt.Errorf("count active reviews by verdict: %w", err)
	}
	defer rows.Close()

	out := map[string]int{}
	for rows.Next() {
		var verdict string
		var count int
		if err := rows.Scan(&verdict, &count); err != nil {
			return nil, fmt.Errorf("count active reviews by verdict: %w", err)
		}
		out[verdict] = count
	}
	return out, rows.Err()
}

// ReviewStateCounts groups every matching review by PR state. The dashboard
// uses it to total the Done column independently of pagination.
func (s *Store) ReviewStateCounts(ctx context.Context, query string) (map[string]int, error) {
	where := "1=1"
	args := []any{}
	if q := strings.TrimSpace(query); q != "" {
		like := "%" + q + "%"
		where = "(repo LIKE ? OR title LIKE ? OR CAST(pr AS TEXT) LIKE ?)"
		args = append(args, like, like, like)
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT state, COUNT(*) FROM reviews WHERE `+where+` GROUP BY state`, args...)
	if err != nil {
		return nil, fmt.Errorf("count reviews by state: %w", err)
	}
	defer rows.Close()

	out := map[string]int{}
	for rows.Next() {
		var state string
		var count int
		if err := rows.Scan(&state, &count); err != nil {
			return nil, fmt.Errorf("count reviews by state: %w", err)
		}
		out[state] = count
	}
	return out, rows.Err()
}

// Totals are the headline counters on the dashboard.
type Totals struct {
	Reviews     int `json:"reviews"`
	Approve     int `json:"approve"`
	Changes     int `json:"changes"`
	Suggestions int `json:"suggestions"`
	Findings    int `json:"findings"`
	Repos       int `json:"repos"`
	Merged      int `json:"merged"`
	Files       int `json:"files"`
}

// Day is one point in the activity series.
type Day struct {
	Date     string `json:"date"`
	Reviews  int    `json:"reviews"`
	Findings int    `json:"findings"`
}

// Overview is everything the overview panel needs in one request.
type Overview struct {
	Totals Totals   `json:"totals"`
	Series []Day    `json:"series"`
	Recent []Review `json:"recent"`
}

// overviewSeriesQuery aggregates the dashboard activity series.
//
// The WHERE clause compares the bare created_at column (stored as sortable
// RFC3339 text) against the first day of the window. Wrapping the column in
// substr(created_at, 1, 10) -- as it previously did -- made idx_reviews_created
// unusable, so every overview refresh full-scanned the reviews table.
const overviewSeriesQuery = `
SELECT substr(created_at, 1, 10) AS day, COUNT(*), COALESCE(SUM(findings), 0)
FROM reviews WHERE created_at >= ?
GROUP BY day ORDER BY day`

// overviewTotalsTTL is how long the dashboard totals are reused. The totals
// query aggregates the whole reviews table with no predicate, so running it on
// every refresh is a full scan; a 30 second window keeps the dashboard live
// while making the scan cost independent of the refresh rate.
const overviewTotalsTTL = 30 * time.Second

// overviewTotals returns the dashboard totals, re-running the aggregate at most
// once per overviewTotalsTTL. The mutex is held across the query so concurrent
// refreshes share one scan instead of stampeding the database.
func (s *Store) overviewTotals(ctx context.Context) (Totals, error) {
	s.overviewMu.Lock()
	defer s.overviewMu.Unlock()
	if !s.overviewAt.IsZero() && time.Since(s.overviewAt) < overviewTotalsTTL {
		return s.overviewCached, nil
	}

	var t Totals
	s.overviewQueries.Add(1)
	err := s.db.QueryRowContext(ctx, `
SELECT COUNT(*),
	COALESCE(SUM(CASE WHEN verdict = 'approve' THEN 1 ELSE 0 END), 0),
	COALESCE(SUM(CASE WHEN verdict = 'changes' THEN 1 ELSE 0 END), 0),
	COALESCE(SUM(CASE WHEN verdict = 'suggestions' THEN 1 ELSE 0 END), 0),
	COALESCE(SUM(findings), 0),
	COUNT(DISTINCT repo),
	COALESCE(SUM(merged), 0),
	COALESCE(SUM(files), 0)
FROM reviews`).Scan(&t.Reviews, &t.Approve, &t.Changes, &t.Suggestions,
		&t.Findings, &t.Repos, &t.Merged, &t.Files)
	if err != nil {
		return Totals{}, fmt.Errorf("overview totals: %w", err)
	}
	s.overviewCached = t
	s.overviewAt = time.Now()
	return t, nil
}

// Overview aggregates totals, a daily series, and recent reviews.
func (s *Store) Overview(ctx context.Context, days int) (*Overview, error) {
	if days < 1 {
		days = 14
	}
	if days > 90 {
		days = 90
	}

	out := &Overview{Totals: Totals{}, Series: make([]Day, 0, days), Recent: []Review{}}

	totals, err := s.overviewTotals(ctx)
	if err != nil {
		return nil, err
	}
	out.Totals = totals

	start := time.Now().UTC().AddDate(0, 0, -(days - 1))
	startDay := start.Format("2006-01-02")
	rows, err := s.db.QueryContext(ctx, overviewSeriesQuery, startDay)
	if err != nil {
		return nil, fmt.Errorf("overview series: %w", err)
	}
	defer rows.Close()

	byDay := map[string]Day{}
	for rows.Next() {
		var d Day
		if err := rows.Scan(&d.Date, &d.Reviews, &d.Findings); err != nil {
			return nil, fmt.Errorf("overview series: %w", err)
		}
		byDay[d.Date] = d
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := 0; i < days; i++ {
		date := start.AddDate(0, 0, i).Format("2006-01-02")
		if d, ok := byDay[date]; ok {
			out.Series = append(out.Series, d)
			continue
		}
		out.Series = append(out.Series, Day{Date: date})
	}

	recent, _, err := s.ListReviews(ctx, ReviewFilter{Limit: 6})
	if err != nil {
		return nil, err
	}
	if recent != nil {
		out.Recent = recent
	}
	return out, nil
}

// RepoStat is the per-repository rollup.
type RepoStat struct {
	Repo         string    `json:"repo"`
	Reviews      int       `json:"reviews"`
	Findings     int       `json:"findings"`
	LastVerdict  string    `json:"last_verdict"`
	LastReviewAt time.Time `json:"last_review_at"`
}

// RepoStats returns repositories ordered by review volume.
func (s *Store) RepoStats(ctx context.Context) ([]RepoStat, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT repo, COUNT(*), COALESCE(SUM(findings), 0), MAX(created_at),
	(SELECT verdict FROM reviews r2 WHERE r2.repo = reviews.repo ORDER BY r2.id DESC LIMIT 1)
FROM reviews
GROUP BY repo
ORDER BY COUNT(*) DESC, repo ASC`)
	if err != nil {
		return nil, fmt.Errorf("repo stats: %w", err)
	}
	defer rows.Close()

	out := []RepoStat{}
	for rows.Next() {
		var r RepoStat
		var last string
		if err := rows.Scan(&r.Repo, &r.Reviews, &r.Findings, &last, &r.LastVerdict); err != nil {
			return nil, fmt.Errorf("repo stats: %w", err)
		}
		r.LastReviewAt, _ = time.Parse(time.RFC3339, last)
		out = append(out, r)
	}
	return out, rows.Err()
}

// ParseFindings decodes the stored findings payload.
func (r *Review) ParseFindings() []json.RawMessage {
	if strings.TrimSpace(r.FindingsJSON) == "" {
		return []json.RawMessage{}
	}
	var items []json.RawMessage
	if err := json.Unmarshal([]byte(r.FindingsJSON), &items); err != nil {
		return []json.RawMessage{}
	}
	return items
}

// ImportLegacy migrates the old .processed_prs.json format. Both shapes are
// accepted: {"repo":{"12":"sha"}} and {"repo":[12,13]}.
//
// Legacy rows are inserted with INSERT OR IGNORE so re-running `-migrate`
// preserves any review already recorded for the same (repo, pr, head_sha).
// Without this guard the legacy migration would overwrite real history with a
// placeholder "legacy" verdict every time the operator re-runs it.
func (s *Store) ImportLegacy(ctx context.Context, path string) (int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("read legacy state: %w", err)
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return 0, fmt.Errorf("parse legacy state: %w", err)
	}

	now := time.Now().UTC().Format(time.RFC3339)
	count := 0
	for repo, value := range raw {
		var byPR map[string]string
		if err := json.Unmarshal(value, &byPR); err == nil {
			for prStr, sha := range byPR {
				var pr int
				if _, err := fmt.Sscanf(prStr, "%d", &pr); err != nil {
					continue
				}
				n, err := s.legacyInsert(ctx, repo, pr, sha, now)
				if err != nil {
					return count, err
				}
				count += n
			}
			continue
		}

		var list []int
		if err := json.Unmarshal(value, &list); err == nil {
			for _, pr := range list {
				n, err := s.legacyInsert(ctx, repo, pr, "", now)
				if err != nil {
					return count, err
				}
				count += n
			}
		}
	}
	return count, nil
}

// legacyInsert writes one legacy review row, skipping it when a real review
// already exists for the (repo, pr, head_sha) tuple. It returns the number of
// rows actually inserted so the caller can report accurate progress.
func (s *Store) legacyInsert(ctx context.Context, repo string, pr int, headSHA, createdAt string) (int, error) {
	res, err := s.db.ExecContext(ctx, `
INSERT OR IGNORE INTO reviews (repo, pr, title, url, head_sha, review_id, verdict, findings,
	findings_json, model, duration_ms, files, additions, deletions, merged, state,
	prompt_tokens, completion_tokens, context_files, context_chars, context_ms, created_at)
VALUES (?, ?, '', '', ?, 0, 'legacy', 0, '', '', 0, 0, 0, 0, 0, '', 0, 0, 0, 0, 0, ?)`,
		repo, pr, headSHA, createdAt)
	if err != nil {
		return 0, fmt.Errorf("import legacy: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}
