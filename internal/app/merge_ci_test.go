package app

// CI-aware auto-merge tests. R-29 requires the head SHA's combined status and
// check runs to be green before the bot merges: a red or still-running pipeline
// must block, and the verdict must be cached per SHA so one merge decision does
// not hammer the GitHub API.

import (
	"context"
	"testing"
	"time"

	"github.com/ekravo/Ekravo-review/v2/internal/config"
	"github.com/ekravo/Ekravo-review/v2/internal/githubx"
	"github.com/ekravo/Ekravo-review/v2/internal/review"
)

// TestAutoMergeRequiresGreenCI covers the strict gate: only a reported success
// merges. A repository with no CI reports none, which is absence of evidence
// rather than a pass, so it must not merge either.
func TestAutoMergeRequiresGreenCI(t *testing.T) {
	cases := []struct {
		name string
		ci   string
		want int
	}{
		{"green CI merges", "success", 1},
		{"red CI blocks the merge", "failure", 0},
		{"pending CI blocks the merge", "pending", 0},
		{"no CI configured blocks the merge", "none", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newReviewFixture(t)
			f.app.cfg.Bot.AutoMerge = true
			f.gh.setCI(tc.ci)

			if err := f.app.ReviewPR(context.Background(), testRepo, testPR, false); err != nil {
				t.Fatalf("ReviewPR: %v", err)
			}
			_, _, _, merges, _ := f.snapshot()
			if merges != tc.want {
				t.Fatalf("merges = %d, want %d with CI state %q", merges, tc.want, tc.ci)
			}
		})
	}
}

func TestAutoMergeBlocksOnFailingCheckRun(t *testing.T) {
	f := newReviewFixture(t)
	f.app.cfg.Bot.AutoMerge = true
	// The commit status API reports nothing, but an Actions check run failed.
	f.gh.setCI("none", map[string]string{
		"name": "build", "status": "completed", "conclusion": "failure",
	})

	if err := f.app.ReviewPR(context.Background(), testRepo, testPR, false); err != nil {
		t.Fatalf("ReviewPR: %v", err)
	}
	if _, _, _, merges, _ := f.snapshot(); merges != 0 {
		t.Fatalf("merges = %d, want 0 for a failing check run", merges)
	}
}

func TestAutoMergeSkipsWhenCICannotBeRead(t *testing.T) {
	f := newReviewFixture(t)
	f.app.cfg.Bot.AutoMerge = true
	// An unreachable GitHub means the verdict is unknown: fail closed.
	f.app.gh = mustClient(t, "http://127.0.0.1:1")

	if f.app.maybeAutoMerge(context.Background(), testRepo, f.gh.pr,
		review.Verdict{Decision: "approve"}, false) {
		t.Fatal("auto-merge proceeded without a readable CI verdict")
	}
	if _, _, _, merges, _ := f.snapshot(); merges != 0 {
		t.Fatalf("merges = %d, want 0", merges)
	}
}

func TestAutoMergeCachesCIStatusPerSHA(t *testing.T) {
	f := newReviewFixture(t)
	f.app.cfg.Bot.AutoMerge = true
	verdict := review.Verdict{Decision: "approve"}

	for i := 0; i < 2; i++ {
		if !f.app.maybeAutoMerge(context.Background(), testRepo, f.gh.pr, verdict, false) {
			t.Fatalf("merge decision %d did not merge a clean, green PR", i+1)
		}
	}
	if _, ciCalls := f.gh.counts(); ciCalls != 1 {
		t.Fatalf("CI status fetched %d times for one head SHA, want 1 (cached)", ciCalls)
	}
}

func TestCIGateExpiresAndReuses(t *testing.T) {
	gate := newCIGate(50 * time.Millisecond)
	now := time.Now()
	gate.now = func() time.Time { return now }

	if _, ok := gate.get("o/r@abc"); ok {
		t.Fatal("empty gate returned an entry")
	}
	gate.put("o/r@abc", githubx.CIStatus{State: githubx.CIStateSuccess})
	got, ok := gate.get("o/r@abc")
	if !ok || got.State != githubx.CIStateSuccess {
		t.Fatalf("get = %+v, %v; want the cached success verdict", got, ok)
	}
	if gate.len() != 1 {
		t.Fatalf("gate holds %d entries, want 1", gate.len())
	}

	now = now.Add(100 * time.Millisecond)
	if _, ok := gate.get("o/r@abc"); ok {
		t.Fatal("expired verdict was still returned")
	}
	if gate.len() != 0 {
		t.Fatalf("expired entry was not dropped: %d entries", gate.len())
	}

	// A nil gate must be safe: an App built by hand has none.
	var nilGate *ciGate
	if _, ok := nilGate.get("k"); ok {
		t.Fatal("nil gate returned an entry")
	}
	nilGate.put("k", githubx.CIStatus{})
}

func TestHeadCIFetchesOncePerSHA(t *testing.T) {
	f := newReviewFixture(t)
	gate := newCIGate(time.Minute)

	for i := 0; i < 3; i++ {
		status, err := f.app.headCI(context.Background(), gate, testRepo, testSHA)
		if err != nil {
			t.Fatalf("headCI: %v", err)
		}
		if status.State != githubx.CIStateSuccess {
			t.Fatalf("state = %q, want success", status.State)
		}
	}
	if _, ciCalls := f.gh.counts(); ciCalls != 1 {
		t.Fatalf("CI status fetched %d times, want 1", ciCalls)
	}
}

// mustClient builds a GitHub client pointed at baseURL.
func mustClient(t *testing.T, baseURL string) *githubx.Client {
	t.Helper()
	client, err := githubx.New(config.GitHub{Token: "t", BaseURL: baseURL})
	if err != nil {
		t.Fatalf("githubx.New: %v", err)
	}
	return client
}
