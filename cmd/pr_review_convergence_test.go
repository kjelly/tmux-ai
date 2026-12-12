package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/llmore/tmux-ai/internal/ollama"
)

func TestReviewVerdictBlocking(t *testing.T) {
	for _, tc := range []struct {
		severity reviewSeverity
		scope    reviewScope
		want     bool
	}{
		{reviewBlocker, reviewRegression, true},
		{reviewBlocker, reviewEdgeCase, true},
		{reviewMajor, reviewRegression, true},
		{reviewMajor, reviewInScope, true},
		{reviewMajor, reviewEdgeCase, false},
		{reviewMinor, reviewRegression, false},
		{reviewMinor, reviewInScope, false},
		{reviewMinor, reviewEdgeCase, false},
		// An older reviewer, or a malformed classification, keeps blocking.
		{"", "", true},
		{reviewMinor, "", true},
		{"", reviewEdgeCase, true},
		{"trivial", reviewEdgeCase, true},
		{reviewMinor, "cosmetic", true},
	} {
		verdict := draftReadyReview{Severity: tc.severity, Scope: tc.scope}
		if got := verdict.blocking(); got != tc.want {
			t.Errorf("blocking(%q, %q) = %v, want %v", tc.severity, tc.scope, got, tc.want)
		}
	}
}

func TestDraftReadyVerdictClassificationJSON(t *testing.T) {
	var verdict draftReadyReview
	data := `{"pr":104,"head_sha":"h","base_sha":"b","approved":false,"reason":"r","severity":"minor","scope":"edge_case"}`
	if err := json.Unmarshal([]byte(data), &verdict); err != nil || verdict.Severity != reviewMinor || verdict.Scope != reviewEdgeCase || verdict.blocking() {
		t.Fatalf("verdict = %+v, err = %v", verdict, err)
	}
}

func TestFindingFiles(t *testing.T) {
	for _, tc := range []struct {
		reason string
		want   []string
	}{
		{"finding_report.go:111-163 retains 39 of 60; publication.go:226-240 reserves a notice", []string{"finding_report.go", "publication.go"}},
		{"internal/inspect/workers.go:426,446 and :529-536 reuse a receipt; internal/inspect/attempts.go:155 publishes it",
			[]string{"internal/inspect/workers.go", "internal/inspect/attempts.go"}},
		{"attempts.go:92 and again attempts.go:105", []string{"attempts.go"}},
		{"completion is 262,146 bytes at 0.57 confidence, e.g. v1.2", nil},
		{".agent-teams/hufu-pr/evidence/report_plan.go:113 and README.md", []string{".agent-teams/hufu-pr/evidence/report_plan.go", "README.md"}},
		{"", nil},
	} {
		if got := findingFiles(tc.reason); !slices.Equal(got, tc.want) {
			t.Errorf("findingFiles(%q) = %q, want %q", tc.reason, got, tc.want)
		}
	}
}

