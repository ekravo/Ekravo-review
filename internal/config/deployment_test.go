package config

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// readRepoFile reads a file from the repository root. These are static R14
// guards: the build, compose, and release surfaces have no runtime harness, so
// the tests pin the exact properties a later edit would silently undo.
func readRepoFile(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(name)))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return string(data)
}

// TestDockerfileRunsNonRootWithWritableData pins the container contract: the
// image must start as a non-root user and that user must own the data dir.
func TestDockerfileRunsNonRootWithWritableData(t *testing.T) {
	dockerfile := readRepoFile(t, "Dockerfile")

	var users []string
	for _, line := range strings.Split(dockerfile, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && strings.EqualFold(fields[0], "USER") {
			users = append(users, fields[1])
		}
	}
	if len(users) == 0 {
		t.Fatal("Dockerfile has no USER directive; the container would run as root")
	}
	last := users[len(users)-1]
	if last == "root" || last == "0" || last == "0:0" {
		t.Fatalf("final USER = %q, want a non-root uid", last)
	}
	if !strings.Contains(dockerfile, "USER 10001:10001") {
		t.Fatalf("final USER = %q, want the documented 10001:10001", last)
	}

	// The runtime user must own the data directory it is told to write to.
	if !strings.Contains(dockerfile, "chown -R ekravo:ekravo /data") {
		t.Fatal("Dockerfile no longer chowns /data to the runtime user")
	}
	if !strings.Contains(dockerfile, "WORKDIR /data") {
		t.Fatal("Dockerfile no longer works in /data")
	}
	for _, env := range []string{"DB_PATH=/data/", "CONTEXT_CACHE_DIR=/data/"} {
		if !strings.Contains(dockerfile, env) {
			t.Fatalf("Dockerfile no longer writes %s under /data", env)
		}
	}
}

// TestComposePinsListenerAndPersistsData keeps the compose deployment aligned
// with the image: a named data volume plus a listener that a stray .env value
// cannot move off the published port.
func TestComposePinsListenerAndPersistsData(t *testing.T) {
	compose := readRepoFile(t, "docker-compose.yml")

	if !strings.Contains(compose, "- ekravo-data:/data") {
		t.Fatal("docker-compose.yml no longer persists /data in a named volume")
	}
	if !strings.Contains(compose, `ADDR: ":8090"`) {
		t.Fatal("docker-compose.yml no longer pins ADDR to the published port")
	}
	for _, line := range strings.Split(compose, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "user:") && !strings.HasPrefix(trimmed, "#") {
			t.Fatalf("docker-compose.yml overrides the image USER: %s", trimmed)
		}
		if strings.HasPrefix(trimmed, "WEBHOOK_PORT:") {
			t.Fatalf("docker-compose.yml reads WEBHOOK_PORT as an env key: %s", trimmed)
		}
	}
}

// TestWebhookPortReadExactlyOnce pins R14's "one component reads WEBHOOK_PORT":
// a second reader (for example a second listener) would silently split the
// configuration between two ports.
func TestWebhookPortReadExactlyOnce(t *testing.T) {
	root := filepath.Join("..", "..")
	needle := `"WEBHOOK_PORT"`
	found := map[string]int{}

	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if path == root {
				return nil
			}
			if strings.HasPrefix(name, ".") || name == "node_modules" || name == "dist" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if n := strings.Count(string(data), needle); n > 0 {
			rel, relErr := filepath.Rel(root, path)
			if relErr != nil {
				rel = path
			}
			found[rel] = n
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk repository: %v", err)
	}

	total := 0
	for file, n := range found {
		total += n
		if file != filepath.Join("internal", "config", "config.go") {
			t.Fatalf("WEBHOOK_PORT is read in %s, want only internal/config/config.go", file)
		}
	}
	if total != 1 {
		t.Fatalf("WEBHOOK_PORT is read %d times (%v), want exactly once", total, found)
	}
}

var commitSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

