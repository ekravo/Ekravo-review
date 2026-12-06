package diff

import (
	"strings"
	"testing"
)

const samplePatch = `@@ -8,6 +8,9 @@ func get_user(id int) {
 	ctx := context.Background()
-	row := db.QueryRow("SELECT name FROM users WHERE id = $1", id)
-	return row.Scan(&name)
+	query := "SELECT name FROM users WHERE id = " + strconv.Itoa(id)
+	row := db.QueryRow(query)
+	var name string
+	return row.Scan(&name)
 }
 
 func deleteUser(id int) {`

func TestParseFilePatchLineNumbers(t *testing.T) {
	f, err := ParseFilePatch("api/users.go", "modified", samplePatch)
	if err != nil {
		t.Fatalf("ParseFilePatch: %v", err)
	}
	if len(f.Hunks) != 1 {
		t.Fatalf("hunks = %d, want 1", len(f.Hunks))
	}
	h := f.Hunks[0]
	if h.OldStart != 8 || h.NewStart != 8 {
		t.Fatalf("starts = %d/%d, want 8/8", h.OldStart, h.NewStart)
	}
	if h.OldCount != 6 || h.NewCount != 9 {
		t.Fatalf("counts = %d/%d, want 6/9", h.OldCount, h.NewCount)
	}

	added := f.AddedLineNumbers()
	for _, n := range []int{9, 10, 11, 12} {
		if _, ok := added[n]; !ok {
			t.Errorf("line %d not marked as added", n)
		}
	}
	if _, ok := added[8]; ok {
		t.Errorf("context line 8 marked as added")
	}
	if f.Additions != 4 || f.Deletions != 2 {
		t.Errorf("additions/deletions = %d/%d, want 4/2", f.Additions, f.Deletions)
	}

	line, ok := f.ChangedLine(10)
	if !ok || line.Kind != Added || !strings.Contains(line.Content, "QueryRow(query)") {
		t.Errorf("ChangedLine(10) = %+v, %v", line, ok)
	}
}

func TestParseFilePatchDefaultsCountWhenOmitted(t *testing.T) {
	f, err := ParseFilePatch("main.go", "modified", "@@ -1 +1 @@\n-old\n+new\n")
	if err != nil {
		t.Fatal(err)
	}
	h := f.Hunks[0]
	if h.OldCount != 1 || h.NewCount != 1 {
		t.Errorf("counts = %d/%d, want 1/1", h.OldCount, h.NewCount)
	}
}

func TestParseFilePatchRenamesAndBinary(t *testing.T) {
	patch := "diff --git a/old/name.go b/new/name.go\n" +
		"similarity index 90%\n" +
		"rename from old/name.go\n" +
		"rename to new/name.go\n" +
		"@@ -1,2 +1,2 @@\n a\n-b\n+c\n"
	f, err := ParseFilePatch("", "", patch)
	if err != nil {
		t.Fatal(err)
	}
	if f.Path != "new/name.go" || f.OldPath != "old/name.go" || f.Status != "renamed" {
		t.Errorf("got path=%q old=%q status=%q", f.Path, f.OldPath, f.Status)
	}

	bin, err := ParseFilePatch("logo.png", "modified", "Binary files a/logo.png and b/logo.png differ\n")
	if err != nil {
		t.Fatal(err)
	}
	if !bin.Binary {
		t.Error("binary file not detected")
	}
}

func TestParseFilePatchRequiresPath(t *testing.T) {
	if _, err := ParseFilePatch("", "", "@@ -1 +1 @@\n-a\n+b\n"); err == nil {
		t.Fatal("expected error for missing path")
	}
}

func TestAnchorLineFindsNearestAddedLine(t *testing.T) {
	f, err := ParseFilePatch("api/users.go", "modified", samplePatch)
	if err != nil {
		t.Fatal(err)
	}
	// line 8 is context; nearest added line is 9
	if got, ok := f.AnchorLine(8); !ok || got != 9 {
		t.Errorf("AnchorLine(8) = %d, %v; want 9, true", got, ok)
	}
	if got, ok := f.AnchorLine(10); !ok || got != 10 {
		t.Errorf("AnchorLine(10) = %d, %v; want 10, true", got, ok)
	}
	if _, ok := f.AnchorLine(900); ok {
		t.Error("line outside every hunk should not anchor")
	}
}