func TestSharedFindingFiles(t *testing.T) {
	for _, tc := range []struct {
		name, a, b string
		want       []string
	}{
		{"same path", "internal/inspect/attempts.go:78 hides", "internal/inspect/attempts.go:52 merges", []string{"internal/inspect/attempts.go"}},
		{"bare name matches its path", "attempts.go:105 hides", "internal/inspect/attempts.go:46 drops", []string{"internal/inspect/attempts.go"}},
		{"different files", "finding_report.go:349", "publication.go:469 and report_plan.go:113", nil},
		{"same base name in other directories", "cmd/main.go:1", "tools/main.go:1", nil},
		{"no files", "the change is incomplete", "the change is incomplete", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := sharedFindingFiles(tc.a, tc.b); !slices.Equal(got, tc.want) {
				t.Fatalf("sharedFindingFiles = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestBlockingStreak(t *testing.T) {
	round := func(n int, outcome reviewOutcome) reviewRound { return reviewRound{Round: n, Outcome: outcome} }
	for _, tc := range []struct {
		name   string
		rounds []reviewRound
		want   []int
	}{
		{"empty", nil, nil},
		{"only rejections", []reviewRound{round(1, reviewNeedsFix), round(2, reviewNeedsFix)}, []int{1, 2}},
		{"a pass ends the streak", []reviewRound{round(1, reviewNeedsFix), round(2, reviewPassed), round(3, reviewNeedsFix)}, []int{3}},
		{"aborted and changed rounds neither count nor end it",
			[]reviewRound{round(1, reviewNeedsFix), round(2, reviewAborted), round(3, reviewRevisionChanged), round(4, reviewNeedsFix)}, []int{1, 4}},
		{"last round passed", []reviewRound{round(1, reviewNeedsFix), round(2, reviewPassed)}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []int
			for _, r := range blockingStreak(tc.rounds) {
				got = append(got, r.Round)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("streak = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestBlockingCount(t *testing.T) {
	counted := func(n int, outcome reviewOutcome, count int) reviewRound {
		return reviewRound{Round: n, Outcome: outcome, BlockingRounds: &count}
	}
	legacy := func(n int, outcome reviewOutcome) reviewRound { return reviewRound{Round: n, Outcome: outcome} }
	for _, tc := range []struct {
		name   string
		rounds []reviewRound
		want   int
	}{
		{"empty", nil, 0},
		{"the saved count outlives trimmed rounds", []reviewRound{counted(60, reviewNeedsFix, 60)}, 60},
		{"an aborted round carries the count", []reviewRound{counted(7, reviewNeedsFix, 7), counted(8, reviewAborted, 7)}, 7},
		{"a passed round resets it", []reviewRound{counted(7, reviewNeedsFix, 7), counted(8, reviewPassed, 0)}, 0},
		{"rounds saved before the count are counted from history",
			[]reviewRound{legacy(1, reviewNeedsFix), legacy(2, reviewAborted), legacy(3, reviewNeedsFix)}, 2},
		{"a changed finding carries the count", []reviewRound{counted(7, reviewNeedsFix, 7), counted(8, reviewFindingsChanged, 7)}, 7},
		{"history counts no changed finding",
			[]reviewRound{legacy(1, reviewNeedsFix), legacy(2, reviewFindingsChanged), legacy(3, reviewNeedsFix)}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := blockingCount(tc.rounds); got != tc.want {
				t.Fatalf("blockingCount = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestConvergenceAdviceSendsBoundedRounds(t *testing.T) {
	var streak []reviewRound
	for i := 1; i <= maxConvergenceRounds+2; i++ {
		streak = append(streak, reviewRound{Round: i, Head: strings.Repeat("a", 40), Outcome: reviewNeedsFix,
			Severity: reviewMajor, Scope: reviewInScope, Reason: "internal/inspect/attempts.go:1 " + strings.Repeat("x", 1000)})
	}
	var out bytes.Buffer
	var state any
	var question ollama.ChoiceQuestion
	var deadline bool
	advisor := &loopSystemOne{out: &out, choose: func(ctx context.Context, s any, q map[string]ollama.ChoiceQuestion) (map[string]ollama.ChoiceAnswer, error) {
		_, deadline = ctx.Deadline()
		state, question = s, q["advice"]
		confidence := 0.9
		return map[string]ollama.ChoiceAnswer{"advice": {Choice: "repeating", Confidence: &confidence}}, nil
	}}
	advice := advisor.convergence(context.Background(), streak, len(streak))
	if advice.choice != "repeating" || advice.confidence != 0.9 || !deadline {
		t.Fatalf("advice = %+v, deadline = %v", advice, deadline)
	}
	if !reflect.DeepEqual(question, loopQuestion(convergenceInstructions, convergenceCriteria)) {
		t.Fatalf("question = %+v", question)
	}
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	var sent struct {
		ConsecutiveBlockingRounds int
		Rounds                    []convergenceRound
	}
	if err := json.Unmarshal(data, &sent); err != nil {
		t.Fatal(err)
	}
	if sent.ConsecutiveBlockingRounds != maxConvergenceRounds+2 || len(sent.Rounds) != maxConvergenceRounds ||
		sent.Rounds[0].Round != 3 || sent.Rounds[0].SameCodeAsPrevious || !sent.Rounds[1].SameCodeAsPrevious ||
		len(sent.Rounds[1].Finding) > 600 || !slices.Equal(sent.Rounds[1].Files, []string{"internal/inspect/attempts.go"}) {
		t.Fatalf("state = %+v", sent)
	}
	if !strings.Contains(out.String(), "PR review rounds 1-8: System One repeating (0.90)") {
		t.Fatalf("advice not printed: %q", &out)
	}
}

func TestConvergenceAdviceIgnoresModelFailure(t *testing.T) {
	advisor := &loopSystemOne{out: &bytes.Buffer{}, choose: func(ctx context.Context, _ any, _ map[string]ollama.ChoiceQuestion) (map[string]ollama.ChoiceAnswer, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if advice := advisor.convergence(ctx, []reviewRound{{Round: 1}}, 1); advice != (loopAdvice{}) {
		t.Fatalf("advice = %+v", advice)
	}
}

// The evaluation cases must ask the model exactly what the runner asks.
func TestConvergenceEvalCasesMatchRunnerQuestion(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "examples", "systemone-loop-advice-cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Suites map[string]struct {
			Questions map[string]struct {
				Type         string            `json:"type"`
				Instructions string            `json:"instructions"`
				Criteria     map[string]string `json:"criteria"`
			} `json:"questions"`
			Cases []struct {
				ID       string          `json:"id"`
				Expected json.RawMessage `json:"expected"`
				State    json.RawMessage `json:"state"`
			} `json:"cases"`
		} `json:"suites"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatal(err)
	}
	suite, ok := file.Suites["convergence"]
	if !ok {
		t.Fatal("no convergence suite")
	}
	want := loopQuestion(convergenceInstructions, convergenceCriteria)
	got := suite.Questions["advice"]
	if got.Type != "choice" || got.Instructions != want.Instructions || !reflect.DeepEqual(got.Criteria, want.Criteria) {
		t.Fatalf("suite question = %+v, runner asks %+v", got, want)
	}
	seen := map[string]bool{}
	for _, c := range suite.Cases {
		var expected string
		if err := json.Unmarshal(c.Expected, &expected); err != nil {
			t.Fatalf("case %s: expected = %s", c.ID, c.Expected)
		}
		seen[expected] = true
		var state struct {
			ConsecutiveBlockingRounds int
			Rounds                    []convergenceRound
		}
		if err := json.Unmarshal(c.State, &state); err != nil || state.ConsecutiveBlockingRounds < minConvergenceRounds || len(state.Rounds) == 0 {
			t.Errorf("case %s: state = %+v, %v", c.ID, state, err)
		}
	}
	for choice := range convergenceCriteria {
		if !seen[choice] {
			t.Errorf("no case expects %q", choice)
		}
	}
}

// Rounds 6 to 8 of #83: an approval invalidated by a newer finding is not a
// blocking review. Every reader of the review rounds must treat it so, not
// only the one a finding happened to name.
func TestFindingsChangedIsNotABlockingReview(t *testing.T) {
	const head, base = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	rejected := func(reason string) reviewRound {
		return reviewRound{Head: head, Base: base, Outcome: reviewNeedsFix, ReviewerRejected: true, Reason: reason, Next: "fix"}
	}
	changed := reviewRound{Head: head, Base: base, Outcome: reviewFindingsChanged,
		Reason: "PR #104 has findings newer than its reviewed Draft candidate; cmd/a.go", Next: "address the newer finding"}
	for _, tc := range []struct {
		name         string
		rounds       []reviewRound
		wantCount    int
		wantStreak   int
		wantRepeated bool
		wantHint     bool
	}{
		{name: "a changed finding alone", rounds: []reviewRound{changed}},
		{name: "a changed finding between rejections keeps the streak",
			rounds: []reviewRound{rejected("cmd/a.go:1 one"), changed, rejected("cmd/b.go:2 two")}, wantCount: 2, wantStreak: 2},
		{name: "a changed finding after a rejection is no repeat of its code",
			rounds: []reviewRound{rejected("cmd/a.go:1 one"), changed}, wantCount: 1, wantStreak: 1},
		{name: "two changed findings in a row are no blocking streak",
			rounds: []reviewRound{changed, changed}, wantRepeated: true},
		{name: "rejections in the same code still repeat",
			rounds: []reviewRound{rejected("cmd/a.go:1 one"), rejected("cmd/a.go:9 two")}, wantCount: 2, wantStreak: 2, wantRepeated: true, wantHint: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			gate, err := newDraftReadyGate("https://github.com/owner/repo/pull/104", 104)
			if err != nil {
				t.Fatal(err)
			}
			for _, round := range tc.rounds {
				if err := gate.recordReviewRound(round, nil); err != nil {
					t.Fatal(err)
				}
			}
			rounds, err := gate.reviewRounds()
			if err != nil {
				t.Fatal(err)
			}
			last := rounds[len(rounds)-1]
			if got := blockingCount(rounds); got != tc.wantCount {
				t.Errorf("blockingCount = %d, want %d", got, tc.wantCount)
			}
			if got := len(blockingStreak(rounds)); got != tc.wantStreak {
				t.Errorf("streak = %d, want %d", got, tc.wantStreak)
			}
			if last.Repeated != tc.wantRepeated {
				t.Errorf("repeated = %v, want %v", last.Repeated, tc.wantRepeated)
			}
			if last.Outcome == reviewFindingsChanged && strings.Contains(last.Next, "same code") {
				t.Errorf("a changed finding got repair advice: %q", last.Next)
			}
			hint, err := gate.repairHint()
			if err != nil || (hint != "") != tc.wantHint {
				t.Errorf("repair hint = %q, %v; want hint %v", hint, err, tc.wantHint)
			}
			gate.maxReviewRounds = 1
			if exhausted := gate.reviewRoundsExhausted() != nil; exhausted != (tc.wantCount >= 1) {
				t.Errorf("limit 1 exhausted = %v with %d blocking rounds", exhausted, tc.wantCount)
			}
			if last.Outcome == reviewFindingsChanged {
				if status := last.evidenceStatus(head, base); !strings.Contains(status, "review this HEAD again") {
					t.Errorf("status = %q", status)
				}
				submission, err := gate.rejectedSubmission(draftReadyCandidate{PR: 104, Head: head, Base: base}, "", last.Submission, [32]byte{})
				if err != nil || submission != nil {
					t.Errorf("a changed finding was reused as a rejection: %+v, %v", submission, err)
				}
			}
		})
	}
}

// PR #81 repaired the same code for 24 rounds: a reminder at two rounds was
// advice the Draft agent passed over. At scopeCheckRounds it must decide on
// the scope first, once per streak.
func TestRepairHintScopeCheck(t *testing.T) {
	const head, base = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	rejected := func(reason string) reviewRound {
		return reviewRound{Head: head, Base: base, Outcome: reviewNeedsFix, ReviewerRejected: true, Reason: reason, Next: "fix"}
	}
	passed := reviewRound{Head: head, Base: base, Outcome: reviewPassed, Reason: "ok", Next: "ready"}
	for _, tc := range []struct {
		name       string
		reasons    []reviewRound
		wantHint   bool
		wantScope  bool
		wantPrefix string
	}{
		{name: "one rejection", reasons: []reviewRound{rejected("cmd/a.go:1 one")}},
		{name: "two rejections in different code", reasons: []reviewRound{rejected("cmd/a.go:1 one"), rejected("cmd/b.go:2 two")}},
		{name: "two rejections in the same code remind", reasons: []reviewRound{rejected("cmd/a.go:1 one"), rejected("cmd/a.go:9 two")},
			wantHint: true, wantPrefix: "The last 2 independent reviews"},
		{name: "three rejections in the same code require a scope decision",
			reasons:  []reviewRound{rejected("cmd/a.go:1 one"), rejected("cmd/a.go:9 and cmd/b.go:3 two"), rejected("cmd/b.go:7 three")},
			wantHint: true, wantScope: true, wantPrefix: "The last 3 independent reviews each found a new defect in the same code (cmd/b.go)"},
		{name: "a rejection in other code breaks the streak",
			reasons:  []reviewRound{rejected("cmd/a.go:1 one"), rejected("cmd/c.go:2 two"), rejected("cmd/a.go:9 three")},
			wantHint: false},
		{name: "aborted and revision-changed rounds neither count nor break the streak",
			reasons: []reviewRound{rejected("cmd/a.go:1 one"), {Head: head, Base: base, Outcome: reviewAborted, Reason: "reviewer exited", Next: "retry"},
				rejected("cmd/a.go:2 two"), {Head: head, Base: base, Outcome: reviewRevisionChanged, Reason: "HEAD moved", Next: "retry"}, rejected("cmd/a.go:3 three")},
			wantHint: true, wantScope: true, wantPrefix: "The last 3 independent reviews each found a new defect in the same code (cmd/a.go)"},
		{name: "a passed review breaks the streak",
			reasons:  []reviewRound{rejected("cmd/a.go:1 one"), rejected("cmd/a.go:2 two"), passed, rejected("cmd/a.go:3 three"), rejected("cmd/a.go:4 four")},
			wantHint: true, wantPrefix: "The last 2 independent reviews"},
		{name: "after the scope check the reminder returns",
			reasons:  []reviewRound{rejected("cmd/a.go:1 one"), rejected("cmd/a.go:2 two"), rejected("cmd/a.go:3 three"), rejected("cmd/a.go:4 four")},
			wantHint: true, wantPrefix: "The last 4 independent reviews"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			gate, err := newDraftReadyGate("https://github.com/owner/repo/pull/104", 104)
			if err != nil {
				t.Fatal(err)
			}
			for _, round := range tc.reasons {
				if err := gate.recordReviewRound(round, nil); err != nil {
					t.Fatal(err)
				}
			}
			hint, err := gate.repairHint()
			if err != nil {
				t.Fatal(err)
			}
			if (hint != "") != tc.wantHint {
				t.Fatalf("hint = %q, want hint %v", hint, tc.wantHint)
			}
			if strings.Contains(hint, "Scope check:") != tc.wantScope {
				t.Fatalf("hint = %q, want scope check %v", hint, tc.wantScope)
			}
			if !strings.HasPrefix(strings.TrimSpace(hint), tc.wantPrefix) {
				t.Fatalf("hint = %q, want prefix %q", hint, tc.wantPrefix)
			}
			if tc.wantScope {
				for _, want := range []string{"\"Scope proposal:\"", "blocker report", "PR description already records a person's scope decision"} {
					if !strings.Contains(hint, want) {
						t.Errorf("scope check lacks %q: %q", want, hint)
					}
				}
			}
		})
	}
}

// #82: a problem the live base already has, which a person chose to track in
// another issue, is a follow-up once the reviewer records the comparison at
// both revisions; without the comparison or when the HEAD makes it worse, it
// is classified as usual.
func TestReviewSeverityNoticeLeavesTrackedBaseProblemsToFollowUps(t *testing.T) {
	for _, want := range []string{
		"reproduces the same way on the live base is not a regression",
		"records a person's decision to track it in another issue, classify it as edge_case",
		"its result at the HEAD and at the live base SHA, and the tracking issue",
		"Without that comparison, or when the HEAD makes it worse, classify it as usual",
	} {
		if !strings.Contains(reviewSeverityNotice, want) {
			t.Errorf("review notice lacks %q", want)
		}
	}
	// The #78 round 14 finding, reported under this rule, is recorded as a
	// follow-up instead of holding the Draft.
	verdict := draftReadyReview{Reason: "System One stale diagnosis reproduces at HEAD b6d5d1c and base 8122e5b alike; tracked in #79", Severity: reviewMajor, Scope: reviewEdgeCase}
	if verdict.blocking() {
		t.Fatal("a tracked problem of the live base holds the Draft")
	}
}
