package cmd

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/llmore/tmux-ai/internal/tmux"
)

// AGY's composer still holds unsubmitted text: neither a recognized idle
// prompt nor visible work, so only the model can classify it.
const agyReceiptAmbiguousFixture = "────────────────────────────────────────────────────────────\n" +
	"> Read the entire tmux-ai PR task\n" +
	"────────────────────────────────────────────────────────────\n" +
	"? for shortcuts             Orchestrator · Gemini 4 Neon · medium"

const agyReceiptIdleFixture = agyComposerFixture + "? for shortcuts             Orchestrator · Gemini 4 Neon · medium"

func TestAGYReceiptFixtures(t *testing.T) {
	for screen, want := range map[string]prPaneActivity{
		agyReceiptAmbiguousFixture: prPaneUnknown,
		agyReceiptIdleFixture:      prPanePrompt,
	} {
		if activity, _ := inspectPRPaneScreen(screen); activity != want {
			t.Fatalf("activity = %v, want %v for %q", activity, want, screen)
		}
	}
}

type agyReceiptTestPane struct {
	*tmux.FakeExecutor
	screen string
}

func (p agyReceiptTestPane) CaptureScreenCleanContext(ctx context.Context, _ string) (string, error) {
	return p.screen, ctx.Err()
}

type agyReceiptTestOutput struct {
	bytes.Buffer
	onExtend func()
}

func (o *agyReceiptTestOutput) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("extending the receipt deadline")) {
		o.onExtend()
	}
	return o.Buffer.Write(p)
}

func TestAGYReceiptWaitExtendsOnceForActivePane(t *testing.T) {
	for _, tt := range []struct {
		name, screen string
		wantModel    bool
	}{
		{"visible work", agyRunningFixture, false},
		{"ambiguous screen with model fallback", agyReceiptAmbiguousFixture, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			options := testPRLoopOptions()
			options.TaskReceiptTimeout = 25 * time.Millisecond
			options.PollInterval = 5 * time.Millisecond
			ex := agyReceiptTestPane{tmux.NewFakeExecutor(), tt.screen}
			ex.ExecResult["display-message -p -t %1 "+paneStateFormat] = "0|0||agy"
			var calls atomic.Int32
			options.receiptDiagnoser = func(_ context.Context, evidence prPaneEvidence) (prPaneDiagnosis, error) {
				calls.Add(1)
				if evidence.Agent != "agy" || len(evidence.Observations) != 2 ||
					evidence.Observations[0].SecondsAgo <= evidence.Observations[1].SecondsAgo {
					t.Error("expected two chronological AGY observations")
				}
				return prPaneDiagnosis{State: "working"}, nil
			}
			var out agyReceiptTestOutput
			out.onExtend = func() {
				if err := os.Mkdir(filepath.Join(dir, "received"), 0o700); err != nil {
					t.Error(err)
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			if err := waitForTaskReceipt(ctx, ex, "%1", dir, "generic PR", options, time.Now(), &out); err != nil {
				t.Fatal(err)
			}
			if calls.Load() > 1 || (calls.Load() == 1) != tt.wantModel ||
				strings.Count(out.String(), "extending the receipt deadline") != 1 || len(ex.SendLinesCalls) != 0 {
				t.Fatalf("model calls = %d, log = %q, sends = %v", calls.Load(), out.String(), ex.SendLinesCalls)
			}
		})
	}
}

func TestAGYReceiptWaitStopsWithoutEvidenceOfWork(t *testing.T) {
	for _, tt := range []struct {
		name, screen, want string
		wantModel          bool
	}{
		{"needs input", "Would you like to run this command?\n" + agyRunningFixture, "needs operator input", false},
		{"idle prompt", agyReceiptIdleFixture, "idle at its input prompt", false},
		{"inconclusive model", agyReceiptAmbiguousFixture, "receipt still pending", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			options := testPRLoopOptions()
			options.TaskReceiptTimeout = 25 * time.Millisecond
			options.PollInterval = 5 * time.Millisecond
			var calls atomic.Int32
			options.receiptDiagnoser = func(context.Context, prPaneEvidence) (prPaneDiagnosis, error) {
				calls.Add(1)
				// A model that would extend must not be consulted for a
				// recognized screen.
				if !tt.wantModel {
					return prPaneDiagnosis{State: "working"}, nil
				}
				return prPaneDiagnosis{State: "unknown"}, nil
			}
			ex := agyReceiptTestPane{tmux.NewFakeExecutor(), tt.screen}
			ex.ExecResult["display-message -p -t %1 "+paneStateFormat] = "0|0||agy"
			var out bytes.Buffer
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			err := waitForTaskReceipt(ctx, ex, "%1", t.TempDir(), "generic PR", options, time.Now(), &out)
			if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), tt.want) ||
				(calls.Load() == 1) != tt.wantModel || calls.Load() > 1 || len(ex.SendLinesCalls) != 0 ||
				strings.Contains(out.String(), "extending the receipt deadline") {
				t.Fatalf("error = %v, model calls = %d, sends = %v, log = %q", err, calls.Load(), ex.SendLinesCalls, out.String())
			}
		})
	}
}

func TestAGYReceiptPollingContinuesWhileModelIsRunning(t *testing.T) {
	dir := t.TempDir()
	options := testPRLoopOptions()
	options.TaskReceiptTimeout = 25 * time.Millisecond
	options.PollInterval = 5 * time.Millisecond
	ex := agyReceiptTestPane{tmux.NewFakeExecutor(), agyReceiptAmbiguousFixture}
	ex.ExecResult["display-message -p -t %1 "+paneStateFormat] = "0|0||agy"
	finished := make(chan error, 1)
	options.receiptDiagnoser = func(ctx context.Context, _ prPaneEvidence) (prPaneDiagnosis, error) {
		if err := os.Mkdir(filepath.Join(dir, "received"), 0o700); err != nil {
			finished <- err
			return prPaneDiagnosis{}, err
		}
		<-ctx.Done()
		finished <- ctx.Err()
		return prPaneDiagnosis{}, ctx.Err()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	if err := waitForTaskReceipt(ctx, ex, "%1", dir, "generic PR", options, time.Now(), io.Discard); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-finished:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("model request after receipt = %v", err)
		}
	case <-ctx.Done():
		t.Fatal("model request did not stop after receipt arrived")
	}
}
