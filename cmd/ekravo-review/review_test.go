package main

// Tests for the `review` subcommand (R-39). They seed a real SQLite review
// record, then drive execute so the exit code a CI gate keys on is covered.

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ekravo/Ekravo-review/v2/internal/review"
	"github.com/ekravo/Ekravo-review/v2/internal/sarif"
	"github.com/ekravo/Ekravo-review/v2/internal/store"
)

// seedReviewDB writes one review row whose findings blob holds the given
// findings, and returns the database path.
func seedReviewDB(t *testing.T, findings []review.Finding) string {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "review.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	raw, err := json.Marshal(findings)
	if err != nil {
		t.Fatalf("encode findings: %v", err)
	}
	if err := st.SaveReview(t.Context(), &store.Review{
		Repo: "o/r", PR: 7, Title: "Add helper", URL: "https://github.com/o/r/pull/7",
		HeadSHA: "sha1", ReviewID: 900, State: "open", Verdict: "changes",
		Findings: len(findings), FindingsJSON: string(raw), Model: "stub-model",
	}); err != nil {
		t.Fatalf("SaveReview: %v", err)
	}
	return dbPath
}

func blockingFinding() review.Finding {
	return review.Finding{
		File: "app/main.go", Line: 12, Severity: review.High, Category: "bug",
		Confidence: 0.9, Title: "Nil dereference", Detail: "Callers pass nil.",
		Fix: "Guard it.",
	}
}

// TestExecuteReviewExitsNonZeroOnBlockingFindings is the gate contract: text,
// json and sarif all report the blocking finding, and every format exits 2.
func TestExecuteReviewExitsNonZeroOnBlockingFindings(t *testing.T) {
	dbPath := seedReviewDB(t, []review.Finding{blockingFinding()})

	for _, tc := range []struct {
		format string
		want   string
	}{
		{"text", "BLOCKING"},
		{"json", `"blocking": 1`},
		{"sarif", `"ruleId": "ekravo/bug"`},
	} {
		t.Run(tc.format, func(t *testing.T) {
			setValidEnv(t, dbPath, "")
			var stdout, stderr bytes.Buffer
			code, err := execute([]string{"review", "--repo", "o/r", "--pr", "7", "--format", tc.format}, &stdout, &stderr)
			if err != nil {
				t.Fatalf("execute: %v (stderr %q)", err, stderr.String())
			}
			if code != exitBlocking {
				t.Fatalf("exit code = %d, want %d", code, exitBlocking)
			}
			if !strings.Contains(stdout.String(), tc.want) {
				t.Fatalf("output does not contain %q:\n%s", tc.want, stdout.String())
			}
		})
	}
}

// TestExecuteReviewTextReport describes the human output.
func TestExecuteReviewTextReport(t *testing.T) {
	dbPath := seedReviewDB(t, []review.Finding{blockingFinding()})
	setValidEnv(t, dbPath, "")

	var stdout, stderr bytes.Buffer
	code, err := execute([]string{"review", "--repo", "o/r", "--pr", "7"}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if code != exitBlocking {
		t.Fatalf("exit code = %d, want %d", code, exitBlocking)
	}
	out := stdout.String()
	for _, want := range []string{
		"Ekravo Review — o/r#7", "commit: sha1", "verdict: changes (block_on: high)",
		"blocking: 1", "app/main.go:12", "Nil dereference",
		"1 blocking finding(s)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("text report missing %q:\n%s", want, out)
		}
	}
}

// TestExecuteReviewJSONReport checks the machine-readable shape.
func TestExecuteReviewJSONReport(t *testing.T) {
	dbPath := seedReviewDB(t, []review.Finding{blockingFinding()})
	setValidEnv(t, dbPath, "")

	var stdout, stderr bytes.Buffer
	if _, err := execute([]string{"review", "--repo", "o/r", "--pr", "7", "--format", "json"}, &stdout, &stderr); err != nil {
		t.Fatalf("execute: %v", err)
	}
	var rep reviewReport
	if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil {
		t.Fatalf("decode report: %v\n%s", err, stdout.String())
	}
	if rep.Repo != "o/r" || rep.PR != 7 || rep.HeadSHA != "sha1" {
		t.Fatalf("report identity = %+v", rep)
	}
	if rep.Verdict != "changes" || rep.Blocking != 1 || rep.Waived != 0 {
		t.Fatalf("report verdict = %+v", rep)
	}
	if rep.BlockOn != "high" {
		t.Fatalf("block_on = %q, want the documented default", rep.BlockOn)
	}
	if len(rep.Findings) != 1 || rep.Findings[0].File != "app/main.go" {
		t.Fatalf("report findings = %+v", rep.Findings)
	}
}

