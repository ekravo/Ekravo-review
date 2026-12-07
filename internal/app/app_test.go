package app

import (
	"testing"

	"github.com/ekravo/Ekravo-review/v2/internal/config"
	"github.com/ekravo/Ekravo-review/v2/internal/diff"
	"github.com/ekravo/Ekravo-review/v2/internal/githubx"
)

func TestIgnoredMatchesPathsAndBasenames(t *testing.T) {
	patterns := []string{"dist/*", "package-lock.json", "*.min.js", "*.lock"}
	cases := map[string]bool{
		"dist/app.js":              true,
		"package-lock.json":        true,
		"vendor/package-lock.json": true,
		"src/app.min.js":           true,
		"yarn.lock":                true,
		"src/app.js":               false,
		"src/dist/app.js":          false,
	}
	for name, want := range cases {
		if got := ignored(name, patterns); got != want {
			t.Errorf("ignored(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestTrimLinesCapsAndRecomputesCounts(t *testing.T) {
	f, err := diff.ParseFilePatch("a.go", "modified",
		"@@ -1,1 +1,6 @@\n ctx\n+a\n+b\n+c\n+d\n+e\n")
	if err != nil {
		t.Fatal(err)
	}
	if !trimLines(f, 4) {
		t.Error("trimLines reported no truncation after cutting 6 lines to 4")
	}

	total := 0
	for _, h := range f.Hunks {
		total += len(h.Lines)
		if h.NewCount != len(h.Lines) {
			t.Errorf("NewCount = %d, lines = %d", h.NewCount, len(h.Lines))
		}
	}
	if total != 4 {
		t.Fatalf("kept %d lines, want 4", total)
	}
}

func TestMetaOfMapsPullRequest(t *testing.T) {
	pr := &githubx.PullRequest{
		Number: 12, Title: "Add cache", Body: "body", Commits: 3,
		Additions: 10, Deletions: 2, ChangedFiles: 4,
	}
	pr.User.Login = "dev"
	pr.Base.Ref = "main"
	pr.Base.Repo.FullName = "o/r"
	pr.Head.Ref = "feat"
	pr.Labels = append(pr.Labels, struct {
		Name string `json:"name"`
	}{Name: "backend"})

	meta := metaOf(pr)
	if meta.Number != 12 || meta.Repo != "o/r" || meta.Base != "main" || meta.Head != "feat" {
		t.Fatalf("meta = %+v", meta)
	}
	if len(meta.Labels) != 1 || meta.Labels[0] != "backend" {
		t.Fatalf("labels = %v", meta.Labels)
	}
}

func TestTrimLinesReportsTruncation(t *testing.T) {
	build := func(t *testing.T) *diff.File {
		t.Helper()
		f, err := diff.ParseFilePatch("a.go", "modified", "@@ -1,1 +1,3 @@\n ctx\n+a\n+b\n")
		if err != nil {
			t.Fatal(err)
		}
		return f
	}

	// A limit the diff fits in must not report truncation.
	if trimLines(build(t), 10) {
		t.Error("trimLines reported truncation for a file that fits")
	}
	// Zero means unlimited.
	if trimLines(build(t), 0) {
		t.Error("trimLines reported truncation for an unlimited budget")
	}
	// Cutting a hunk reports truncation.
	if !trimLines(build(t), 2) {
		t.Error("trimLines cut a hunk but reported no truncation")
	}
	// Dropping a whole hunk reports truncation too.
	two, err := diff.ParseFilePatch("b.go", "modified",
		"@@ -1,1 +1,2 @@\n ctx\n+a\n@@ -20,1 +21,2 @@\n ctx2\n+b\n")
	if err != nil {
		t.Fatal(err)
	}
	if !trimLines(two, 2) {
		t.Error("trimLines dropped a hunk but reported no truncation")
	}
}

// coverageApp is the minimum App parseFiles needs: bot limits and a logger.
func coverageApp() *App {
	return &App{
		cfg: &config.Config{Bot: config.Bot{MaxFiles: 100, MaxLinesPerFile: 2000}},
		log: discardLogger(),
	}
}

func TestParseFilesCountsCoverage(t *testing.T) {
	a := coverageApp()
	a.cfg.Bot.IgnorePatterns = []string{"*.lock"}
	files := []githubx.ChangedFile{
		{Filename: "a.go", Status: "modified", Patch: "@@ -1,1 +1,2 @@\n ctx\n+added\n"},
		{Filename: "gone.go", Status: "removed"},
		{Filename: "yarn.lock", Status: "modified", Patch: "@@ -1,1 +1,2 @@\n ctx\n+added\n"},
		{Filename: "logo.png", Status: "modified"},                         // no patch: binary
		{Filename: "", Status: "modified", Patch: "@@ -1 +1 @@\n-a\n+b\n"}, // unreadable
	}

	parsed, cov := a.parseFiles(files, config.DefaultRepoConfig())
	if len(parsed) != 1 || parsed[0].Path != "a.go" {
		t.Fatalf("parsed = %+v, want only a.go", parsed)
	}
	if cov.Removed != 1 || cov.Ignored != 1 || cov.Unparsable != 2 || cov.Skipped != 0 {
		t.Fatalf("coverage = %+v, want removed=1 ignored=1 unparsable=2 skipped=0", cov)
	}
	if !cov.Incomplete() {
		t.Fatal("unparsable files must make the coverage incomplete")
	}
}

func TestParseFilesCountsSkippedAndTrimmedLines(t *testing.T) {
	a := coverageApp()
	a.cfg.Bot.MaxFiles = 1
	files := []githubx.ChangedFile{
		{Filename: "a.go", Status: "modified", Patch: "@@ -1,1 +1,2 @@\n ctx\n+added\n"},
		{Filename: "b.go", Status: "modified", Patch: "@@ -1,1 +1,2 @@\n ctx\n+added\n"},
	}
	parsed, cov := a.parseFiles(files, config.DefaultRepoConfig())
	if len(parsed) != 1 || cov.Skipped != 1 {
		t.Fatalf("parsed = %d, coverage = %+v; want 1 parsed and 1 skipped", len(parsed), cov)
	}
	if !cov.Incomplete() {
		t.Fatal("a file dropped by the file limit must make the coverage incomplete")
	}

	// A per-file line cap that cuts a hunk is reported as truncation.
	b := coverageApp()
	b.cfg.Bot.MaxLinesPerFile = 1
	_, cov = b.parseFiles(files[:1], config.DefaultRepoConfig())
	if !cov.LinesTrunc || !cov.Incomplete() {
		t.Fatalf("coverage = %+v, want LinesTrunc and Incomplete", cov)
	}

	// Deleted and ignored files alone do not hide a defect: nothing is left in
	// them to review.
	c := coverageApp()
	c.cfg.Bot.IgnorePatterns = []string{"*.lock"}
	_, cov = c.parseFiles([]githubx.ChangedFile{
		{Filename: "gone.go", Status: "removed"},
		{Filename: "yarn.lock", Status: "modified", Patch: "@@ -1,1 +1,2 @@\n ctx\n+added\n"},
	}, config.DefaultRepoConfig())
	if cov.Removed != 1 || cov.Ignored != 1 {
		t.Fatalf("coverage = %+v, want removed=1 ignored=1", cov)
	}
	if cov.Incomplete() {
		t.Fatalf("coverage = %+v, want complete: deleted and ignored files are not truncation", cov)
	}
}
