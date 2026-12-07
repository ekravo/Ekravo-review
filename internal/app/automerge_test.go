package app

import (
	"testing"

	"github.com/ekravo/Ekravo-review/v2/internal/githubx"
	"github.com/ekravo/Ekravo-review/v2/internal/review"
)

func TestAutoMergeEligible(t *testing.T) {
	approve := review.Verdict{Decision: "approve"}
	changes := review.Verdict{Decision: "changes"}
	cases := []struct {
		name    string
		verdict review.Verdict
		partial bool
		want    bool
	}{
		{"complete approval", approve, false, true},
		{"partial approval", approve, true, false},
		{"findings", changes, false, false},
		{"partial findings", changes, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := autoMergeEligible(tc.verdict, tc.partial); got != tc.want {
				t.Fatalf("autoMergeEligible = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCanAutoMerge(t *testing.T) {
	yes, no := true, false
	newPR := func() *githubx.PullRequest {
		pr := &githubx.PullRequest{State: "open", Mergeable: &yes, MergeableState: "clean"}
		pr.Head.SHA = "abc"
		return pr
	}

	cases := []struct {
		name   string
		mutate func(*githubx.PullRequest)
		sha    string
		ci     githubx.CIState
		want   bool
	}{
		{"clean approved PR with green CI", func(*githubx.PullRequest) {}, "abc", githubx.CIStateSuccess, true},
		{"no CI configured is not mergeable", func(*githubx.PullRequest) {}, "abc", githubx.CIStateNone, false},
		{"red CI", func(*githubx.PullRequest) {}, "abc", githubx.CIStateFailure, false},
		{"pending CI", func(*githubx.PullRequest) {}, "abc", githubx.CIStatePending, false},
		{"unknown CI state", func(*githubx.PullRequest) {}, "abc", githubx.CIState("bogus"), false},
		{"closed", func(p *githubx.PullRequest) { p.State = "closed" }, "abc", githubx.CIStateSuccess, false},
		{"draft", func(p *githubx.PullRequest) { p.Draft = true }, "abc", githubx.CIStateSuccess, false},
		{"sha changed", func(*githubx.PullRequest) {}, "def", githubx.CIStateSuccess, false},
		{"mergeable false", func(p *githubx.PullRequest) { p.Mergeable = &no }, "abc", githubx.CIStateSuccess, false},
		{"mergeability unknown", func(p *githubx.PullRequest) { p.Mergeable = nil }, "abc", githubx.CIStateSuccess, false},
		{"checks pending", func(p *githubx.PullRequest) { p.MergeableState = "unstable" }, "abc", githubx.CIStateSuccess, false},
		{"blocked", func(p *githubx.PullRequest) { p.MergeableState = "blocked" }, "abc", githubx.CIStateSuccess, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pr := newPR()
			tc.mutate(pr)
			if got := canAutoMerge(pr, tc.sha, tc.ci); got != tc.want {
				t.Fatalf("canAutoMerge = %v, want %v", got, tc.want)
			}
		})
	}

	if canAutoMerge(nil, "abc", githubx.CIStateSuccess) {
		t.Fatal("canAutoMerge(nil) = true, want false")
	}
}

// TestCIAllowsMerge pins the strict gate (R-29): only an explicit success
// permits a merge. A repository that reports no CI is not mergeable either, so
// auto-merge can never run on a commit no CI has verified.
func TestCIAllowsMerge(t *testing.T) {
	cases := map[githubx.CIState]bool{
		githubx.CIStateSuccess:        true,
		githubx.CIStateNone:           false,
		githubx.CIStatePending:        false,
		githubx.CIStateFailure:        false,
		githubx.CIState("unexpected"): false,
		githubx.CIState(""):           false,
	}
	for state, want := range cases {
		if got := ciAllowsMerge(state); got != want {
			t.Fatalf("ciAllowsMerge(%q) = %v, want %v", state, got, want)
		}
	}
}
