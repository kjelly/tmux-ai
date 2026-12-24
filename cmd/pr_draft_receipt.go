package cmd

import (
	"context"
	"errors"
	"io"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/llmore/tmux-ai/internal/tmux"
)

const (
	// A Draft wait can outlast the receipt timeout while the recorded agent
	// keeps working, but never exceeds this multiple of it.
	draftReceiptLimitFactor = 12
	// An extension needs work observed within this window, and lasts as long.
	draftReceiptActivityWindow = 30 * time.Second
	draftReceiptSampleInterval = 2 * time.Second
)

// draftReceiptWatch follows the agent that was given a Draft task. Observed
// work only keeps the runner waiting: the receipt file remains the only proof
// that the task was received.
type draftReceiptWatch struct {
	ex         tmux.Executor
	pane       string
	pid, group int
	window     time.Duration
	sampled    time.Time
	working    time.Time
	activity   prPaneActivity
	extended   bool
}

// waitForDraftTaskReceipt is shared by a new Draft task and --observe, and so
// by pr-loop and issue-loop. An agent that skipped the receipt step often
// creates it only when draft-candidate begin refuses to run, long after the
// receipt timeout. Stopping while it works would only make a person rerun the
// loop with --observe.
func waitForDraftTaskReceipt(ctx context.Context, ex tmux.Executor, pane, dir, kind string, options prLoopOptions, submitted time.Time, out io.Writer) error {
	timeout := options.receiptTimeout()
	limit := draftReceiptLimitFactor * timeout
	if options.PhaseTimeout > 0 {
		limit = min(limit, options.PhaseTimeout)
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	watch := &draftReceiptWatch{ex: ex, pane: pane, window: min(draftReceiptActivityWindow, timeout)}
	watch.identify(ctx)
	return waitForReceipt(ctx, ex, pane, dir, kind, options, submitted, out, watch)
}

func (w *draftReceiptWatch) read(ctx context.Context) (int, paneState) {
	out, err := w.ex.ExecContext(ctx, "display-message", "-p", "-t", w.pane, "#{pane_pid}|"+paneStateFormat)
	if err != nil {
		return 0, paneState{}
	}
	raw, rest, _ := strings.Cut(strings.TrimSpace(out), "|")
	pid, err := strconv.Atoi(raw)
	if err != nil || pid <= 0 {
		return 0, paneState{}
	}
	return pid, parsePaneState(rest)
}

// identify records the agent's process group. Without it the wait keeps the
// plain receipt timeout.
func (w *draftReceiptWatch) identify(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	pid, state := w.read(ctx)
	if pid == 0 || !state.Known || state.Dead || isShellCommand(state.Command) {
		return
	}
	if group, err := paneForegroundGroup(ctx, pid); err == nil && !processGroupGone(group) {
		w.pid, w.group = pid, group
	}
}

func processGroupGone(group int) bool {
	return errors.Is(syscall.Kill(-group, 0), syscall.ESRCH)
}

// replaced reports that the recorded agent is gone and another program holds
// its pane. An unanswered query is not a replacement.
func (w *draftReceiptWatch) replaced(ctx context.Context) bool {
	if w == nil || w.group == 0 || !processGroupGone(w.group) {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	pid, state := w.read(ctx)
	return pid != 0 && state.Known && !state.Dead && (pid != w.pid || state.Command != "" && !isShellCommand(state.Command))
}

func (w *draftReceiptWatch) sample(ctx context.Context, deadline time.Time) {
	now := time.Now()
	if w == nil || w.group == 0 || deadline.Sub(now) > w.window || now.Sub(w.sampled) < min(draftReceiptSampleInterval, w.window/5) {
		return
	}
	w.sampled = now
	ctx, cancel := context.WithTimeout(ctx, taskReceiptProbeInterval)
	defer cancel()
	screen, err := w.ex.CaptureScreenCleanContext(ctx, w.pane)
	if err != nil {
		return
	}
	if w.activity, _ = inspectPRPaneScreen(screen); w.activity == prPaneWorking {
		w.working = now
	}
}

func (w *draftReceiptWatch) busy() {
	if w != nil {
		w.activity, w.working = prPaneWorking, time.Now()
	}
}

func (w *draftReceiptWatch) stillWorking() bool {
	return w != nil && w.group != 0 && !w.working.IsZero() && time.Since(w.working) <= w.window && !processGroupGone(w.group)
}

func (w *draftReceiptWatch) status(fallback string) string {
	if w == nil {
		return fallback
	}
	switch w.activity {
	case prPaneWorking:
		return "agent still looks busy, receipt still pending"
	case prPaneNeedsInput:
		return "agent needs operator input, receipt still pending"
	case prPanePrompt:
		return "agent is at its input prompt, receipt still pending"
	}
	return fallback
}
