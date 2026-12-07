package review

import (
	"encoding/json"
	"testing"
)

// waivedFinding is a blocking-severity finding a maintainer accepted.
func waivedFinding() Finding {
	return Finding{
		File: "app/main.go", Line: 12, Severity: High, Category: "bug", Confidence: 0.9,
		Title: "Nil dereference", Fix: "Guard it.", Waived: true, WaivedBy: "maint",
	}
}

// TestDecideExcludesWaivedFindings pins R-12's verdict half: an accepted
// finding must not keep a pull request red, and with nothing else reported the
// decision is a clean approve so auto-merge is not blocked either.
func TestDecideExcludesWaivedFindings(t *testing.T) {
	v := Decide([]Finding{waivedFinding()}, "high")
	if v.Decision != "approve" {
		t.Fatalf("decision = %q, want approve: a waived finding must not block", v.Decision)
	}
	if v.Blocking != 0 {
		t.Fatalf("blocking = %d, want 0", v.Blocking)
	}
	if v.Waived != 1 {
		t.Fatalf("waived = %d, want 1", v.Waived)
	}
	if _, ok := v.Counts[High]; ok {
		t.Fatalf("counts = %+v: a waived finding is not a severity fact", v.Counts)
	}

	// A waived blocker plus an open low finding is a suggestions verdict, not
	// changes: only the unwaived finding is considered.
	mixed := []Finding{waivedFinding(), {Severity: Low, File: "app/main.go", Title: "nit"}}
	if v := Decide(mixed, "high"); v.Decision != "suggestions" || v.Blocking != 0 || v.Waived != 1 {
		t.Fatalf("mixed verdict = %+v", v)
	}
}

// TestBlockingIgnoresWaived keeps every consumer of Blocking (carry-forward,
// the summary tables, the machine block) agreed on waivers.
func TestBlockingIgnoresWaived(t *testing.T) {
	f := waivedFinding()
	if Blocking(f, "high") {
		t.Fatal("Blocking(waived high finding, high) = true, want false")
	}
	open := waivedFinding()
	open.Waived = false
	if !Blocking(open, "high") {
		t.Fatal("Blocking(unwaived high finding, high) = false, want true")
	}
}

// TestApplyWaiversMarksByFingerprint proves waivers match on the defect, not the
// line: a waiver issued for a finding on line 12 still applies after a push
// shifted it to line 30.
func TestApplyWaiversMarksByFingerprint(t *testing.T) {
	original := Finding{File: "app/main.go", Line: 12, Severity: High, Category: "bug", Title: "Nil Dereference"}
	shifted := Finding{File: "app/main.go", Line: 30, Severity: High, Category: "bug", Title: "nil Dereference"}
	unrelated := Finding{File: "app/other.go", Line: 4, Severity: High, Category: "bug", Title: "Race"}

	findings := []Finding{original, shifted, unrelated}
	ApplyWaivers(findings, map[string]string{original.Fingerprint(): "maint"})

	if !findings[0].Waived || findings[0].WaivedBy != "maint" {
		t.Fatalf("original = %+v, want waived by maint", findings[0])
	}
	if !findings[1].Waived {
		t.Fatalf("shifted finding = %+v, want waived: a waiver is fingerprint-anchored", findings[1])
	}
	if findings[2].Waived {
		t.Fatalf("unrelated finding = %+v, want untouched", findings[2])
	}

	// No waivers is a no-op, not a nil-map panic.
	ApplyWaivers(findings, nil)
}

// TestMachineBlockReportsWaivedFindings keeps the machine contract honest: a
// waived finding is present with blocking=false and an explicit marker, so an
// automated reader does not try to fix accepted work.
func TestMachineBlockReportsWaivedFindings(t *testing.T) {
	findings := []Finding{waivedFinding()}
	in := SummaryInput{
		Meta:     Meta{Number: 3, Repo: "o/r", Title: "t"},
		Findings: findings,
		Verdict:  Decide(findings, "high"),
		Handle:   "owlbot",
		Commit:   "sha1",
	}
	block := MachineBlock(in)
	const marker = "<!-- ekravo-review:v1"
	if len(block) <= len(marker) {
		t.Fatalf("machine block too short: %q", block)
	}
	body := block[len(marker):]
	if idx := indexOf(body, "-->"); idx >= 0 {
		body = body[:idx]
	}

	var m struct {
		Status   string `json:"status"`
		Verdict  string `json:"verdict"`
		Blocking int    `json:"blocking"`
		Waived   int    `json:"waived"`
		Findings []struct {
			Blocking bool   `json:"blocking"`
			Waived   bool   `json:"waived"`
			WaivedBy string `json:"waived_by"`
		} `json:"findings"`
	}
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("machine block json: %v\n%s", err, body)
	}
	if m.Status != string(StatusPass) || m.Verdict != "approve" {
		t.Fatalf("status/verdict = %s/%s, want pass/approve", m.Status, m.Verdict)
	}
	if m.Blocking != 0 || m.Waived != 1 {
		t.Fatalf("blocking/waived = %d/%d, want 0/1", m.Blocking, m.Waived)
	}
	if len(m.Findings) != 1 || m.Findings[0].Blocking || !m.Findings[0].Waived {
		t.Fatalf("findings = %+v, want one waived, non-blocking entry", m.Findings)
	}
	if m.Findings[0].WaivedBy != "maint" {
		t.Fatalf("waived_by = %q, want maint", m.Findings[0].WaivedBy)
	}
}

// TestSummaryMarksWaivedFinding makes the acceptance visible in the human body
// too, so a reviewer can see why a high finding did not block.
func TestSummaryMarksWaivedFinding(t *testing.T) {
	findings := []Finding{waivedFinding()}
	out := Summary(SummaryInput{
		Meta:     Meta{Number: 3, Repo: "o/r", Title: "t"},
		Findings: findings,
		Verdict:  Decide(findings, "high"),
		Handle:   "owlbot",
		Commit:   "sha1",
	})
	for _, want := range []string{"_waived by @maint_", "1 waived finding", "**Approved**"} {
		if !contains(out, want) {
			t.Errorf("summary missing %q:\n%s", want, out)
		}
	}
	if contains(out, "### Blocking") {
		t.Errorf("waived finding rendered as blocking:\n%s", out)
	}
}
