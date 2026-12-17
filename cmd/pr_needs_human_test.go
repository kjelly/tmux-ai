package cmd

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/llmore/tmux-ai/internal/tmux"
)

// fakeLabelGH installs a gh that answers label lookups with labels, logs every
// call to the returned file and fails the commands named in fail.
func fakeLabelGH(t *testing.T, labels string, fail ...string) string {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "calls.log")
	script := `#!/bin/sh
printf '%s %s\n' "$1" "$2" >> "` + log + `"
case "$1 $2" in
`
	for _, command := range fail {
		script += "  '" + command + "') echo 'failed' >&2; exit 1 ;;\n"
	}
	script += `  'pr view') printf '%s' '{"labels":[` + labels + `]}' ;;
  *) ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return log
}

func ghCalls(t *testing.T, log string) []string {
	t.Helper()
	data, err := os.ReadFile(log)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var calls []string
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if fields := strings.Fields(line); len(fields) >= 2 {
			calls = append(calls, fields[0]+" "+fields[1])
		}
	}
	return calls
}

func TestFlagForPerson(t *testing.T) {
	escalation := &reviewEscalation{pr: 7, rounds: 6, record: "/state/review-rounds.json", limit: true,
		cause: "--max-review-rounds 6 is reached", finding: "cmd/a.go:1 still fails"}
	blocker := &prAgentBlocker{pr: 7, agent: "Draft", pane: "%3", head: strings.Repeat("a", 40), reason: "choose (a) or (b)"}
	for _, tc := range []struct {
		name      string
		stop      personStop
		label     string
		labels    string
		fail      []string
		wantCalls []string
		wantErr   string
	}{
		{name: "an agent blocker gets a comment and the label", stop: blocker, label: "needs-human",
			wantCalls: []string{"pr view", "pr comment", "label create", "pr edit"}},
		{name: "a labeled PR gets no second blocker comment", stop: blocker, label: "needs-human", labels: `{"name":"needs-human"}`,
			wantCalls: []string{"pr view"}},
		{name: "an unlabeled PR gets a comment and the label", label: "needs-human",
			wantCalls: []string{"pr view", "pr comment", "label create", "pr edit"}},
		{name: "a labeled PR gets no second comment", label: "needs-human", labels: `{"name":"Needs-Human"}`,
			wantCalls: []string{"pr view"}},
		{name: "an existing label is reused", label: "needs-human", fail: []string{"label create"},
			wantCalls: []string{"pr view", "pr comment", "label create", "pr edit"}},
		{name: "a failed label is reported", label: "needs-human", fail: []string{"pr edit"},
			wantCalls: []string{"pr view", "pr comment", "label create", "pr edit"}, wantErr: `label PR #7 "needs-human"`},
		{name: "a failed comment adds no label", label: "needs-human", fail: []string{"pr comment"},
			wantCalls: []string{"pr view", "pr comment"}, wantErr: "comment on PR #7"},
		{name: "an empty label disables flagging", label: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := fakeLabelGH(t, tc.labels, tc.fail...)
			stop := tc.stop
			if stop == nil {
				stop = escalation
			}
			err := flagForPerson(context.Background(), prLoopOptions{Repo: "owner/repo", NeedsHumanLabel: tc.label}, 7, stop)
			if (err != nil) != (tc.wantErr != "") || (err != nil && !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
			if got := ghCalls(t, log); strings.Join(got, ",") != strings.Join(tc.wantCalls, ",") {
				t.Fatalf("calls = %v, want %v", got, tc.wantCalls)
			}
		})
	}
}