// TestExecuteReviewSARIFIsValid pins the exporter wiring: the subcommand emits a
// parseable SARIF 2.1.0 log with one result per finding.
func TestExecuteReviewSARIFIsValid(t *testing.T) {
	dbPath := seedReviewDB(t, []review.Finding{blockingFinding()})
	setValidEnv(t, dbPath, "")

	var stdout, stderr bytes.Buffer
	if _, err := execute([]string{"review", "--repo", "o/r", "--pr", "7", "--format", "sarif"}, &stdout, &stderr); err != nil {
		t.Fatalf("execute: %v", err)
	}
	var rep sarif.Report
	if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil {
		t.Fatalf("decode sarif: %v\n%s", err, stdout.String())
	}
	if rep.Version != "2.1.0" || rep.Schema != sarif.SchemaURI {
		t.Fatalf("sarif identity = %q/%q", rep.Version, rep.Schema)
	}
	if len(rep.Runs) != 1 || len(rep.Runs[0].Results) != 1 {
		t.Fatalf("sarif runs = %+v", rep.Runs)
	}
	result := rep.Runs[0].Results[0]
	if result.RuleID != "ekravo/bug" || result.Level != "error" {
		t.Fatalf("result = %+v", result)
	}
	if result.Locations[0].PhysicalLocation.ArtifactLocation.URI != "app/main.go" {
		t.Fatalf("artifact uri = %q", result.Locations[0].PhysicalLocation.ArtifactLocation.URI)
	}
	if rep.Runs[0].Tool.Driver.Name != "ekravo-review" {
		t.Fatalf("driver = %q", rep.Runs[0].Tool.Driver.Name)
	}
}

// TestExecuteReviewExitsZeroAfterWaiver proves the CLI honours the persisted
// waiver: the same stored review now passes, and the finding is still reported
// as waived.
func TestExecuteReviewExitsZeroAfterWaiver(t *testing.T) {
	finding := blockingFinding()
	dbPath := seedReviewDB(t, []review.Finding{finding})

	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if _, err := st.WaiveFinding(t.Context(), "o/r", 7, finding.Fingerprint(), "maint", "accepted", "sha1"); err != nil {
		st.Close()
		t.Fatalf("WaiveFinding: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	setValidEnv(t, dbPath, "")
	var stdout, stderr bytes.Buffer
	code, err := execute([]string{"review", "--repo", "o/r", "--pr", "7"}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if code != exitOK {
		t.Fatalf("exit code = %d, want %d after a waiver", code, exitOK)
	}
	out := stdout.String()
	if !strings.Contains(out, "No blocking findings") {
		t.Fatalf("text report = %q", out)
	}
	if !strings.Contains(out, "waived by @maint") {
		t.Fatalf("text report does not show the waiver: %q", out)
	}
	if !strings.Contains(out, "waived: 1") {
		t.Fatalf("text report does not count the waiver: %q", out)
	}
}

// TestExecuteReviewExitsZeroOnCleanReview covers the pass path.
func TestExecuteReviewExitsZeroOnCleanReview(t *testing.T) {
	dbPath := seedReviewDB(t, nil)
	setValidEnv(t, dbPath, "")

	var stdout, stderr bytes.Buffer
	code, err := execute([]string{"review", "--repo", "o/r", "--pr", "7", "--format", "json"}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if code != exitOK {
		t.Fatalf("exit code = %d, want %d", code, exitOK)
	}
	var rep reviewReport
	if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil {
		t.Fatalf("decode report: %v", err)
	}
	if rep.Verdict != "approve" || rep.Blocking != 0 || len(rep.Findings) != 0 {
		t.Fatalf("report = %+v", rep)
	}
}

// TestExecuteReviewRejectsBadArguments checks the argument contract.
func TestExecuteReviewRejectsBadArguments(t *testing.T) {
	dbPath := seedReviewDB(t, nil)
	cases := map[string]struct {
		args []string
		want string
	}{
		"missing repo":   {[]string{"review", "--pr", "7"}, "--repo is required"},
		"repo not owner": {[]string{"review", "--repo", "r", "--pr", "7"}, "owner/name"},
		"missing pr":     {[]string{"review", "--repo", "o/r"}, "--pr must be a positive"},
		"bad format":     {[]string{"review", "--repo", "o/r", "--pr", "7", "--format", "xml"}, "unknown --format"},
		"positional arg": {[]string{"review", "--repo", "o/r", "--pr", "7", "extra"}, "unexpected argument"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			setValidEnv(t, dbPath, "")
			var stdout, stderr bytes.Buffer
			code, err := execute(tc.args, &stdout, &stderr)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if code != exitError {
				t.Fatalf("exit code = %d, want %d", code, exitError)
			}
		})
	}
}

// TestExecuteReviewWithoutStoredReview fails loudly instead of reporting a pass
// for a pull request nobody reviewed.
func TestExecuteReviewWithoutStoredReview(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "empty.db")
	setValidEnv(t, dbPath, "")

	var stdout, stderr bytes.Buffer
	code, err := execute([]string{"review", "--repo", "o/r", "--pr", "7"}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "no review recorded") {
		t.Fatalf("err = %v, want a no-review error", err)
	}
	if code != exitError {
		t.Fatalf("exit code = %d, want %d", code, exitError)
	}
}

// TestExecuteKeepsExistingFlagCommands proves the subcommand dispatch does not
// change the pre-existing flag commands.
func TestExecuteKeepsExistingFlagCommands(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code, err := execute([]string{"-version"}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("execute(-version): %v", err)
	}
	if code != exitOK {
		t.Fatalf("exit code = %d, want %d", code, exitOK)
	}
	if !strings.Contains(stdout.String(), "ekravo-review ") {
		t.Fatalf("stdout = %q", stdout.String())
	}

	clearConfigEnv(t)
	stdout.Reset()
	stderr.Reset()
	code, err = execute([]string{"-check"}, &stdout, &stderr)
	if err == nil {
		t.Fatal("execute(-check) with no credentials must fail")
	}
	if code != exitError {
		t.Fatalf("exit code = %d, want %d", code, exitError)
	}
}