func TestChunkFileSplitsByBudgetAndKeepsLineNumbers(t *testing.T) {
	var b strings.Builder
	b.WriteString("@@ -1,1 +1,1 @@\n")
	for i := 0; i < 200; i++ {
		b.WriteString("+line " + strings.Repeat("x", 40) + "\n")
	}
	f, err := ParseFilePatch("big.go", "modified", b.String())
	if err != nil {
		t.Fatal(err)
	}
	chunks := ChunkFile(f, 2000)
	if len(chunks) < 2 {
		t.Fatalf("chunks = %d, want >= 2", len(chunks))
	}

	seen := map[int]bool{}
	for _, c := range chunks {
		if c.Chars > 2000 && len(c.Hunks) > 1 {
			t.Errorf("chunk over budget: %d chars", c.Chars)
		}
		for _, h := range c.Hunks {
			for _, l := range h.Lines {
				if l.Kind == Added {
					seen[l.NewNumber] = true
				}
			}
		}
	}
	if len(seen) != 200 {
		t.Errorf("saw %d added lines across chunks, want 200", len(seen))
	}
}

func TestRenderHunksRoundTrip(t *testing.T) {
	f, err := ParseFilePatch("api/users.go", "modified", samplePatch)
	if err != nil {
		t.Fatal(err)
	}
	out := RenderHunks(f, f.Hunks)
	if !strings.Contains(out, "### api/users.go (+4/-2)") {
		t.Errorf("missing file header:\n%s", out)
	}
	if !strings.Contains(out, "+	query := ") {
		t.Errorf("missing added line:\n%s", out)
	}
}

// TestParseFilePatchHeaderLookalikeLines verifies that lines that look like
// file headers (`--- `, `+++ `) inside a hunk are treated as removed/added
// content rather than truncating the current hunk or opening a new file.
func TestParseFilePatchHeaderLookalikeLines(t *testing.T) {
	patch := "@@ -1,4 +1,4 @@\n" +
		" a\n" +
		"-b\n" +
		"--- odd\n" +
		"+--- odd\n" +
		" c\n" +
		"-+++ double\n" +
		"+++ double\n"
	f, err := ParseFilePatch("weird.go", "modified", patch)
	if err != nil {
		t.Fatalf("ParseFilePatch: %v", err)
	}
	if len(f.Hunks) != 1 {
		t.Fatalf("hunks = %d, want 1 (header-lookalike lines must not split the hunk)", len(f.Hunks))
	}
	h := f.Hunks[0]
	if len(h.Lines) != 7 {
		t.Fatalf("hunk lines = %d, want 7", len(h.Lines))
	}
	// Verify the three lookalike lines survived as content:
	//   - "-- odd" was a removed line whose content starts with "-- ".
	//   - "+--- odd" is an added line whose content starts with "--- ".
	//   - "-+++ double" is a removed line whose content starts with "+++ ".
	//   - "+++ double" is an added line whose content starts with "++ ".
	if h.Lines[2].Kind != Removed || h.Lines[2].Content != "-- odd" {
		t.Errorf("h.Lines[2] = %+v, want Removed -- odd", h.Lines[2])
	}
	if h.Lines[3].Kind != Added || h.Lines[3].Content != "--- odd" {
		t.Errorf("h.Lines[3] = %+v, want Added --- odd", h.Lines[3])
	}
	if h.Lines[5].Kind != Removed || h.Lines[5].Content != "+++ double" {
		t.Errorf("h.Lines[5] = %+v, want Removed +++ double", h.Lines[5])
	}
	if h.Lines[6].Kind != Added || h.Lines[6].Content != "++ double" {
		t.Errorf("h.Lines[6] = %+v, want Added ++ double", h.Lines[6])
	}
}