func TestNeedsHumanComment(t *testing.T) {
	for _, tc := range []struct {
		name       string
		escalation reviewEscalation
		blocker    *prAgentBlocker
		want       []string
		absent     []string
	}{
		{name: "an agent blocker asks for a recorded decision",
			blocker: &prAgentBlocker{pr: 78, agent: "Draft", pane: "%3", head: strings.Repeat("b", 40), reason: "choose (a) or (b)"},
			want: []string{"PR #78", "Draft agent reported a blocker", "`" + strings.Repeat("b", 40) + "`", "choose (a) or (b)",
				"PR description", "remove the `needs-human` label", "without `--observe`", "new task"},
			absent: []string{"--max-review-rounds", "with `--observe`"}},
		{name: "a Ready agent blocker reruns without observe",
			blocker: &prAgentBlocker{pr: 78, agent: "Ready", pane: "%4", head: strings.Repeat("c", 40), reason: "merge refused"},
			want:    []string{"Ready agent reported a blocker", "merge refused", "remove the `needs-human` label", "without `--observe`", "new task"},
			absent:  []string{"with `--observe`", "--max-review-rounds"}},
		{name: "the round limit asks for a higher limit",
			escalation: reviewEscalation{pr: 7, rounds: 6, record: "/r.json", limit: true, cause: "--max-review-rounds 6 is reached", finding: "cmd/a.go:1 fails"},
			want:       []string{"PR #7", "--max-review-rounds 6 is reached", "rounds: 6", "cmd/a.go:1 fails", "`/r.json`", "Remove the `needs-human` label", "higher `--max-review-rounds`"}},
		{name: "System One asks only for the label",
			escalation: reviewEscalation{pr: 7, rounds: 3, record: "/r.json", cause: "System One judged the review rounds as repeating"},
			want:       []string{"repeating", "(not recorded)", "Remove the `needs-human` label to let pr-loop or issue-loop continue"},
			absent:     []string{"--max-review-rounds"}},
		{name: "a long finding is cut",
			escalation: reviewEscalation{pr: 7, finding: strings.Repeat("x", maxNeedsHumanFinding+50)},
			want:       []string{strings.Repeat("x", maxNeedsHumanFinding) + "…"},
			absent:     []string{strings.Repeat("x", maxNeedsHumanFinding+1)}},
		{name: "a long finding is cut by character, not byte",
			escalation: reviewEscalation{pr: 7, finding: strings.Repeat("審", maxNeedsHumanFinding+50)},
			want:       []string{strings.Repeat("審", maxNeedsHumanFinding) + "…"},
			absent:     []string{strings.Repeat("審", maxNeedsHumanFinding+1)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stop personStop = &tc.escalation
			if tc.blocker != nil {
				stop = tc.blocker
			}
			body := stop.personComment("needs-human")
			if !utf8.ValidString(body) {
				t.Errorf("comment is not valid UTF-8:\n%s", body)
			}
			for _, want := range tc.want {
				if !strings.Contains(body, want) {
					t.Errorf("comment lacks %q:\n%s", want, body)
				}
			}
			for _, absent := range tc.absent {
				if strings.Contains(body, absent) {
					t.Errorf("comment has %q:\n%s", absent, body)
				}
			}
		})
	}
}

