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
