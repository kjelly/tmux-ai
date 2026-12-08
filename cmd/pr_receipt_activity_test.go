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

func (p agyReceiptTestPane) ExecContext(ctx context.Context, args ...string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if args[0] == "if-shell" {
		return p.screen, nil
	}
	if args[0] == "display-message" && args[4] == agyReceiptGuardFormat {
		return "42|0|0||agy", nil
	}
	return p.FakeExecutor.ExecContext(ctx, args...)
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

func fakeAGYReceiptOwner(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	const ps = `#!/bin/sh
printf '%s\n' "$TMUXAI_TEST_AGY_OWNER"
`
	if err := os.WriteFile(filepath.Join(bin, "ps"), []byte(ps), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMUXAI_TEST_AGY_OWNER", "42 agy")
}

func TestAGYReceiptWaitExtendsOnceForActivePane(t *testing.T) {
	fakeAGYReceiptOwner(t)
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
			options.TaskReceiptTimeout = 100 * time.Millisecond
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
	fakeAGYReceiptOwner(t)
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
			options.TaskReceiptTimeout = 100 * time.Millisecond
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
	fakeAGYReceiptOwner(t)
	dir := t.TempDir()
	options := testPRLoopOptions()
	options.TaskReceiptTimeout = 100 * time.Millisecond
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

type agyGuardTestExecutor struct {
	*tmux.FakeExecutor
	exec func([]string) (string, error)
}

func (e agyGuardTestExecutor) ExecContext(_ context.Context, args ...string) (string, error) {
	return e.exec(args)
}

func TestAGYReceiptAssessmentRejectsChangedPaneBeforeModel(t *testing.T) {
	fakeAGYReceiptOwner(t)
	for _, tc := range []struct {
		name, changed string
	}{
		{"Vim replaces AGY before the second capture", "before"},
		{"Vim replaces AGY during the second capture", "during"},
		{"a replacement AGY has a different pane PID", "pid"},
		{"copy mode starts before the second capture", "copy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			captures := 0
			guardState := "42|0|0||agy"
			ex := agyGuardTestExecutor{FakeExecutor: tmux.NewFakeExecutor()}
			ex.exec = func(args []string) (string, error) {
				if args[0] == "display-message" && args[4] == agyReceiptGuardFormat {
					return guardState, nil
				}
				if args[0] != "if-shell" || !strings.Contains(args[4], "#{pane_pid},42") ||
					!strings.Contains(args[4], "#{pane_current_command},agy") || args[5] != "capture-pane -p -J -t %1" {
					t.Fatalf("unprotected capture: %v", args)
				}
				captures++
				if captures == 1 {
					return agyReceiptAmbiguousFixture, nil
				}
				switch tc.changed {
				case "during":
					guardState = "42|0|0||vim"
					return "private editor buffer", nil
				case "pid":
					guardState = "43|0|0||agy"
				case "copy":
					guardState = "42|1|0|copy-mode|agy"
				default:
					guardState = "42|0|0||vim"
				}
				return "tmux-ai: AGY pane changed before capture", nil
			}
			got := assessAGYReceiptActivity(context.Background(), ex, "%1", prPaneGuard{pid: 42, command: "agy"},
				func(context.Context, prPaneEvidence) (prPaneDiagnosis, error) {
					t.Fatal("model received evidence after the original AGY pane changed")
					return prPaneDiagnosis{}, nil
				})
			if got != "unknown" || captures != 2 {
				t.Fatalf("assessment = %q, captures = %d", got, captures)
			}
		})
	}
}

func TestAGYReceiptGuardRefusesIndirectAgent(t *testing.T) {
	fakeAGYReceiptOwner(t)
	ex := agyReceiptTestPane{tmux.NewFakeExecutor(), agyReceiptAmbiguousFixture}
	for _, owner := range []string{"43 agy", "42 bash"} {
		t.Setenv("TMUXAI_TEST_AGY_OWNER", owner)
		if guard := readAGYReceiptGuard(context.Background(), ex, "%1"); guard.pid != 0 {
			t.Fatalf("indirect agent received a capture guard: %+v", guard)
		}
	}
}
