package cmd

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/llmore/tmux-ai/internal/tmux"
)

func waitForTestFile(t *testing.T, path string) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(path); err == nil {
			return
		}
	}
	t.Errorf("timed out waiting for %s", path)
}

// runWithLateReceipt drives the repair task of the issue #208 modes: its agent
// works without a receipt until the release file exists. An interrupted mode
// cancels the first runner after Enter and continues with --observe.
func runWithLateReceipt(t *testing.T, mode, state string, args []string, ctx *context.Context, run func([]string) error) error {
	t.Helper()
	interrupted := strings.Contains(mode, "interrupted")
	if !interrupted && !strings.HasPrefix(mode, "draft-review-late") {
		return run(args)
	}
	const timeout = time.Second
	args = append(args, "--task-receipt-timeout", timeout.String())
	release := func(after time.Duration) {
		waitForTestFile(t, state+".late-started")
		time.Sleep(after)
		if err := os.WriteFile(state+".late-release", nil, 0o600); err != nil {
			t.Error(err)
		}
	}
	if interrupted {
		parent := *ctx
		first, cancel := context.WithCancel(parent)
		defer cancel()
		*ctx = first
		go func() {
			waitForTestFile(t, state+".late-started")
			cancel()
		}()
		if err := run(args); !errors.Is(err, context.Canceled) {
			t.Fatalf("interrupted runner = %v", err)
		}
		*ctx = parent
		args = append(args, "--observe")
		if strings.Contains(mode, "received") {
			release(0)
			received, err := filepath.Glob(filepath.Join(os.TempDir(), "tmux-ai-pr-task-*"))
			if err != nil || len(received) != 1 {
				t.Fatalf("task directories = %v, %v", received, err)
			}
			waitForTestFile(t, filepath.Join(received[0], "received"))
			return run(args)
		}
	}
	done := make(chan struct{})
	go func() { defer close(done); release(5 * timeout / 2) }()
	defer func() { <-done }()
	return run(args)
}

func startReceiptTestPane(t *testing.T, script string) (tmux.Executor, string) {
	t.Helper()
	ex := useIsolatedPRTestTmux(t)
	ready := filepath.Join(t.TempDir(), "ready")
	t.Cleanup(func() { _, _ = ex.Exec("kill-server") })
	pane, err := ex.Exec("new-session", "-d", "-P", "-F", "#{pane_id}", "bash", "-c", strings.ReplaceAll(script, "READY", shellQuote(ready)))
	if err != nil {
		t.Fatal(err)
	}
	waitForTestFile(t, ready)
	return ex, strings.TrimSpace(pane)
}

const workingReceiptAgent = `exec python3 -c 'import sys,time; print("working (esc to interrupt)", flush=True); open(sys.argv[1], "w"); time.sleep(60)' READY`

func TestDraftReceiptWait(t *testing.T) {
	const timeout = 750 * time.Millisecond
	for _, test := range []struct {
		name, script, status string
		phase                time.Duration
		receiptAfter         time.Duration
		cancelAfter          time.Duration
		least, most          time.Duration
	}{
		{name: "late receipt from a working agent", script: workingReceiptAgent, receiptAfter: 3 * timeout, least: 3 * timeout, most: 8 * timeout},
		{name: "busy agent without a receipt stops at the limit", script: workingReceiptAgent, status: "still looks busy, receipt still pending", least: 12 * timeout, most: 16 * timeout},
		{name: "phase timeout bounds a busy agent", script: workingReceiptAgent, phase: 3 * timeout, status: "receipt still pending", least: 3 * timeout, most: 7 * timeout},
		{name: "cancel ends an extended wait", script: workingReceiptAgent, cancelAfter: 3 * timeout, status: "receipt still pending", least: 3 * timeout, most: 7 * timeout},
		{name: "idle prompt is not extended", script: `exec python3 -c 'import sys,time; print("> ", flush=True); open(sys.argv[1], "w"); time.sleep(60)' READY`,
			status: "at its input prompt, receipt still pending", least: timeout, most: 5 * timeout},
		{name: "unrecognized screen is not extended", script: `exec python3 -c 'import sys,time; print("hello", flush=True); open(sys.argv[1], "w"); time.sleep(60)' READY`,
			status: "receipt still pending", least: timeout, most: 5 * timeout},
	} {
		t.Run(test.name, func(t *testing.T) {
			ex, pane := startReceiptTestPane(t, test.script)
			dir := t.TempDir()
			options := testPRLoopOptions()
			options.PollInterval, options.TaskReceiptTimeout, options.PhaseTimeout = 20*time.Millisecond, timeout, test.phase
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if test.cancelAfter > 0 {
				time.AfterFunc(test.cancelAfter, cancel)
			}
			if test.receiptAfter > 0 {
				time.AfterFunc(test.receiptAfter, func() { _ = os.Mkdir(filepath.Join(dir, "received"), 0o700) })
			}
			started := time.Now()
			err := waitForDraftTaskReceipt(ctx, ex, pane, dir, "generic PR", options, started, io.Discard)
			elapsed := time.Since(started)
			if elapsed < test.least-50*time.Millisecond || elapsed > test.most {
				t.Errorf("waited %s, want %s to %s (err %v)", elapsed, test.least, test.most, err)
			}
			if test.status == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			want := context.DeadlineExceeded
			if test.cancelAfter > 0 {
				want = context.Canceled
			}
			if !errors.Is(err, want) || !strings.Contains(err.Error(), test.status) {
				t.Fatalf("receipt wait = %v", err)
			}
			if _, err := os.Lstat(filepath.Join(dir, "received")); !os.IsNotExist(err) {
				t.Fatalf("the runner created a receipt: %v", err)
			}
		})
	}
}

