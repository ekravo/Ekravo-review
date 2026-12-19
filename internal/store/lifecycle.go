package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ekravo/Ekravo-review/v2/internal/textutil"
)

// ErrInvalidFindingStatus is returned when FindingsByReview is asked to filter
// on a status that does not exist. Callers use errors.Is to tell a bad query
// parameter (400) from a store failure (500).
var ErrInvalidFindingStatus = errors.New("invalid finding status")

// Review-scoped finding lifecycle (R8a). The reviews table still carries the
// per-commit JSON blob for compatibility, but findings now live in their own
// table keyed by (repo, pr, fingerprint) and are linked to the review that
// first saw, last saw, or resolved them. Each finding is written in its own
// transaction so one rejected row cannot discard the rest of a round.

// Review event types. They are stable strings: the audit trail is consumed by
// the dashboard and by agents, so a rename would break readers.
const (
	EventReviewFindingCreated  = "finding_created"
	EventReviewFindingUpdated  = "finding_updated"
	EventReviewFindingResolved = "finding_resolved"
	EventReviewFindingWaived   = "finding_waived"
	EventReviewFindingReopened = "finding_reopened"
	// EventReviewSchemaRejected records that the model's reply failed runtime
	// schema validation and the review produced no findings. The payload carries
	// the violation list, so the audit trail explains an empty review without
	// anyone reading the bot's logs.
	EventReviewSchemaRejected = "schema_rejected"
)

// ReviewEvent is one row of a review's audit trail.
type ReviewEvent struct {
	ID        int64           `json:"id"`
	ReviewID  int64           `json:"review_id"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
	CreatedAt time.Time       `json:"created_at"`
}

// Waiver is a maintainer's acceptance of one fingerprint. An empty ExpiresAt
// means the waiver never expires.
type Waiver struct {
	Fingerprint string     `json:"fingerprint"`
	Reason      string     `json:"reason,omitempty"`
	CreatedBy   string     `json:"created_by,omitempty"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
}

// active reports whether the waiver still applies at now.
func (w Waiver) active(now time.Time) bool {
	return w.ExpiresAt == nil || now.Before(*w.ExpiresAt)
}

// findingReviewClause selects the lifecycle rows a review touched: the round
// that first reported the finding, the round that last reported it, or the
// round that resolved it.
const findingReviewClause = `(first_seen_review_id = ? OR last_seen_review_id = ? OR resolved_review_id = ?)`

// SaveReviewFindings persists one review round independently of the review row.
// Every finding is upserted in its own transaction and gets a review event, so
// a rejected row is reported but the rest of the round is kept. Re-running the
// same review is idempotent: a finding already stamped with reviewID is left
// untouched, and a round that already resolved a finding does not resolve it
// again.
//
// A fingerprint absent from this round is resolved only when reviewID is the
// newest review for the pull request. That keeps a retry of an old, superseded
// review from rewriting the lifecycle of a newer one.
func (s *Store) SaveReviewFindings(ctx context.Context, reviewID int64, repo string, pr int, headSHA string, updates []FindingUpdate) (*RoundResult, error) {
	if reviewID <= 0 {
		return nil, errors.New("save review findings: review id must be positive")
	}
	repo = strings.TrimSpace(repo)
	if repo == "" {
		return nil, errors.New("save review findings: repository is empty")
	}
	if pr <= 0 {
		return nil, errors.New("save review findings: pull request number must be positive")
	}
	now := time.Now().UTC()

	out := &RoundResult{Findings: make([]FindingState, 0, len(updates)), Resolved: []FindingState{}}
	seen := make(map[string]bool, len(updates))
	var firstErr error

	for _, u := range updates {
		fp := strings.TrimSpace(u.Fingerprint)
		if fp == "" || seen[fp] {
			continue
		}
		seen[fp] = true

		state, created, err := s.recordOneFinding(ctx, reviewID, repo, pr, headSHA, u, now)
		if err != nil {
			// One unusable finding must not discard the others. Keep the first
			// error so the caller can surface a partial failure.
			if firstErr == nil {
				firstErr = err
			}
			s.log.Warn("could not persist finding; keeping the rest of the round",
				"repo", repo, "pr", pr, "review", reviewID, "fingerprint", fp, "err", err)
			continue
		}
		if state != nil {
			out.Findings = append(out.Findings, *state)
			_ = created
		}
	}

	resolved, err := s.resolveDisappeared(ctx, reviewID, repo, pr, headSHA, seen, now)
	if err != nil {
		if firstErr == nil {
			firstErr = err
		}
	} else {
		out.Resolved = append(out.Resolved, resolved...)
	}
	return out, firstErr
}