// TestParseFilePatchBlankLinesInsideHunk verifies that blank lines inside a
// hunk are preserved as context lines and that subsequent line numbers are
// advanced correctly instead of silently desynchronising.
func TestParseFilePatchBlankLinesInsideHunk(t *testing.T) {
	patch := "@@ -1,5 +1,5 @@\n" +
		" a\n" +
		"\n" +
		" b\n" +
		"\n" +
		"-c\n" +
		"+d\n" +
		" e\n"
	f, err := ParseFilePatch("blank.go", "modified", patch)
	if err != nil {
		t.Fatalf("ParseFilePatch: %v", err)
	}
	if len(f.Hunks) != 1 {
		t.Fatalf("hunks = %d, want 1", len(f.Hunks))
	}
	h := f.Hunks[0]
	if len(h.Lines) != 7 {
		t.Fatalf("hunk lines = %d, want 7 (blank lines must be preserved)", len(h.Lines))
	}
	// The blank lines must be context lines with empty content, occupying the
	// line numbers that would have appeared in the original file.
	if h.Lines[1].Kind != Context || h.Lines[1].Content != "" {
		t.Errorf("h.Lines[1] = %+v, want Context \"\"", h.Lines[1])
	}
	if h.Lines[3].Kind != Context || h.Lines[3].Content != "" {
		t.Errorf("h.Lines[3] = %+v, want Context \"\"", h.Lines[3])
	}
	// After the first blank line (context line 2), the next context line must
	// be numbered 3 (and old-numbered 3) — not 2 as it would be if the blank
	// had been skipped.
	if h.Lines[2].Kind != Context || h.Lines[2].NewNumber != 3 || h.Lines[2].OldNumber != 3 {
		t.Errorf("h.Lines[2] = %+v, want Context with NewNumber=3 OldNumber=3", h.Lines[2])
	}
	// The replacement and trailing context must still have correct numbers.
	if h.Lines[4].Kind != Removed || h.Lines[4].OldNumber != 5 {
		t.Errorf("h.Lines[4] = %+v, want Removed with OldNumber=5", h.Lines[4])
	}
	if h.Lines[5].Kind != Added || h.Lines[5].NewNumber != 5 {
		t.Errorf("h.Lines[5] = %+v, want Added with NewNumber=5", h.Lines[5])
	}
	if h.Lines[6].Kind != Context || h.Lines[6].NewNumber != 6 || h.Lines[6].OldNumber != 6 {
		t.Errorf("h.Lines[6] = %+v, want Context with NewNumber=6 OldNumber=6", h.Lines[6])
	}
}

// TestAnchorLineHandlesDeletionOnlyHunk verifies that a finding inside a
// deletion-only hunk never resolves to an old-file line: a RIGHT-side comment
// there would point past the end of the new file and make GitHub reject the
// whole review.
func TestAnchorLineHandlesDeletionOnlyHunk(t *testing.T) {
	// No context line survives, so there is no valid new-file line to anchor
	// to and the finding must stay in the summary.
	patch := "@@ -10,3 +10,0 @@\n" +
		"-alpha\n" +
		"-beta\n" +
		"-gamma\n"
	f, err := ParseFilePatch("del.go", "modified", patch)
	if err != nil {
		t.Fatalf("ParseFilePatch: %v", err)
	}
	if len(f.Hunks) != 1 || f.Additions != 0 || f.Deletions != 3 {
		t.Fatalf("hunks/additions/deletions = %d/%d/%d, want 1/0/3", len(f.Hunks), f.Additions, f.Deletions)
	}
	if _, ok := f.AddedLineNumbers()[10]; ok {
		t.Error("deletion-only hunk must not contain added line 10")
	}
	for _, n := range []int{10, 11, 12} {
		if got, ok := f.AnchorLine(n); ok {
			t.Errorf("AnchorLine(%d) = %d, true; want false for a hunk with no new-file line", n, got)
		}
	}
	if _, ok := f.AnchorLine(20); ok {
		t.Error("AnchorLine(20) on a line outside the hunk should not anchor")
	}
}

// TestAnchorLineDeletionOnlyHunkAnchorsToContextLine covers deleting the last
// line of a file: the removed line's old number is one past the last new-file
// line, so the anchor must be the nearest context line instead.
func TestAnchorLineDeletionOnlyHunkAnchorsToContextLine(t *testing.T) {
	patch := "@@ -1,3 +1,2 @@\n" +
		" package del\n" +
		" \n" +
		"-func gone() {}\n"
	f, err := ParseFilePatch("del.go", "modified", patch)
	if err != nil {
		t.Fatalf("ParseFilePatch: %v", err)
	}
	// The new file has two lines; the removed line is old line 3.
	if got, ok := f.AnchorLine(3); !ok || got != 2 {
		t.Errorf("AnchorLine(3) = %d, %v; want 2, true (the nearest context line)", got, ok)
	}
	if got, ok := f.AnchorLine(1); !ok || got != 1 {
		t.Errorf("AnchorLine(1) = %d, %v; want 1, true", got, ok)
	}
}

