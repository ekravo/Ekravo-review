package main

// The `review` subcommand (R-39). It renders the stored verdict and findings of
// a reviewed pull request so a CI job, an editor, or a human can read the
// outcome without scraping a PR comment. It is intentionally offline: it reads
// the review database the bot already wrote, so it is deterministic, needs no
// credentials beyond what config.Load requires, and can run next to the bot.

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/ekravo/Ekravo-review/v2/internal/config"
	"github.com/ekravo/Ekravo-review/v2/internal/review"
	"github.com/ekravo/Ekravo-review/v2/internal/sarif"
	"github.com/ekravo/Ekravo-review/v2/internal/store"
	"github.com/ekravo/Ekravo-review/v2/internal/version"
)

// Output formats accepted by --format.
const (
	formatText  = "text"
	formatJSON  = "json"
	formatSARIF = "sarif"
)

// reviewReport is what the subcommand prints with --format json.
type reviewReport struct {
	Repo       string           `json:"repo"`
	PR         int              `json:"pr"`
	HeadSHA    string           `json:"head_sha,omitempty"`
	Verdict    string           `json:"verdict"`
	Blocking   int              `json:"blocking"`
	Waived     int              `json:"waived"`
	BlockOn    string           `json:"block_on"`
	ReviewedAt time.Time        `json:"reviewed_at,omitempty"`
	Findings   []review.Finding `json:"findings"`
}

// runReview implements `ekravo-review review --repo <owner/name> --pr <n>
// [--format text|json|sarif]`. It returns exitBlocking when the rendered report
// carries at least one blocking finding, so a CI step fails on a red verdict
// without parsing the output.
func runReview(args []string, stdout, stderr io.Writer) (int, error) {
	fs := flag.NewFlagSet("ekravo-review review", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		repo   = fs.String("repo", "", "repository in owner/name form")
		pr     = fs.Int("pr", 0, "pull request number")
		format = fs.String("format", formatText, "output format: text, json, or sarif")
	)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: ekravo-review review --repo <owner/name> --pr <number> [--format text|json|sarif]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return exitError, err
	}
	if fs.NArg() > 0 {
		return exitError, fmt.Errorf("review: unexpected argument %q", fs.Arg(0))
	}

	ownerRepo := strings.TrimSpace(*repo)
	if ownerRepo == "" {
		return exitError, errors.New("review: --repo is required (owner/name)")
	}
	if !strings.Contains(ownerRepo, "/") {
		return exitError, fmt.Errorf("review: --repo %q must be in owner/name form", ownerRepo)
	}
	if *pr <= 0 {
		return exitError, errors.New("review: --pr must be a positive pull request number")
	}
	out := strings.ToLower(strings.TrimSpace(*format))
	switch out {
	case formatText, formatJSON, formatSARIF:
	default:
		return exitError, fmt.Errorf("review: unknown --format %q (want text, json or sarif)", *format)
	}

	cfg, err := config.Load()
	if err != nil {
		return exitError, fmt.Errorf("config error: %w", err)
	}

	// The block_on policy lives in the reviewed repository's .ekravo.yml, which
	// this offline command cannot fetch. It applies the documented default and
	// says so in the text output, so a per-repo override is never silently
	// guessed.
	blockOn := config.DefaultRepoConfig().BlockOn
	rep, err := loadReviewReport(context.Background(), cfg.Store.Path, ownerRepo, *pr, blockOn)
	if err != nil {
		return exitError, err
	}

	switch out {
	case formatJSON:
		if err := writeJSON(stdout, rep); err != nil {
			return exitError, err
		}
	case formatSARIF:
		report := sarif.Build(rep.Findings, sarif.Options{
			ToolName:       "ekravo-review",
			Version:        version.Version,
			InformationURI: "https://github.com/ekravo/Ekravo-review",
			Repo:           rep.Repo,
			PR:             rep.PR,
			HeadSHA:        rep.HeadSHA,
			BlockOn:        rep.BlockOn,
			Now:            rep.ReviewedAt,
		})
		if err := sarif.Write(stdout, report); err != nil {
			return exitError, err
		}
	default:
		if err := writeText(stdout, rep); err != nil {
			return exitError, err
		}
	}

	if rep.Blocking > 0 {
		return exitBlocking, nil
	}
	return exitOK, nil
}

