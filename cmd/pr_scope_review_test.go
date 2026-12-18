package cmd

import (
	"strings"
	"testing"
)

func TestScopeVerdictValid(t *testing.T) {
	const head = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	plan := &redesignPlan{RootCause: "late update", Owner: "runner", Repair: "record before dispatch"}
	for _, tc := range []struct {
		name    string
		verdict scopeVerdict
		want    bool
	}{
		{name: "narrow", verdict: scopeVerdict{PR: 7, Head: head, Decision: scopeNarrow, Reason: "Remove the cache"}, want: true},
		{name: "keep", verdict: scopeVerdict{PR: 7, Head: head, Decision: scopeKeep, Reason: "Issue 7 requires it"}, want: true},
		{name: "redesign", verdict: scopeVerdict{PR: 7, Head: head, Decision: scopeRedesign, Reason: "lost state", Redesign: plan}, want: true},
		{name: "insufficient evidence", verdict: scopeVerdict{PR: 7, Head: head, Decision: scopeInsufficient, Reason: "missing trace"}, want: true},
		{name: "missing plan", verdict: scopeVerdict{PR: 7, Head: head, Decision: scopeRedesign, Reason: "lost state"}},
		{name: "missing owner", verdict: scopeVerdict{PR: 7, Head: head, Decision: scopeRedesign, Reason: "lost state", Redesign: &redesignPlan{RootCause: "late update", Repair: "record first"}}},
		{name: "multiline plan", verdict: scopeVerdict{PR: 7, Head: head, Decision: scopeRedesign, Reason: "lost state", Redesign: &redesignPlan{RootCause: "late update", Owner: "runner", Repair: "record\nfirst"}}},
		{name: "conflicting plan", verdict: scopeVerdict{PR: 7, Head: head, Decision: scopeKeep, Reason: "required", Redesign: plan}},
		{name: "another PR", verdict: scopeVerdict{PR: 8, Head: head, Decision: scopeKeep, Reason: "x"}},
		{name: "another HEAD", verdict: scopeVerdict{PR: 7, Head: "ffff", Decision: scopeKeep, Reason: "x"}},
		{name: "unknown decision", verdict: scopeVerdict{PR: 7, Head: head, Decision: "split", Reason: "x"}},
		{name: "empty reason", verdict: scopeVerdict{PR: 7, Head: head, Decision: scopeKeep, Reason: "  "}},
		{name: "multi-line reason", verdict: scopeVerdict{PR: 7, Head: head, Decision: scopeNarrow, Reason: "one\ntwo"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.verdict.valid(7, head); got != tc.want {
				t.Fatalf("valid = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestScopeReviewPromptIsReadOnlyAndNamesItsReport(t *testing.T) {
	streak := []reviewRound{
		{Round: 4, PR: 7, Head: "aaaa", Reason: "cmd/a.go:1 one"},
		{Round: 5, PR: 7, Head: "bbbb", Reason: "cmd/a.go:2 two"},
		{Round: 6, PR: 7, Head: "cccc", Base: "dddd", Reason: "cmd/a.go:3 three"},
	}
	prompt := scopeReviewPrompt("https://github.com/o/r/pull/7", streak[2], streak, "/tmp/x/scope.json")
	for _, want := range []string{
		"Only review. Do not modify files", `"/tmp/x/scope.json"`, `"head_sha":"cccc"`, "live base dddd",
		"software architect", "keep, redesign, narrow or insufficient_evidence", `"root_cause"`, `"owner"`, `"repair"`, "linked issue", "round 4 at HEAD aaaa: cmd/a.go:1 one", "round 6 at HEAD cccc: cmd/a.go:3 three",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt lacks %q:\n%s", want, prompt)
		}
	}
}