func TestPausedForPerson(t *testing.T) {
	for _, tc := range []struct {
		name, label, labels string
		fail                []string
		want                bool
		wantOut             string
	}{
		{name: "a labeled PR is paused", label: "needs-human", labels: `{"name":"bug"},{"name":"needs-human"}`, want: true, wantOut: "Remove the label"},
		{name: "an unlabeled PR continues", label: "needs-human", labels: `{"name":"bug"}`},
		{name: "a failed lookup continues", label: "needs-human", fail: []string{"pr view"}, wantOut: "could not check label"},
		{name: "an empty label never pauses", label: "", labels: `{"name":"needs-human"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := fakeLabelGH(t, tc.labels, tc.fail...)
			var out bytes.Buffer
			if got := pausedForPerson(context.Background(), prLoopOptions{NeedsHumanLabel: tc.label}, 7, &out); got != tc.want {
				t.Fatalf("paused = %v, want %v", got, tc.want)
			}
			if !strings.Contains(out.String(), tc.wantOut) {
				t.Fatalf("output = %q, want %q", &out, tc.wantOut)
			}
			if tc.label == "" && len(ghCalls(t, log)) != 0 {
				t.Fatalf("a disabled label queried GitHub: %v", ghCalls(t, log))
			}
		})
	}
}

func TestCheckPersonPause(t *testing.T) {
	for _, tc := range []struct {
		name, label, labels string
		dryRun              bool
		fail                []string
		wantPause           bool
		wantOut             string
		wantCalls           []string
	}{
		{name: "a label added during the run pauses without a comment", label: "needs-human", labels: `{"name":"Needs-Human"}`,
			wantPause: true, wantCalls: []string{"pr view"}},
		{name: "an unlabeled PR continues", label: "needs-human", labels: `{"name":"bug"}`, wantCalls: []string{"pr view"}},
		{name: "a failed lookup continues", label: "needs-human", fail: []string{"pr view"},
			wantOut: "could not check label", wantCalls: []string{"pr view"}},
		{name: "a disabled label never queries", label: "", labels: `{"name":"needs-human"}`},
		{name: "a dry run never queries", label: "needs-human", labels: `{"name":"needs-human"}`, dryRun: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := fakeLabelGH(t, tc.labels, tc.fail...)
			var out bytes.Buffer
			err := checkPersonPause(context.Background(), prLoopOptions{NeedsHumanLabel: tc.label, DryRun: tc.dryRun}, 7, &out)
			var pause *personPause
			if got := errors.As(err, &pause); got != tc.wantPause {
				t.Fatalf("paused = %v (%v), want %v", got, err, tc.wantPause)
			}
			if !tc.wantPause && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !strings.Contains(out.String(), tc.wantOut) {
				t.Fatalf("output = %q, want %q", &out, tc.wantOut)
			}
			if calls := ghCalls(t, log); !slices.Equal(calls, tc.wantCalls) {
				t.Fatalf("gh calls = %v, want %v", calls, tc.wantCalls)
			}
			var stop personStop
			if errors.As(err, &stop) {
				t.Fatal("a person's pause must not comment on or label the PR again")
			}
		})
	}
}

// A pause stops the runner before it sends anything, so it is not reported
// as a partial prompt delivery.
func TestPRLoopReportsPersonPauseAsIs(t *testing.T) {
	o := testPRLoopOptions()
	o.StablePolls = 1
	pause := &personPause{pr: 333, label: "needs-human"}
	err := runPRLoop(context.Background(), o,
		func(context.Context, string, int) (prPhase, error) { return prDraft, nil },
		func(context.Context, prPhase, string) error { return pause },
		nil, nil, nil, nil, func(context.Context, time.Duration) error { return nil }, time.Now, io.Discard)
	if err != pause {
		t.Fatalf("err = %v, want the pause unchanged", err)
	}
}

func TestNeedsHumanLabelValidation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		options prLoopOptions
		wantErr string
	}{
		{name: "the default label", options: prLoopOptions{NeedsHumanLabel: defaultNeedsHumanLabel}},
		{name: "disabled", options: prLoopOptions{}},
		{name: "the merge queue label", options: prLoopOptions{NeedsHumanLabel: "merge-queue"}, wantErr: "non-queue label"},
		{name: "surrounding whitespace", options: prLoopOptions{NeedsHumanLabel: " needs-human"}, wantErr: "non-queue label"},
		{name: "the manual merge label", options: prLoopOptions{NeedsHumanLabel: "ship", ReadyToMergeLabel: "Ship"}, wantErr: "must differ"},
		{name: "the close label", options: prLoopOptions{NeedsHumanLabel: "close", CloseRecommendationLabel: "close", GenericPrompts: true}, wantErr: "must differ"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := testPRLoopOptions()
			options.NeedsHumanLabel, options.ReadyToMergeLabel = tc.options.NeedsHumanLabel, tc.options.ReadyToMergeLabel
			options.CloseRecommendationLabel = tc.options.CloseRecommendationLabel
			options.GenericPrompts = options.GenericPrompts || tc.options.GenericPrompts
			err := options.validate()
			if (err != nil) != (tc.wantErr != "") || (err != nil && !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

// Every agent task checks the label right before submission, after agent
// startup and the final GitHub verification; an issue task has no PR to check.
func TestSendAgentTaskPausesForPerson(t *testing.T) {
	for _, tc := range []struct {
		name      string
		number    int
		wantPause bool
		wantCalls []string
	}{
		{name: "a PR task stops before submission", number: 7, wantPause: true, wantCalls: []string{"pr view"}},
		{name: "an issue task has no PR to check", number: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := fakeLabelGH(t, `{"name":"needs-human"}`)
			ex := tmux.NewFakeExecutor()
			ex.ExecResult["display-message -p -t %1 "+paneStateFormat] = "0|0||agent"
			options := testPRLoopOptions()
			options.Number, options.NeedsHumanLabel = tc.number, "needs-human"
			options.SubmitDelay, options.TaskReceiptTimeout = 0, 10*time.Millisecond
			dir := t.TempDir()
			err := sendAgentTask(context.Background(), ex, "%1", dir, "PR review", "review", "", options, io.Discard, nil, false)
			var pause *personPause
			if errors.As(err, &pause) != tc.wantPause {
				t.Fatalf("err = %v, want pause %v", err, tc.wantPause)
			}
			if calls := ghCalls(t, log); !slices.Equal(calls, tc.wantCalls) {
				t.Fatalf("gh calls = %v, want %v", calls, tc.wantCalls)
			}
			_, statErr := os.Stat(filepath.Join(dir, "prompt.txt"))
			if tc.wantPause && (len(ex.SendLinesCalls) != 0 || !os.IsNotExist(statErr)) {
				t.Fatalf("submitted a paused task: %v, task file err = %v", ex.SendLinesCalls, statErr)
			}
			if !tc.wantPause && len(ex.SendLinesCalls) != 1 {
				t.Fatalf("issue task submissions = %v", ex.SendLinesCalls)
			}
		})
	}
}

func TestHandlePRStop(t *testing.T) {
	blocker := &prAgentBlocker{pr: 7, agent: "Ready", reason: "cannot merge"}
	for _, tc := range []struct {
		name                     string
		stop                     error
		noNext, disabled, dryRun bool
		fail                     []string
		advance                  bool
	}{
		{name: "Ready blocker handed off", stop: blocker, advance: true},
		{name: "last issue or PR loop", stop: blocker, noNext: true},
		{name: "label disabled", stop: blocker, disabled: true},
		{name: "preview", stop: blocker, dryRun: true},
		{name: "comment failed", stop: blocker, fail: []string{"pr comment"}},
		{name: "label failed", stop: blocker, fail: []string{"pr edit"}},
		{name: "review escalation", stop: &reviewEscalation{pr: 7, limit: true}},
		{name: "manual pause", stop: &personPause{pr: 7}},
		{name: "ordinary failure", stop: errors.New("checkout failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := fakeLabelGH(t, "", tc.fail...)
			o := prLoopOptions{Number: 7, NeedsHumanLabel: "manual", DryRun: tc.dryRun}
			if tc.disabled {
				o.NeedsHumanLabel = ""
			}
			err := handlePRStop(context.Background(), o, tc.stop, !tc.noNext, io.Discard)
			if tc.advance {
				if err != nil || !slices.Contains(ghCalls(t, log), "pr edit") {
					t.Fatalf("expected successful handoff, got %v, calls %v", err, ghCalls(t, log))
				}
			} else if !errors.Is(err, tc.stop) || len(tc.fail) > 0 && !strings.Contains(err.Error(), "failed") {
				t.Fatalf("expected original stop and any handoff failure, got %v", err)
			}
			if (tc.dryRun || tc.disabled) && len(ghCalls(t, log)) != 0 {
				t.Fatal("unexpected GitHub call")
			}
		})
	}
}