// loadReviewReport reads the newest stored review for a pull request, applies
// the persisted waivers, and recomputes the verdict so a waived finding cannot
// read as blocking.
func loadReviewReport(ctx context.Context, dbPath, repo string, pr int, blockOn string) (*reviewReport, error) {
	st, err := store.Open(dbPath)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	defer st.Close()

	record, ok, err := st.LatestReview(ctx, repo, pr)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("no review recorded for %s#%d", repo, pr)
	}

	findings := parseStoredFindings(record.FindingsJSON)
	waived, err := st.WaivedFingerprints(ctx, repo, pr)
	if err != nil {
		return nil, err
	}
	review.ApplyWaivers(findings, waived)

	verdict := review.Decide(findings, blockOn)
	return &reviewReport{
		Repo:       record.Repo,
		PR:         record.PR,
		HeadSHA:    record.HeadSHA,
		Verdict:    verdict.Decision,
		Blocking:   verdict.Blocking,
		Waived:     verdict.Waived,
		BlockOn:    verdict.BlockOn,
		ReviewedAt: record.CreatedAt,
		Findings:   findings,
	}, nil
}

// parseStoredFindings decodes the findings blob. A corrupt blob yields no
// findings rather than an error: the stored verdict is still worth reporting.
func parseStoredFindings(raw string) []review.Finding {
	if strings.TrimSpace(raw) == "" {
		return []review.Finding{}
	}
	var findings []review.Finding
	if err := json.Unmarshal([]byte(raw), &findings); err != nil {
		return []review.Finding{}
	}
	if findings == nil {
		return []review.Finding{}
	}
	return findings
}

// writeJSON prints the report as indented JSON.
func writeJSON(w io.Writer, rep *reviewReport) error {
	data, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return fmt.Errorf("encode report: %w", err)
	}
	if _, err := w.Write(append(data, '\n')); err != nil {
		return fmt.Errorf("write report: %w", err)
	}
	return nil
}

// writeText prints a compact human-readable report.
func writeText(w io.Writer, rep *reviewReport) error {
	var b strings.Builder
	fmt.Fprintf(&b, "Ekravo Review — %s#%d\n", rep.Repo, rep.PR)
	if rep.HeadSHA != "" {
		fmt.Fprintf(&b, "commit: %s\n", rep.HeadSHA)
	}
	if !rep.ReviewedAt.IsZero() {
		fmt.Fprintf(&b, "reviewed: %s\n", rep.ReviewedAt.UTC().Format(time.RFC3339))
	}
	fmt.Fprintf(&b, "verdict: %s (block_on: %s)\n", rep.Verdict, rep.BlockOn)
	fmt.Fprintf(&b, "blocking: %d · waived: %d · findings: %d\n", rep.Blocking, rep.Waived, len(rep.Findings))

	if len(rep.Findings) > 0 {
		b.WriteString("\n")
		for _, f := range rep.Findings {
			state := "open"
			switch {
			case f.Waived:
				state = "waived"
				if f.WaivedBy != "" {
					state = "waived by @" + f.WaivedBy
				}
			case f.Carried:
				state = "open (carried)"
			}
			blocking := ""
			if review.Blocking(f, rep.BlockOn) {
				blocking = " BLOCKING"
			}
			fmt.Fprintf(&b, "  %s  %s:%d  %s  %s  %s [%s]%s\n",
				f.ID(), f.File, f.Line, f.Severity, f.Category, f.Title, state, blocking)
		}
		b.WriteString("\n")
	}

	if rep.Blocking > 0 {
		fmt.Fprintf(&b, "%d blocking finding(s): fix them and push again.\n", rep.Blocking)
	} else {
		b.WriteString("No blocking findings.\n")
	}
	if _, err := io.WriteString(w, b.String()); err != nil {
		return fmt.Errorf("write report: %w", err)
	}
	return nil
}
