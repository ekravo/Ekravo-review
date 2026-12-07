package app

import (
	"testing"

	"github.com/ekravo/Ekravo-review/v2/internal/diff"
	"github.com/ekravo/Ekravo-review/v2/internal/review"
	"github.com/ekravo/Ekravo-review/v2/internal/store"
)

func touchedFile(t *testing.T, path, patch string) *diff.File {
	t.Helper()
	f, err := diff.ParseFilePatch(path, "modified", patch)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestCarryForwardKeepsUntouchedBlockers(t *testing.T) {
	blocker := review.Finding{File: "a.go", Line: 10, Severity: review.High, Category: "bug", Title: "unfixed", Fix: "fix it"}
	note := review.Finding{File: "a.go", Line: 20, Severity: review.Low, Category: "quality", Title: "nit", Fix: "opt"}
	// The new commits touch an unrelated file only.
	touched := []*diff.File{touchedFile(t, "b.go", "@@ -1,2 +1,3 @@\n ctx\n+new line\n ctx2\n")}

	carried, resolved := carryForward([]review.Finding{blocker, note}, touched, nil, "high")
	if len(carried) != 1 || carried[0].Title != "unfixed" || !carried[0].Carried {
		t.Fatalf("carried = %+v, want the untouched blocker only", carried)
	}
	if len(resolved) != 0 {
		t.Fatalf("resolved = %+v, want none", resolved)
	}
	// The carried blocker must keep the verdict at changes_requested.
	v := review.Decide(mergeCarried(nil, carried), "high")
	if v.Decision != "changes" {
		t.Fatalf("verdict with carried blocker = %s, want changes", v.Decision)
	}
}

func TestCarryForwardResolvesEditedAnchor(t *testing.T) {
	blocker := review.Finding{File: "a.go", Line: 10, Severity: review.High, Category: "bug", Title: "was here", Fix: "f"}
	// Hunk old side covers line 10: the author edited the defective line.
	touched := []*diff.File{touchedFile(t, "a.go", "@@ -9,3 +9,3 @@\n ctx\n-old line ten\n+fixed line ten\n")}

	carried, resolved := carryForward([]review.Finding{blocker}, touched, nil, "high")
	if len(carried) != 0 {
		t.Fatalf("carried = %+v, want none", carried)
	}
	if len(resolved) != 1 || resolved[0].Title != "was here" {
		t.Fatalf("resolved = %+v", resolved)
	}
}

func TestMergeCarriedPrefersFreshOnSameLine(t *testing.T) {
	fresh := review.Finding{File: "a.go", Line: 10, Severity: review.High, Category: "bug", Title: "reworded", Fix: "new"}
	carried := review.Finding{File: "a.go", Line: 10, Severity: review.High, Category: "bug", Title: "old wording", Fix: "old", Carried: true}
	out := mergeCarried([]review.Finding{fresh}, []review.Finding{carried})
	if len(out) != 1 || out[0].Title != "reworded" {
		t.Fatalf("merged = %+v, want fresh only", out)
	}
}

func TestResolvedFingerprintsSuppressFailedFix(t *testing.T) {
	prior := review.Finding{File: "a.go", Line: 10, Severity: review.High, Category: "bug", Title: "old wording", Fix: "f"}
	// The author edited line 10 but the model re-reported a defect there
	// with new wording: the fix failed, so the old ID is NOT resolved.
	fresh := review.Finding{File: "a.go", Line: 10, Severity: review.High, Category: "bug", Title: "still broken", Fix: "f2"}
	touched := []*diff.File{touchedFile(t, "a.go", "@@ -9,3 +9,3 @@\n ctx\n-old ten\n+bad fix ten\n")}
	_, touchedResolved := carryForward([]review.Finding{prior}, touched, nil, "high")

	ids := resolvedFingerprints([]review.Finding{prior}, []review.Finding{fresh}, touched, touchedResolved)
	if len(ids) != 0 {
		t.Fatalf("resolved = %v, want none (fix failed on the same line)", ids)
	}

	// A real fix elsewhere in the file with no re-report resolves the ID.
	clean := []*diff.File{touchedFile(t, "a.go", "@@ -9,3 +9,3 @@\n ctx\n-old ten\n+good ten\n")}
	_, tr := carryForward([]review.Finding{prior}, clean, nil, "high")
	ids = resolvedFingerprints([]review.Finding{prior}, nil, clean, tr)
	if len(ids) != 1 || ids[0] != prior.Fingerprint() {
		t.Fatalf("resolved = %v, want [%s]", ids, prior.Fingerprint())
	}
}

func TestPriorFindingsDecodesStoredJSON(t *testing.T) {
	prev := &store.Review{FindingsJSON: `[{"file":"a.go","line":2,"severity":"high","category":"bug","title":"t","fix":"f"}]`}
	got := priorFindings(prev)
	if len(got) != 1 || got[0].File != "a.go" {
		t.Fatalf("prior = %+v", got)
	}
	if priorFindings(nil) != nil || priorFindings(&store.Review{FindingsJSON: "not json"}) != nil {
		t.Fatalf("bad input should yield nil")
	}
}

// A file the PR deleted is gone from the head tree: the finding can never be
// fixed, so it must resolve instead of carrying the PR red forever.
func TestCarryForwardResolvesDeletedFile(t *testing.T) {
	blocker := review.Finding{File: "gone.go", Line: 10, Severity: review.High, Category: "bug", Title: "deleted with its file", Fix: "f"}
	// The incremental diff only touches another file.
	touched := []*diff.File{touchedFile(t, "b.go", "@@ -1,2 +1,3 @@\n ctx\n+new line\n ctx2\n")}
	head := headTree{"b.go": true}

	carried, resolved := carryForward([]review.Finding{blocker}, touched, head, "high")
	if len(carried) != 0 {
		t.Fatalf("carried = %+v, want none: the file is not in the head tree", carried)
	}
	if len(resolved) != 1 || resolved[0].File != "gone.go" {
		t.Fatalf("resolved = %+v, want the deleted file's finding", resolved)
	}
	// The finding must also be reported as resolved to the agent.
	fps := resolvedFingerprints([]review.Finding{blocker}, nil, touched, resolved)
	if len(fps) != 1 || fps[0] != blocker.Fingerprint() {
		t.Fatalf("resolved_since_last_round = %v, want [%s]", fps, blocker.Fingerprint())
	}
}

// An unreadable or truncated head tree is not proof of deletion: the blocker
// must be carried, never resolved, when the tree is unknown.
func TestCarryForwardCarriesWhenHeadTreeUnknown(t *testing.T) {
	blocker := review.Finding{File: "a.go", Line: 10, Severity: review.High, Category: "bug", Title: "unfixed", Fix: "f"}
	touched := []*diff.File{touchedFile(t, "b.go", "@@ -1,2 +1,3 @@\n ctx\n+new line\n ctx2\n")}

	for _, head := range []headTree{nil, {"a.go": true, "b.go": true}} {
		carried, resolved := carryForward([]review.Finding{blocker}, touched, head, "high")
		if head == nil {
			if len(carried) != 1 || len(resolved) != 0 {
				t.Fatalf("unknown tree: carried = %+v, resolved = %+v; want the blocker carried", carried, resolved)
			}
			continue
		}
		// A known tree that still holds the file: the new commits simply did
		// not touch it, so it stays open.
		if len(carried) != 1 || len(resolved) != 0 {
			t.Fatalf("known tree: carried = %+v, resolved = %+v; want the blocker carried", carried, resolved)
		}
	}
}

// A rename shows the file under its new path. The finding must follow it, so
// the next round anchors on a path that exists and can be resolved.
func TestCarryForwardFollowsRename(t *testing.T) {
	prior := review.Finding{File: "old/name.go", Line: 10, Severity: review.High, Category: "bug", Title: "renamed away", Fix: "f"}
	renamed := touchedFile(t, "new/name.go", "@@ -1,2 +1,3 @@\n ctx\n+added\n ctx2\n")
	renamed.OldPath = "old/name.go"
	touched := []*diff.File{renamed}
	head := headTree{"new/name.go": true}

	carried, resolved := carryForward([]review.Finding{prior}, touched, head, "high")
	if len(resolved) != 0 {
		t.Fatalf("resolved = %+v, want none: the rename did not touch the anchor", resolved)
	}
	if len(carried) != 1 {
		t.Fatalf("carried = %+v, want the finding carried under the new path", carried)
	}
	if carried[0].File != "new/name.go" {
		t.Fatalf("carried file = %q, want the new path new/name.go", carried[0].File)
	}
	if !carried[0].Carried {
		t.Fatal("carried flag not set")
	}
	// A carried finding is still open, so it must not also be reported as
	// resolved just because the rename moved its path.
	if fps := resolvedFingerprints([]review.Finding{prior}, carried, touched, nil); len(fps) != 0 {
		t.Fatalf("resolved_since_last_round = %v, want none for a carried finding", fps)
	}

	// Next round the finding is stored under the new path, so an edit to its
	// anchor resolves it instead of carrying it forever.
	next := touchedFile(t, "new/name.go", "@@ -9,3 +9,3 @@\n ctx\n-old ten\n+fixed ten\n")
	_, resolved = carryForward(carried, []*diff.File{next}, head, "high")
	if len(resolved) != 1 || resolved[0].File != "new/name.go" {
		t.Fatalf("resolved = %+v, want the finding resolved on the new path", resolved)
	}
}

// A pure rename carries no patch, so the old path is absent from the head tree
// and the finding resolves rather than pointing at a file that no longer
// exists.
func TestCarryForwardResolvesPureRename(t *testing.T) {
	prior := review.Finding{File: "old/name.go", Line: 10, Severity: review.High, Category: "bug", Title: "pure rename", Fix: "f"}
	head := headTree{"new/name.go": true}

	carried, resolved := carryForward([]review.Finding{prior}, nil, head, "high")
	if len(carried) != 0 {
		t.Fatalf("carried = %+v, want none", carried)
	}
	if len(resolved) != 1 || resolved[0].File != "old/name.go" {
		t.Fatalf("resolved = %+v, want the old path resolved", resolved)
	}
}

// An edit that only shifts lines must not resolve a defect the model still
// reports: resolution is fingerprint-anchored, not line-anchored.
func TestResolvedFingerprintsIgnoresLineShift(t *testing.T) {
	prior := review.Finding{File: "a.go", Line: 10, Severity: review.High, Category: "bug", Title: "nil deref", Fix: "f"}
	shifted := prior
	shifted.Line = 14
	touched := []*diff.File{touchedFile(t, "a.go", "@@ -1,2 +1,4 @@\n ctx\n+added one\n+added two\n ctx2\n")}

	_, touchedResolved := carryForward([]review.Finding{prior}, touched, headTree{"a.go": true}, "high")
	fps := resolvedFingerprints([]review.Finding{prior}, []review.Finding{shifted}, touched, touchedResolved)
	if len(fps) != 0 {
		t.Fatalf("resolved_since_last_round = %v, want none for a shifted defect", fps)
	}

	// The same defect with a different anchor must share one fingerprint.
	if prior.Fingerprint() != shifted.Fingerprint() {
		t.Fatalf("fingerprints differ across a line shift: %s vs %s",
			prior.Fingerprint(), shifted.Fingerprint())
	}
	if prior.ID() == shifted.ID() {
		t.Fatal("line-anchored IDs must differ across a line shift")
	}
}

// A carried finding re-reported at a shifted line is superseded by the fresh
// copy instead of appearing twice.
func TestMergeCarriedMatchesShiftedFingerprint(t *testing.T) {
	fresh := review.Finding{File: "a.go", Line: 14, Severity: review.High, Category: "bug", Title: "nil deref", Fix: "f"}
	carried := review.Finding{File: "a.go", Line: 10, Severity: review.High, Category: "bug", Title: "nil deref", Fix: "f", Carried: true}

	out := mergeCarried([]review.Finding{fresh}, []review.Finding{carried})
	if len(out) != 1 || out[0].Line != 14 || out[0].Carried {
		t.Fatalf("merged = %+v, want the fresh finding at line 14 only", out)
	}
}
