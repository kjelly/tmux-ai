package cmd

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/llmore/tmux-ai/internal/tmux"
)

const draftReminderLeaseOption = "@tmux_ai_draft_reminder"

func submitDraftReminder(ctx context.Context, ex tmux.Executor, pane, original, prompt string, delay time.Duration,
	guard prPaneGuard, verify func(context.Context) (prPaneGuard, error),
) error {
	id, ok := strings.CutPrefix(pane, "%")
	if _, err := strconv.ParseUint(id, 10, 64); !ok || err != nil || guard.pid == 0 {
		return fmt.Errorf("invalid pane for a guarded Draft reminder: %q", pane)
	}
	const lease = 12 * time.Second
	ctx, cancel := context.WithTimeout(ctx, lease-time.Second)
	defer cancel()

	token := fmt.Sprintf("tmux-ai-reminder-%d-%d", os.Getpid(), time.Now().UnixNano())
	buffer := token
	if _, err := ex.ExecContext(ctx, "set-buffer", "-b", buffer, prompt); err != nil {
		return err
	}
	owned := "#{==:#{" + draftReminderLeaseOption + "}," + token + "}"
	restore := "select-pane -e -t " + pane + " ; set-option -pu -t " + pane + " " + draftReminderLeaseOption
	// Delay expansion of the token comparison until the watchdog runs.
	watchdogCondition := strings.ReplaceAll(owned, "#", "##")
	restoreCommand := "if-shell -F -t " + pane + " " + strconv.Quote(watchdogCondition) + " " + strconv.Quote(restore)
	defer func() {
		cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer stop()
		_, _ = ex.ExecContext(cleanup, "if-shell", "-F", "-t", pane, owned, restore)
		_, _ = ex.ExecContext(cleanup, "delete-buffer", "-b", buffer)
	}()

	// Register a server-owned restore before disabling input. A cancelled or
	// killed runner must not leave the agent's pane with input disabled.
	if _, err := ex.ExecContext(ctx, "run-shell", "-b", "-C", "-d",
		strconv.Itoa(int(lease/time.Second)), "-t", pane, restoreCommand); err != nil {
		return fmt.Errorf("schedule Draft reminder input restoration: %w", err)
	}
	unattended := "#{&&:#{==:#{session_attached},0},#{==:#{window_linked},0}}"
	eligible := "#{&&:" + guard.condition() + "," + unattended + "}"
	acquire := "#{&&:" + eligible + ",#{&&:#{==:#{pane_input_off},0},#{==:#{" + draftReminderLeaseOption + "},}}}"
	if err := runDraftReminderCommand(ctx, ex, pane, acquire,
		"set-option -p -t "+pane+" "+draftReminderLeaseOption+" "+token+" ; select-pane -d -t "+pane); err != nil {
		return err
	}

	// The input gate starts before this capture and stays in effect while
	// the agent processes the paste. Only the two guarded tmux command lists
	// briefly enable it, without yielding between enable, paste or Enter.
	styled, err := ex.ExecContext(ctx, "capture-pane", "-p", "-e", "-J", "-t", pane)
	if err != nil {
		return err
	}
	if styled != original || !prStyledComposerEmpty(styled) {
		return fmt.Errorf("pane %s composer changed before the reminder was pasted", pane)
	}
	locked := "#{&&:" + eligible + ",#{&&:#{==:#{pane_input_off},1}," + owned + "}}"
	paste := "select-pane -e -t " + pane + " ; paste-buffer -p -d -b " + buffer + " -t " + pane + " ; select-pane -d -t " + pane
	if err := runDraftReminderCommand(ctx, ex, pane, locked, paste); err != nil {
		return err
	}
	if err := waitPRPoll(ctx, delay); err != nil {
		return err
	}
	current, err := ex.CaptureScreenCleanContext(ctx, pane)
	if err != nil {
		return err
	}
	if !prReminderEchoMatches(current, prompt) {
		return fmt.Errorf("pane %s composer does not contain just the reminder; Enter was not sent", pane)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	verified, err := verify(ctx)
	if err != nil {
		return err
	}
	if verified != guard {
		return fmt.Errorf("pane %s agent changed before the reminder could be submitted", pane)
	}
	return runDraftReminderCommand(ctx, ex, pane, locked, restore+" ; send-keys -t "+pane+" Enter")
}

func runDraftReminderCommand(ctx context.Context, ex tmux.Executor, pane, condition, action string) error {
	const rejected = "tmux-ai: Draft reminder guard rejected"
	output, err := ex.ExecContext(ctx, "if-shell", "-F", "-t", pane, condition, action, "display-message -p "+strconv.Quote(rejected))
	if err == nil && strings.TrimSpace(output) == rejected {
		return fmt.Errorf("%w: pane %s changed after verification", errPRSubmitRejected, pane)
	}
	return err
}