// sameFinding reports whether an observed finding carries the same content as
// the stored row, which is what makes a retry idempotent.
func sameFinding(st FindingState, u FindingUpdate) bool {
	return strings.TrimSpace(st.Path) == strings.TrimSpace(u.File) &&
		st.Line == u.Line &&
		st.Severity == string(u.Severity) &&
		st.Category == strings.TrimSpace(u.Category) &&
		st.Title == strings.TrimSpace(u.Title) &&
		st.Body == u.Body &&
		st.Evidence == u.Evidence
}

// recordOneFinding writes a single finding in its own transaction and appends
// its review event. It returns nil when the finding was already recorded for
// this review, which is what makes a retry idempotent.
func (s *Store) recordOneFinding(ctx context.Context, reviewID int64, repo string, pr int, headSHA string, u FindingUpdate, now time.Time) (*FindingState, bool, error) {
	fp := strings.TrimSpace(u.Fingerprint)
	existing, err := s.findingByFingerprint(ctx, repo, pr, fp)
	if err != nil {
		return nil, false, err
	}
	if existing != nil && existing.LastSeenReviewID == reviewID && sameFinding(*existing, u) {
		// A retry of the same review with the same content is a no-op. A forced
		// recheck of the same commit can legitimately produce a different
		// finding, and that is a new round, not a retry.
		return nil, false, nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, fmt.Errorf("record finding %s: %w", fp, err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	w, err := upsertFinding(ctx, tx, repo, pr, headSHA, reviewID, u, now)
	if err != nil {
		return nil, false, err
	}

	kind := EventOpened
	if w.Previous == FindingResolved {
		kind = EventReopened
	} else if !w.Created {
		kind = EventCarried
	}
	if err := insertFindingEvent(ctx, tx, w.State, kind, "", "", headSHA, now); err != nil {
		return nil, false, err
	}

	eventType := EventReviewFindingUpdated
	if w.Created {
		eventType = EventReviewFindingCreated
	}
	payload := map[string]any{
		"fingerprint":     w.State.Fingerprint,
		"path":            w.State.Path,
		"line":            w.State.Line,
		"severity":        w.State.Severity,
		"category":        w.State.Category,
		"title":           w.State.Title,
		"status":          string(w.State.Status),
		"first_seen":      w.State.FirstSeenReviewID,
		"last_seen":       w.State.LastSeenReviewID,
		"previous_status": string(w.Previous),
	}
	if err := insertReviewEvent(ctx, tx, reviewID, eventType, payload, now); err != nil {
		return nil, false, err
	}

	if err := tx.Commit(); err != nil {
		return nil, false, fmt.Errorf("record finding %s: %w", fp, err)
	}
	committed = true
	return &w.State, w.Created, nil
}

// resolveDisappeared resolves open findings the current round no longer
// reports. It only acts when reviewID is the newest review for the pull request;
// a superseded round must not rewrite a newer round's lifecycle. Any open
// finding last seen before reviewID and absent from this round is resolved.
//
// The comparison is `LastSeenReviewID < reviewID` rather than equality with the
// immediately preceding review id on purpose: a review row can exist without
// recording findings (a schema rejection saves an "error" row, an empty diff a
// "skipped" one). Requiring equality would leave every finding last seen before
// such a row open forever.
func (s *Store) resolveDisappeared(ctx context.Context, reviewID int64, repo string, pr int, headSHA string, seen map[string]bool, now time.Time) ([]FindingState, error) {
	latest, err := s.reviewID(ctx, `SELECT COALESCE(MAX(id), 0) FROM reviews WHERE repo = ? AND pr = ?`, repo, pr)
	if err != nil {
		return nil, err
	}
	if latest != reviewID {
		// A superseded review must not rewrite a newer round's lifecycle.
		return nil, nil
	}

	open, err := s.openFindings(ctx, repo, pr)
	if err != nil {
		return nil, err
	}
	var resolved []FindingState
	for _, st := range open {
		if seen[st.Fingerprint] || st.LastSeenReviewID >= reviewID {
			// Seen by this round, or stamped by this round or a newer one.
			continue
		}
		done, err := s.resolveOne(ctx, st, reviewID, headSHA, now)
		if err != nil {
			s.log.Warn("could not resolve finding; keeping the rest",
				"repo", repo, "pr", pr, "review", reviewID, "fingerprint", st.Fingerprint, "err", err)
			continue
		}
		resolved = append(resolved, done)
	}
	return resolved, nil
}

// resolveOne resolves a single finding in its own transaction.
func (s *Store) resolveOne(ctx context.Context, st FindingState, reviewID int64, headSHA string, now time.Time) (FindingState, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return FindingState{}, fmt.Errorf("resolve finding %d: %w", st.ID, err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	res, err := tx.ExecContext(ctx,
		`UPDATE findings SET status = ?, resolved_review_id = ?, updated_at = ? WHERE id = ? AND status = ?`,
		string(FindingResolved), reviewID, now.Format(time.RFC3339), st.ID, string(FindingOpen))
	if err != nil {
		return FindingState{}, fmt.Errorf("resolve finding %d: %w", st.ID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		// Another writer already changed it; treat as a no-op.
		_ = tx.Rollback()
		return FindingState{}, nil
	}

	st.Status = FindingResolved
	st.ResolvedReviewID = reviewID
	st.UpdatedAt = now
	if err := insertFindingEvent(ctx, tx, st, EventResolved, "", "", headSHA, now); err != nil {
		return FindingState{}, err
	}
	payload := map[string]any{
		"fingerprint": st.Fingerprint,
		"path":        st.Path,
		"line":        st.Line,
		"status":      string(FindingResolved),
		"resolved":    reviewID,
	}
	if err := insertReviewEvent(ctx, tx, reviewID, EventReviewFindingResolved, payload, now); err != nil {
		return FindingState{}, err
	}
	if err := tx.Commit(); err != nil {
		return FindingState{}, fmt.Errorf("resolve finding %d: %w", st.ID, err)
	}
	committed = true
	return st, nil
}

// execContexter is the subset of *sql.DB and *sql.Tx an audit insert needs, so
// one INSERT serves both a transaction and a standalone write.
type execContexter interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// RecordReviewEvent appends one review-scoped audit row outside any lifecycle
// transaction. Callers use it for events that are not tied to a finding state
// change, such as a schema rejection that produced no findings at all.
func (s *Store) RecordReviewEvent(ctx context.Context, reviewID int64, eventType string, payload map[string]any) error {
	if reviewID <= 0 {
		return fmt.Errorf("record review event %s: review id is required", eventType)
	}
	if payload == nil {
		payload = map[string]any{}
	}
	return insertReviewEvent(ctx, s.db, reviewID, eventType, payload, time.Now().UTC())
}

// insertReviewEvent appends one review-scoped audit row.
func insertReviewEvent(ctx context.Context, exec execContexter, reviewID int64, eventType string, payload map[string]any, now time.Time) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal review event %s: %w", eventType, err)
	}
	if _, err := exec.ExecContext(ctx, `
INSERT INTO review_events (review_id, type, payload, created_at) VALUES (?, ?, ?, ?)`,
		reviewID, eventType, string(raw), now.Format(time.RFC3339)); err != nil {
		return fmt.Errorf("record review event %s: %w", eventType, err)
	}
	return nil
}

// reviewID runs a scalar id query, returning 0 when there is no row.
func (s *Store) reviewID(ctx context.Context, query string, args ...any) (int64, error) {
	var id int64
	if err := s.db.QueryRowContext(ctx, query, args...).Scan(&id); err != nil {
		return 0, fmt.Errorf("resolve review id: %w", err)
	}
	return id, nil
}

// findingByFingerprint loads one lifecycle row by its natural key.
func (s *Store) findingByFingerprint(ctx context.Context, repo string, pr int, fingerprint string) (*FindingState, error) {
	row := s.db.QueryRowContext(ctx,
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

// openFindings lists the open lifecycle rows of a pull request.
func (s *Store) openFindings(ctx context.Context, repo string, pr int) ([]FindingState, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+findingColumns+` FROM findings WHERE repo = ? AND pr = ? AND status = ? ORDER BY id`,
		repo, pr, string(FindingOpen))
	if err != nil {
		return nil, fmt.Errorf("list open findings: %w", err)
	}
	defer rows.Close()

	out := []FindingState{}
	for rows.Next() {
		st, err := scanFinding(rows)
		if err != nil {
			return nil, fmt.Errorf("list open findings: %w", err)
		}
		out = append(out, *st)
	}
	return out, rows.Err()
}

// FindingsByReview returns the lifecycle rows a review touched, optionally
// filtered by status (open, resolved, or waived). An unknown status is an
// error so a typo cannot silently return everything.
func (s *Store) FindingsByReview(ctx context.Context, reviewID int64, status string) ([]FindingState, error) {
	status = strings.ToLower(strings.TrimSpace(status))
	switch status {
	case "", string(FindingOpen), string(FindingResolved), string(FindingWaived):
	default:
		return nil, fmt.Errorf("%w %q", ErrInvalidFindingStatus, status)
	}

	query := `SELECT ` + findingColumns + ` FROM findings WHERE ` + findingReviewClause
	args := []any{reviewID, reviewID, reviewID}
	if status != "" {
		query += ` AND status = ?`
		args = append(args, status)
	}
	query += ` ORDER BY id`

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list review findings: %w", err)
	}
	defer rows.Close()

	out := []FindingState{}
	for rows.Next() {
		st, err := scanFinding(rows)
		if err != nil {
			return nil, fmt.Errorf("list review findings: %w", err)
		}
		out = append(out, *st)
	}
	return out, rows.Err()
}

// FindingCountsByReview groups the rows a review touched by status. The review
// detail exposes it so a caller can see the lifecycle without listing rows.
func (s *Store) FindingCountsByReview(ctx context.Context, reviewID int64) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT status, COUNT(*) FROM findings WHERE `+findingReviewClause+` GROUP BY status`,
		reviewID, reviewID, reviewID)
	if err != nil {
		return nil, fmt.Errorf("count review findings: %w", err)
	}
	defer rows.Close()

	out := map[string]int{string(FindingOpen): 0, string(FindingResolved): 0, string(FindingWaived): 0}
	for rows.Next() {
		var status string
		var count int
		if err := rows.Scan(&status, &count); err != nil {
			return nil, fmt.Errorf("count review findings: %w", err)
		}
		out[status] = count
	}
	return out, rows.Err()
}

// ReviewEvents returns a review's audit trail, newest first.
func (s *Store) ReviewEvents(ctx context.Context, reviewID int64, limit int) ([]ReviewEvent, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT id, review_id, type, payload, created_at
FROM review_events WHERE review_id = ? ORDER BY id DESC LIMIT ?`, reviewID, limit)
	if err != nil {
		return nil, fmt.Errorf("list review events: %w", err)
	}
	defer rows.Close()

	out := []ReviewEvent{}
	for rows.Next() {
		var e ReviewEvent
		var payload, createdAt string
		if err := rows.Scan(&e.ID, &e.ReviewID, &e.Type, &payload, &createdAt); err != nil {
			return nil, fmt.Errorf("list review events: %w", err)
		}
		e.Payload = json.RawMessage(payload)
		e.CreatedAt, _ = time.Parse(time.RFC3339, createdAt)
		out = append(out, e)
	}
	return out, rows.Err()
}

