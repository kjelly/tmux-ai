package cmd

import (
	"context"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/llmore/tmux-ai/internal/ansi"
	"github.com/llmore/tmux-ai/internal/tmux"
)

const (
	agyReceiptAssessmentTimeout = 6 * time.Second
	agyReceiptGrace             = time.Minute
)

func isAGYReceiptPane(state paneState) bool {
	command := strings.Trim(state.Command, "'\"")
	return state.Known && !state.Dead && !state.InMode && filepath.Base(command) == "agy"
}

const agyReceiptGuardFormat = "#{pane_pid}|" + paneStateFormat

func readAGYReceiptGuard(ctx context.Context, ex tmux.Executor, pane string) prPaneGuard {
	out, err := ex.ExecContext(ctx, "display-message", "-p", "-t", pane, agyReceiptGuardFormat)
	if err != nil {
		return prPaneGuard{}
	}
	pid, raw, _ := strings.Cut(out, "|")
	n, err := strconv.Atoi(pid)
	state := parsePaneState(raw)
	if err != nil || n <= 0 || !isAGYReceiptPane(state) {
		return prPaneGuard{}
	}
	// The pane PID is stable only for AGY itself. A launcher shell can
	// retain that PID while replacing one foreground child with another.
	if verifyDirectPaneAgent(ctx, n, state.Command) != nil {
		return prPaneGuard{}
	}
	return prPaneGuard{pid: n, command: state.Command}
}

func captureAGYReceiptScreen(ctx context.Context, ex tmux.Executor, pane string, guard prPaneGuard) string {
	id, ok := strings.CutPrefix(pane, "%")
	n, err := strconv.ParseUint(id, 10, 64)
	if !ok || err != nil || guard.pid == 0 {
		return ""
	}
	const rejected = "tmux-ai: AGY pane changed before capture"
	capture := "capture-pane -p -J -t %" + strconv.FormatUint(n, 10)
	screen, err := ex.ExecContext(ctx, "if-shell", "-F", "-t", pane, guard.condition(), capture, "display-message -p "+strconv.Quote(rejected))
	if err != nil || strings.TrimSpace(screen) == rejected || readAGYReceiptGuard(ctx, ex, pane) != guard {
		return ""
	}
	return strings.TrimRight(ansi.Strip(screen), " \t\r\n")
}

// Keep pane captures and the model request off the receipt polling path.
func startAGYReceiptAssessment(ctx context.Context, ex tmux.Executor, pane string, guard prPaneGuard, diagnose prSystemOneDiagnoser) <-chan string {
	result := make(chan string, 1)
	go func() {
		result <- assessAGYReceiptActivity(ctx, ex, pane, guard, diagnose)
	}()
	return result
}

func assessAGYReceiptActivity(ctx context.Context, ex tmux.Executor, pane string, guard prPaneGuard, diagnose prSystemOneDiagnoser) string {
	observations := make([]prPaneObservation, 0, 2)
	for i := 0; i < 2; i++ {
		probe, cancel := context.WithTimeout(ctx, taskReceiptProbeInterval)
		screen := captureAGYReceiptScreen(probe, ex, pane, guard)
		cancel()
		if strings.TrimSpace(screen) == "" {
			return "unknown"
		}
		activity, _ := inspectPRPaneScreen(screen)
		switch activity {
		case prPaneWorking:
			return "working"
		case prPaneNeedsInput:
			return "needs_input"
		case prPanePrompt:
			// A recognized idle prompt is conclusive: AGY is not working on
			// the task, so the model must not be asked to override it.
			return "idle"
		}
		observations = append(observations, prPaneObservation{SecondsAgo: int64(1 - i), Pane: boundedPRPaneScreen(screen)})
		if i == 0 && waitPRPoll(ctx, time.Second) != nil {
			return "unknown"
		}
	}
	probe, cancel := context.WithTimeout(ctx, taskReceiptProbeInterval)
	current := readAGYReceiptGuard(probe, ex, pane)
	cancel()
	if current != guard || ctx.Err() != nil {
		return "unknown"
	}
	diagnosis, err := diagnose(ctx, prPaneEvidence{Agent: "agy", Observations: observations})
	if err != nil {
		return "unknown"
	}
	return diagnosis.State
}