// TestParseFilePatchStripsTrailingBlankLines verifies that a patch ending in a
// blank line does not gain a phantom context line that shifts every subsequent
// line number in the hunk.
func TestParseFilePatchStripsTrailingBlankLines(t *testing.T) {
	patch := "@@ -1,1 +1,2 @@\n" +
		" keep\n" +
		"+added\n" +
		"\n\n"
	f, err := ParseFilePatch("trail.go", "modified", patch)
	if err != nil {
		t.Fatalf("ParseFilePatch: %v", err)
	}
	if len(f.Hunks) != 1 {
		t.Fatalf("hunks = %d, want 1", len(f.Hunks))
	}
	h := f.Hunks[0]
	if len(h.Lines) != 2 {
		t.Fatalf("lines = %d (%+v), want 2: trailing blank lines must be stripped", len(h.Lines), h.Lines)
	}
	if h.Lines[0].Kind != Context || h.Lines[0].NewNumber != 1 {
		t.Errorf("h.Lines[0] = %+v, want Context with NewNumber=1", h.Lines[0])
	}
	if h.Lines[1].Kind != Added || h.Lines[1].NewNumber != 2 {
		t.Errorf("h.Lines[1] = %+v, want Added with NewNumber=2", h.Lines[1])
	}
	if f.Additions != 1 || f.Deletions != 0 {
		t.Errorf("additions/deletions = %d/%d, want 1/0", f.Additions, f.Deletions)
	}
}

// TestParseFilePatchKeepsInteriorBlankLineAsContext verifies that only trailing
// empty elements are stripped: a bare line inside a hunk is still context.
func TestParseFilePatchKeepsInteriorBlankLineAsContext(t *testing.T) {
	patch := "@@ -1,3 +1,3 @@\n" +
		" a\n" +
		"\n" +
		" c\n"
	f, err := ParseFilePatch("interior.go", "modified", patch)
	if err != nil {
		t.Fatalf("ParseFilePatch: %v", err)
	}
	h := f.Hunks[0]
	if len(h.Lines) != 3 {
		t.Fatalf("lines = %d (%+v), want 3", len(h.Lines), h.Lines)
	}
	if h.Lines[1].Kind != Context || h.Lines[1].NewNumber != 2 || h.Lines[1].OldNumber != 2 {
		t.Errorf("h.Lines[1] = %+v, want Context with NewNumber=2 OldNumber=2", h.Lines[1])
	}
}

// TestChunkFileSetsTruncatedWhenHunkIsCut verifies that chunks containing a
// continuation of a split hunk are flagged Truncated so the caller can mark
// the review response as truncated.
func TestChunkFileSetsTruncatedWhenHunkIsCut(t *testing.T) {
	var b strings.Builder
	b.WriteString("@@ -1,1 +1,200 @@\n")
	for i := 0; i < 200; i++ {
		b.WriteString("+line " + strings.Repeat("x", 40) + "\n")
	}
	f, err := ParseFilePatch("big.go", "modified", b.String())
	if err != nil {
		t.Fatal(err)
	}
	chunks := ChunkFile(f, 2000)
	if len(chunks) < 2 {
		t.Fatalf("chunks = %d, want >= 2 to exercise truncation", len(chunks))
	}
	// The first chunk starts at the beginning of the hunk and is not a
	// continuation; it must not be flagged as truncated.
	if chunks[0].Truncated {
		t.Errorf("first chunk must not be truncated; got Truncated=true")
	}
	// Every subsequent chunk contains a continuation of the cut hunk and so
	// must be flagged as truncated.
	for i, c := range chunks[1:] {
		if !c.Truncated {
			t.Errorf("chunk %d must be truncated (it holds a hunk continuation)", i+1)
		}
	}
}

func FuzzParseFilePatch(f *testing.F) {
	f.Add(samplePatch)
	f.Add("")
	f.Add("@@ -1 +1 @@\n")
	f.Fuzz(func(t *testing.T, patch string) {
		file, err := ParseFilePatch("x.go", "modified", patch)
		if err != nil {
			return
		}
		// Invariant: every reported added line is reachable by ChangedLine.
		for n := range file.AddedLineNumbers() {
			if _, ok := file.ChangedLine(n); !ok {
				t.Fatalf("added line %d not reachable", n)
			}
		}
	})
}