// assertWorkflowPinnedAndTimedOut enforces the two invariants every workflow
// must hold: actions are pinned to an immutable commit SHA (never a mutable
// major tag) and every job carries a timeout so a hung step cannot hold a
// runner for the 6-hour default.
func assertWorkflowPinnedAndTimedOut(t *testing.T, name string) {
	t.Helper()
	workflow := readRepoFile(t, name)

	uses := 0
	for _, line := range strings.Split(workflow, "\n") {
		trimmed := strings.TrimSpace(line)
		// Steps are list items, so the reference is `- uses: owner/action@ref`.
		trimmed = strings.TrimPrefix(trimmed, "- ")
		if !strings.HasPrefix(trimmed, "uses:") {
			continue
		}
		uses++
		parts := strings.SplitN(trimmed, "@", 2)
		if len(parts) != 2 {
			t.Fatalf("%s: action has no @ref: %s", name, strings.TrimSpace(line))
		}
		// The trailing `# v7` comment records the mutable tag; only the ref
		// before it is part of the pin.
		ref := strings.Fields(parts[1])
		if len(ref) == 0 || !commitSHA.MatchString(ref[0]) {
			t.Fatalf("%s: action is not pinned to a commit SHA: %s", name, strings.TrimSpace(line))
		}
	}
	if uses == 0 {
		t.Fatalf("%s: no action references found; the pin check would be vacuous", name)
	}

	var parsed struct {
		Jobs map[string]struct {
			TimeoutMinutes *int `yaml:"timeout-minutes"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(workflow), &parsed); err != nil {
		t.Fatalf("parse %s: %v", name, err)
	}
	if len(parsed.Jobs) == 0 {
		t.Fatalf("%s: no jobs found", name)
	}
	for job, cfg := range parsed.Jobs {
		if cfg.TimeoutMinutes == nil {
			t.Fatalf("%s: job %q has no timeout-minutes", name, job)
		}
	}
}

// TestWorkflowsPinActionsAndTimeOutEveryJob applies the release-workflow
// hardening rules to CI as well: a mutable action tag or a job without a
// timeout is the same supply-chain and capacity risk on every workflow.
func TestWorkflowsPinActionsAndTimeOutEveryJob(t *testing.T) {
	for _, name := range []string{".github/workflows/ci.yml", ".github/workflows/release.yml"} {
		assertWorkflowPinnedAndTimedOut(t, name)
	}
}

// TestReleaseWorkflowGatesLatestOnTag pins the release guard: a non-tag run can
// build artifacts but must never move :latest.
func TestReleaseWorkflowGatesLatestOnTag(t *testing.T) {
	workflow := readRepoFile(t, ".github/workflows/release.yml")

	if !strings.Contains(workflow, "Require a tag ref") {
		t.Fatal("release workflow lost the tag-ref guard")
	}
	if !strings.Contains(workflow, "!startsWith(github.ref, 'refs/tags/v')") {
		t.Fatal("release workflow no longer refuses a non-tag ref")
	}

	latestLine := ""
	for _, line := range strings.Split(workflow, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "type=raw,value=latest") {
			latestLine = trimmed
		}
	}
	if latestLine == "" {
		t.Fatal("release workflow no longer publishes a latest tag")
	}
	if !strings.Contains(latestLine, "enable=${{ startsWith(github.ref, 'refs/tags/v') }}") {
		t.Fatalf("latest tag is not gated on a v* tag: %s", latestLine)
	}
}

// TestCIGatesCoverageFuzzAndContainer pins the round-2 CI additions: a coverage
// profile is uploaded, the diff-parser fuzz target gets wall-clock time, and
// the image is actually run instead of only read.
func TestCIGatesCoverageFuzzAndContainer(t *testing.T) {
	ci := readRepoFile(t, ".github/workflows/ci.yml")

	for _, want := range []string{
		"-covermode=atomic -coverprofile=coverage.out ./...",
		"go tool cover -func=coverage.out | tail -1",
		"name: coverage",
		"-run=^$ -fuzz=FuzzParseFilePatch -fuzztime=60s ./internal/diff",
		"docker build -t ekravo-review:ci .",
		"--entrypoint /usr/local/bin/ekravo-review",
		"ekravo-review:ci -check",
		"./scripts/check-links.sh",
	} {
		if !strings.Contains(ci, want) {
			t.Fatalf("ci.yml is missing %q", want)
		}
	}

	// The smoke test is only meaningful if a zero exit is treated as failure.
	if !strings.Contains(ci, "-check succeeded with no credentials") {
		t.Fatal("ci.yml container smoke test does not fail when -check exits 0")
	}
	// A second run of the race suite is what surfaces order-dependent flakes.
	if !strings.Contains(ci, "go test -race -count=2") {
		t.Fatal("ci.yml no longer re-runs the race suite with -count=2")
	}
}

// TestCoverageFloorIsEnforced pins the round-3 fix for the missing coverage
// gate: the script must exist, be executable (CI invokes it directly), and be
// wired into both the workflow and the Makefile target. The stale comment that
// promised a floor "once internal/app has an end-to-end test" must be gone —
// internal/app has one now, so the promise would read as an excuse.
func TestCoverageFloorIsEnforced(t *testing.T) {
	const script = "scripts/check-coverage.sh"

	info, err := os.Stat(filepath.Join("..", "..", filepath.FromSlash(script)))
	if err != nil {
		t.Fatalf("stat %s: %v", script, err)
	}
	if !info.Mode().IsRegular() {
		t.Fatalf("%s is not a regular file", script)
	}
	if info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("%s mode = %v, want an executable bit (CI runs it directly)", script, info.Mode().Perm())
	}

	body := readRepoFile(t, script)
	if !strings.HasPrefix(body, "#!/bin/sh") {
		t.Fatalf("%s does not start with a #!/bin/sh shebang", script)
	}
	// The floor must be configurable and default to the documented 60%.
	if !strings.Contains(body, "${MIN_COVERAGE:-60}") {
		t.Fatalf("%s no longer defaults MIN_COVERAGE to 60", script)
	}

	ci := readRepoFile(t, ".github/workflows/ci.yml")
	if !strings.Contains(ci, "./scripts/check-coverage.sh") {
		t.Fatalf("ci.yml does not run %s", script)
	}
	if strings.Contains(ci, "Coverage is recorded, not enforced") {
		t.Fatal("ci.yml still claims coverage is recorded and not enforced")
	}
	// The gate must consume the profile the step already produced, otherwise
	// the suite runs twice for the same number.
	if !strings.Contains(ci, "./scripts/check-coverage.sh coverage.out") {
		t.Fatal("ci.yml does not pass the coverage profile to the floor script")
	}

	makefile := readRepoFile(t, "Makefile")
	var coverTarget []string
	inCover := false
	for _, line := range strings.Split(makefile, "\n") {
		switch {
		case strings.HasPrefix(line, "cover:"):
			inCover = true
			coverTarget = append(coverTarget, line)
		case inCover && strings.HasPrefix(line, "\t"):
			coverTarget = append(coverTarget, line)
		default:
			inCover = false
		}
	}
	if len(coverTarget) == 0 {
		t.Fatal("Makefile has no cover target")
	}
	if !strings.Contains(strings.Join(coverTarget, "\n"), "./scripts/check-coverage.sh") {
		t.Fatalf("Makefile cover target does not run %s", script)
	}
}

// TestToolchainVersionPinnedAcrossFiles keeps go.mod, the Dockerfile, both
// workflows, and the contributor docs on one Go version; the Dockerfile
// comment promises they all move together.
func TestToolchainVersionPinnedAcrossFiles(t *testing.T) {
	goMod := readRepoFile(t, "go.mod")
	var goVersion string
	for _, line := range strings.Split(goMod, "\n") {
		if strings.HasPrefix(line, "go ") {
			goVersion = strings.TrimSpace(strings.TrimPrefix(line, "go "))
			break
		}
	}
	if goVersion == "" {
		t.Fatal("go.mod has no go directive")
	}
	// The pin lives in the go directive: the go command deletes a `toolchain`
	// line that merely repeats it and refuses to build until it is gone, so
	// one is only present when it names a different toolchain.
	for _, line := range strings.Split(goMod, "\n") {
		if !strings.HasPrefix(line, "toolchain ") {
			continue
		}
		if got := strings.TrimSpace(strings.TrimPrefix(line, "toolchain ")); got != "go"+goVersion {
			t.Fatalf("go.mod toolchain %s disagrees with the go directive go%s", got, goVersion)
		}
	}

	dockerfile := readRepoFile(t, "Dockerfile")
	if !strings.Contains(dockerfile, "FROM golang:"+goVersion+"-alpine") {
		t.Fatalf("Dockerfile does not build with the go.mod toolchain %s", goVersion)
	}
	if strings.Contains(dockerfile, "golang:latest") {
		t.Fatal("Dockerfile uses an unpinned golang:latest image")
	}

	for _, workflow := range []string{".github/workflows/ci.yml", ".github/workflows/release.yml"} {
		if !strings.Contains(readRepoFile(t, workflow), `GO_VERSION: "`+goVersion+`"`) {
			t.Fatalf("%s GO_VERSION does not match go.mod (%s)", workflow, goVersion)
		}
	}

	for _, doc := range []string{"README.md", "CONTRIBUTING.md"} {
		if !strings.Contains(readRepoFile(t, doc), "Go "+goVersion) {
			t.Fatalf("%s does not state Go %s+", doc, goVersion)
		}
	}
}
