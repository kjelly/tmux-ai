package cmd

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/llmore/tmux-ai/internal/tmux"
)

func TestPRLoopStopsWhenGenericPromptReceiptIsMissing(t *testing.T) {
	options := testPRLoopOptions()
	options.GenericPrompts = true
	options.StablePolls = 1
	options.SubmitDelay = 0
	options.PollInterval = time.Millisecond
	options.AgentStartTimeout = 10 * time.Millisecond
	options.ReadyCommand = genericReadyPRPrompt
	task := &genericPRTask{dir: t.TempDir()}
	ex := tmux.NewFakeExecutor()
	ex.ExecResult["display-message -p -t %1 "+paneStateFormat] = "0|0||agent"

	queries, submits := 0, 0
	var out bytes.Buffer
	err := runPRLoop(context.Background(), options,
		func(context.Context, string, int) (prPhase, error) {
			queries++
			return prReady, nil
		},
		func(ctx context.Context, _ prPhase, prompt string) error {
			submits++
			return task.send(ctx, ex, "%1", prompt, options, &out, nil)
		},
		nil, nil, nil, nil, waitPRPoll, time.Now, &out)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "pane %1 did not confirm receipt") {
		t.Fatalf("unconfirmed dispatch = %v", err)
	}
	if queries != 1 || submits != 1 || strings.Contains(out.String(), "Waiting for PR state to change") {
		t.Fatalf("queries = %d, submits = %d, output = %q", queries, submits, out.String())
	}
	if len(ex.SendLinesCalls) != 1 || len(ex.SendLinesCalls[0].Content) >= 500 {
		t.Fatalf("expected a single short delivery, got %v", ex.SendLinesCalls)
	}
	data, err := os.ReadFile(filepath.Join(task.dir, "prompt.txt"))
	if err != nil || !bytes.Contains(data, []byte("report the outcome and return to the input prompt.")) {
		t.Fatalf("task file did not preserve the full prompt: %v", err)
	}
}

func TestPRLoopChecksDraftAgentThatReturnsToItsPrompt(t *testing.T) {
	dir := t.TempDir()
	const gh = `#!/bin/sh
printf '{"data":{"resource":{"number":333,"state":"OPEN","isDraft":%s,"isInMergeQueue":false,"headRefOid":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}}' "$TMUXAI_TEST_DRAFT_IDLE_STATE"
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(gh), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	const border = "──────────────────────"
	const footer = "\n~/repo (draft)\n0.0%/272k (auto)"
	const idle = border + "\n\n" + border + footer
	const working = "── ⠋ Working ────────\n\n" + border + footer

	for _, tc := range []struct {
		name, liveDraft string
		screens         []string
		wantError       bool
	}{
		{"abandoned Draft", "true", []string{working, idle, idle}, true},
		{"working resets the idle timer", "true", []string{idle, working, idle}, false},
		{"agy composer stays visible while working", "true", []string{agyRunningFixture, agyWaitingForSubagentFixture, agyWaitingForTimerFixture}, false},
		{"Ready appears before the stop", "false", []string{idle, idle}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TMUXAI_TEST_DRAFT_IDLE_STATE", tc.liveDraft)
			options := testPRLoopOptions()
			options.GenericPrompts = true
			options.StablePolls = 1
			options.PollInterval = 10 * time.Second
			now := time.Unix(0, 0)
			task := &genericPRTask{number: options.Number, phase: prDraft, pane: "%7", url: "https://github.com/owner/repo/pull/333"}
			ex := tmux.NewFakeExecutor()
			ex.ExecResult["display-message -p -t %7 "+paneStateFormat] = "0|0||pi"
			polls, sends := 0, 0
			var out bytes.Buffer
			err := runPRLoop(context.Background(), options,
				func(context.Context, string, int) (prPhase, error) {
					if polls == len(tc.screens) {
						return prMerged, nil
					}
					return prDraft, nil
				},
				func(context.Context, prPhase, string) error { sends++; return nil }, nil,
				func(ctx context.Context, phase prPhase) (string, error) {
					ex.Captures["%7"] = tc.screens[polls]
					polls++
					return "", task.checkDraftProgress(ctx, ex, phase, now)
				}, nil, nil,
				func(_ context.Context, delay time.Duration) error { now = now.Add(delay); return nil },
				func() time.Time { return now }, &out)
			if tc.wantError {
				if err == nil || !strings.Contains(err.Error(), "pane %7 returned to its input prompt without a handoff or blocker report") {
					t.Fatalf("expected a Draft completion error, got %v", err)
				}
			} else if err != nil || !strings.Contains(out.String(), "merged; stopped") {
				t.Fatalf("expected continued polling, got %v, output = %q", err, out.String())
			}
			if sends != 1 || polls != len(tc.screens) {
				t.Fatalf("sends = %d, pane polls = %d", sends, polls)
			}
		})
	}
}
