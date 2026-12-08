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
	options.TaskReceiptTimeout = 10 * time.Millisecond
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
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "pane %1; receipt still pending") {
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

func TestPRTaskReceiptWarnsAndAcceptsLateReceipt(t *testing.T) {
	dir := t.TempDir()
	options := testPRLoopOptions()
	options.PollInterval = time.Millisecond
	ex := tmux.NewFakeExecutor()
	var checks int
	ex.ExecHook = func(args []string) (string, bool, error) {
		if args[0] != "display-message" {
			return "", false, nil
		}
		checks++
		if checks == 2 {
			if err := os.Mkdir(filepath.Join(dir, "received"), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		return "0|0||agy", true, nil
	}
	var out bytes.Buffer
	if err := waitForTaskReceipt(context.Background(), ex, "%1", dir, "generic PR", options, time.Now().Add(-2*time.Minute), time.Minute, &out); err != nil {
		t.Fatal(err)
	}
	if strings.Count(out.String(), "receipt still pending") != 1 || len(ex.SendLinesCalls) != 0 {
		t.Fatalf("unexpected receipt handling: %s, sends %+v", &out, ex.SendLinesCalls)
	}
}

func TestPRTaskReceiptReportsAgentExit(t *testing.T) {
	ex := tmux.NewFakeExecutor()
	ex.ExecResult["display-message -p -t %1 "+paneStateFormat] = "0|1||"
	err := waitForTaskReceipt(context.Background(), ex, "%1", t.TempDir(), "generic PR", testPRLoopOptions(), time.Now(), time.Minute, &bytes.Buffer{})
	if !errors.Is(err, errTaskDelivery) || !errors.Is(err, errTaskAgentExited) || !strings.Contains(err.Error(), "pane %1 agent exited") {
		t.Fatalf("unexpected exit message: %v", err)
	}
}

func TestPRTaskReceiptCanceledPaneQueryKeepsLastState(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dir := t.TempDir()
	options := testPRLoopOptions()
	options.PollInterval = time.Millisecond
	ex := tmux.NewFakeExecutor()
	var checks int
	ex.ExecHook = func([]string) (string, bool, error) {
		checks++
		if checks == 2 {
			cancel()
			return "", true, context.Canceled
		}
		return "0|0||agy", true, nil
	}
	err := waitForTaskReceipt(ctx, ex, "%1", dir, "generic PR", options, time.Now(), time.Minute, &bytes.Buffer{})
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "pane %1; receipt still pending") {
		t.Fatalf("unexpected cancellation message: %v", err)
	}
}