// CreateWaiver persists a waiver and marks every open lifecycle row with that
// fingerprint as waived, recording the transition in both audit trails. The
// waiver is keyed by fingerprint alone so a decision follows the defect across
// pull requests and rounds.
func (s *Store) CreateWaiver(ctx context.Context, w Waiver) (Waiver, error) {
	w.Fingerprint = strings.TrimSpace(w.Fingerprint)
	if w.Fingerprint == "" {
		return Waiver{}, errors.New("create waiver: fingerprint is empty")
	}
	if len(w.Fingerprint) > 256 {
		return Waiver{}, errors.New("create waiver: fingerprint is too long")
	}
	w.Reason = strings.Join(strings.Fields(w.Reason), " ")
	if len(w.Reason) > 500 {
		w.Reason = textutil.TruncateBytes(w.Reason, 500)
	}
	w.CreatedBy = strings.TrimSpace(w.CreatedBy)
	if w.CreatedBy == "" {
		w.CreatedBy = "unknown"
	}
	now := time.Now().UTC()
	w.CreatedAt = now
	expires := ""
	if w.ExpiresAt != nil {
		expires = w.ExpiresAt.UTC().Format(time.RFC3339)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Waiver{}, fmt.Errorf("create waiver: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	if _, err := tx.ExecContext(ctx, `
INSERT INTO waivers (fingerprint, reason, created_by, expires_at, created_at)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT(fingerprint) DO UPDATE SET
	reason     = excluded.reason,
	created_by = excluded.created_by,
	expires_at = excluded.expires_at,
	created_at = excluded.created_at`,
		w.Fingerprint, w.Reason, w.CreatedBy, expires, now.Format(time.RFC3339)); err != nil {
		return Waiver{}, fmt.Errorf("create waiver %s: %w", w.Fingerprint, err)
	}

	affected, err := findingsByFingerprint(ctx, tx, w.Fingerprint)
	if err != nil {
		return Waiver{}, err
	}
	for _, st := range affected {
		if st.Status == FindingResolved {
			continue
		}
		if !w.active(now) {
			// An already-expired waiver must not accept anything. If the row
			// was waived by an earlier version of this waiver, reopen it.
			if st.Status != FindingWaived {
				continue
			}
			if _, err := tx.ExecContext(ctx, `
UPDATE findings SET status = ?, waived_by = '', waived_at = '', waiver_reason = '', updated_at = ?
WHERE id = ?`, string(FindingOpen), now.Format(time.RFC3339), st.ID); err != nil {
				return Waiver{}, fmt.Errorf("reopen finding %s: %w", st.Fingerprint, err)
			}
			st.Status = FindingOpen
			st.WaivedBy = ""
			st.WaivedAt = time.Time{}
			st.WaiverReason = ""
			st.UpdatedAt = now
			if err := insertFindingEvent(ctx, tx, st, EventReopened, w.CreatedBy, "waiver expired", st.LastSeenSHA, now); err != nil {
				return Waiver{}, err
			}
			if st.LastSeenReviewID > 0 {
				payload := map[string]any{
					"fingerprint": st.Fingerprint,
					"path":        st.Path,
					"line":        st.Line,
					"status":      string(FindingOpen),
					"created_by":  w.CreatedBy,
					"reason":      "waiver expired",
				}
				if err := insertReviewEvent(ctx, tx, st.LastSeenReviewID, EventReviewFindingReopened, payload, now); err != nil {
					return Waiver{}, err
				}
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, `
UPDATE findings SET status = ?, waived_by = ?, waived_at = ?, waiver_reason = ?, updated_at = ?
WHERE id = ?`,
			string(FindingWaived), w.CreatedBy, now.Format(time.RFC3339), w.Reason,
			now.Format(time.RFC3339), st.ID); err != nil {
			return Waiver{}, fmt.Errorf("mark finding %s waived: %w", st.Fingerprint, err)
		}
		st.Status = FindingWaived
		st.WaivedBy = w.CreatedBy
		st.WaivedAt = now
		st.WaiverReason = w.Reason
		st.UpdatedAt = now
		if err := insertFindingEvent(ctx, tx, st, EventWaived, w.CreatedBy, w.Reason, st.LastSeenSHA, now); err != nil {
			return Waiver{}, err
		}
		if st.LastSeenReviewID > 0 {
			payload := map[string]any{
				"fingerprint": st.Fingerprint,
				"path":        st.Path,
				"line":        st.Line,
				"status":      string(FindingWaived),
				"created_by":  w.CreatedBy,
				"reason":      w.Reason,
			}
			if err := insertReviewEvent(ctx, tx, st.LastSeenReviewID, EventReviewFindingWaived, payload, now); err != nil {
				return Waiver{}, err
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return Waiver{}, fmt.Errorf("create waiver: %w", err)
	}
	committed = true
	return w, nil
}

// DeleteWaiver removes a waiver and reopens every finding it was the only
// acceptance for, so the defect blocks again immediately.
func (s *Store) DeleteWaiver(ctx context.Context, fingerprint string) (bool, error) {
	fingerprint = strings.TrimSpace(fingerprint)
	if fingerprint == "" {
		return false, errors.New("delete waiver: fingerprint is empty")
	}
	now := time.Now().UTC()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("delete waiver: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	res, err := tx.ExecContext(ctx, `DELETE FROM waivers WHERE fingerprint = ?`, fingerprint)
	if err != nil {
		return false, fmt.Errorf("delete waiver %s: %w", fingerprint, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		_ = tx.Rollback()
		return false, nil
	}

	affected, err := findingsByFingerprint(ctx, tx, fingerprint)
	if err != nil {
		return false, err
	}
	for _, st := range affected {
		if st.Status != FindingWaived {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
UPDATE findings SET status = ?, waived_by = '', waived_at = '', waiver_reason = '', updated_at = ?
WHERE id = ?`,
			string(FindingOpen), now.Format(time.RFC3339), st.ID); err != nil {
			return false, fmt.Errorf("reopen finding %s: %w", st.Fingerprint, err)
		}
		st.Status = FindingOpen
		st.WaivedBy = ""
		st.WaivedAt = time.Time{}
		st.WaiverReason = ""
		st.UpdatedAt = now
		if err := insertFindingEvent(ctx, tx, st, EventReopened, "dashboard", "waiver removed", st.LastSeenSHA, now); err != nil {
			return false, err
		}
		if st.LastSeenReviewID > 0 {
			payload := map[string]any{
				"fingerprint": st.Fingerprint,
				"path":        st.Path,
				"line":        st.Line,
				"status":      string(FindingOpen),
			}
			if err := insertReviewEvent(ctx, tx, st.LastSeenReviewID, EventReviewFindingReopened, payload, now); err != nil {
				return false, err
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("delete waiver: %w", err)
	}
	committed = true
	return true, nil
}

// findingsByFingerprint lists every lifecycle row carrying a fingerprint.
func findingsByFingerprint(ctx context.Context, tx *sql.Tx, fingerprint string) ([]FindingState, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT `+findingColumns+` FROM findings WHERE fingerprint = ? ORDER BY id`, fingerprint)
	if err != nil {
		return nil, fmt.Errorf("list findings by fingerprint: %w", err)
	}
	defer rows.Close()

	out := []FindingState{}
	for rows.Next() {
		st, err := scanFinding(rows)
		if err != nil {
			return nil, fmt.Errorf("list findings by fingerprint: %w", err)
		}
		out = append(out, *st)
	}
	return out, rows.Err()
}

// ActiveWaiverFingerprints maps every unexpired waiver to the login that
// created it. Expired waivers are ignored, so a caller never has to check the
// clock itself.
func (s *Store) ActiveWaiverFingerprints(ctx context.Context) (map[string]string, error) {
	rows, err := loadWaivers(ctx, s.db)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	out := make(map[string]string, len(rows))
	for fp, w := range rows {
		if w.active(now) {
			out[fp] = w.CreatedBy
		}
	}
	return out, nil
}

// Waivers lists every stored waiver, newest first. Expired rows are included
// so an operator can see and delete them.
func (s *Store) Waivers(ctx context.Context) ([]Waiver, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT fingerprint, reason, created_by, expires_at, created_at
FROM waivers ORDER BY created_at DESC, fingerprint ASC`)
	if err != nil {
		return nil, fmt.Errorf("list waivers: %w", err)
	}
	defer rows.Close()

	out := []Waiver{}
	for rows.Next() {
		var w Waiver
		var expires, createdAt string
		if err := rows.Scan(&w.Fingerprint, &w.Reason, &w.CreatedBy, &expires, &createdAt); err != nil {
			return nil, fmt.Errorf("list waivers: %w", err)
		}
		if expires != "" {
			if t, err := time.Parse(time.RFC3339, expires); err == nil {
				w.ExpiresAt = &t
			}
		}
		w.CreatedAt, _ = time.Parse(time.RFC3339, createdAt)
		out = append(out, w)
	}
	return out, rows.Err()
}