func TestDraftReceiptRejectsReplacementAgent(t *testing.T) {
	// Job control gives each agent its own process group under one pane shell,
	// so neither the pane PID nor the foreground command name changes.
	ex, pane := startReceiptTestPane(t, `set -m
python3 -c 'import sys,time; print("working (esc to interrupt)", flush=True); open(sys.argv[1], "w"); time.sleep(1)' READY
python3 -c 'import time; print("working (esc to interrupt)", flush=True); time.sleep(60)'`)
	for _, received := range []bool{false, true} {
		watch := &draftReceiptWatch{ex: ex, pane: pane, window: time.Second}
		dir := t.TempDir()
		if received {
			// The recorded group is gone and another agent left a receipt.
			watch.identify(t.Context())
			watch.group = 1 << 30
			if err := os.Mkdir(filepath.Join(dir, "received"), 0o700); err != nil {
				t.Fatal(err)
			}
		} else {
			watch.identify(t.Context())
		}
		if watch.pid == 0 || watch.pid == watch.group {
			t.Fatalf("agent was not identified below the pane shell: %+v", watch)
		}
		options := testPRLoopOptions()
		options.PollInterval, options.TaskReceiptTimeout = 20*time.Millisecond, 10*time.Second
		err := waitForReceipt(t.Context(), ex, pane, dir, "generic PR", options, time.Now(), io.Discard, watch)
		if !errors.Is(err, errTaskAgentExited) {
			t.Fatalf("received=%t: replacement was trusted: %v", received, err)
		}
	}
}

func TestPendingDraftResumeRejectsReplacedProcess(t *testing.T) {
	ex, pane := startReceiptTestPane(t, workingReceiptAgent)
	identity, err := draftPaneIdentity(t.Context(), ex, pane)
	if err != nil {
		t.Fatal(err)
	}
	process, err := draftPaneProcess(t.Context(), identity)
	if err != nil {
		t.Skipf("process identity is unavailable: %v", err)
	}
	gate := &draftReadyGate{number: 333}
	receipt := draftTaskReceipt{Pane: pane, Identity: identity, Process: process}
	if err := gate.verifyPendingDraftProcess(t.Context(), receipt, 5*time.Second); err != nil {
		t.Fatalf("recorded agent was refused: %v", err)
	}
	receipt.Process = "an earlier agent"
	if err := gate.verifyPendingDraftProcess(t.Context(), receipt, 5*time.Second); err == nil || !strings.Contains(err.Error(), "different process") {
		t.Fatalf("replacement process was accepted: %v", err)
	}
	if _, err := ex.Exec("kill-server"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if err := gate.verifyPendingDraftProcess(t.Context(), receipt, 5*time.Second); !errors.Is(err, errDraftPaneUnverified) {
		t.Fatalf("unknown process state = %v", err)
	}
}
