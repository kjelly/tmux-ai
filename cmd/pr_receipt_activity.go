package cmd

import (
	"context"
	"path/filepath"
	"strings"
	"time"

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

// Keep pane captures and the model request off the receipt polling path.
func startAGYReceiptAssessment(ctx context.Context, ex tmux.Executor, pane string, diagnose prSystemOneDiagnoser) <-chan string {
	result := make(chan string, 1)
	go func() {
		result <- assessAGYReceiptActivity(ctx, ex, pane, diagnose)
	}()
	return result
}

func assessAGYReceiptActivity(ctx context.Context, ex tmux.Executor, pane string, diagnose prSystemOneDiagnoser) string {
	observations := make([]prPaneObservation, 0, 2)
	for i := 0; i < 2; i++ {
		probe, cancel := context.WithTimeout(ctx, taskReceiptProbeInterval)
		screen, err := ex.CaptureScreenCleanContext(probe, pane)
		cancel()
		if err != nil || strings.TrimSpace(screen) == "" {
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
	diagnosis, err := diagnose(ctx, prPaneEvidence{Agent: "agy", Observations: observations})
	if err != nil {
		return "unknown"
	}
	return diagnosis.State
}
