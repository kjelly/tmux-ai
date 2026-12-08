package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/llmore/tmux-ai/internal/tmux"
)

type prPaneSender func(context.Context, string, string) error

// prPaneGuard identifies the agent that should receive Enter.
type prPaneGuard struct {
	pid      int
	command  string
	detached bool
}

// prBeforeEnter can require tmux to check the agent as it submits the prompt.
// A zero guard uses the regular Enter key send.
type prBeforeEnter func() (prPaneGuard, error)

type genericPRTask struct {
	dir, url, pane   string
	number           int
	phase            prPhase
	staleBlocker     *genericPRBlocker
	blockerWarning   string
	staleClose       *genericCloseRecommendation
	closeWarning     string
	draftIdle        prPaneIdle
	draftNudges      int
	recordFinding    func(genericPRBlocker) error
	readyAccepted    bool
	readyDraftEvent  string
	resumeReceipt    string
	resumeDraftEvent string
	// Repair handoff state; see pr_generic_repair.go.
	repair, pendingRepair, staleRepair *genericPRBlocker
	repairSince                        time.Time
	repairTimeout                      time.Duration
	repairInTime                       bool
	repairWarning                      string
	now                                func() time.Time
}

// Generic reports are small, atomically published files in the active task.
func readGenericPRReport(path string) ([]byte, error) {
	const maxReportSize = 4096
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxReportSize {
		return nil, fmt.Errorf("invalid generic PR report file")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxReportSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxReportSize {
		return nil, fmt.Errorf("generic PR report is too large")
	}
	return data, nil
}

func newGenericPRTask(number int, phase prPhase, url string) (*genericPRTask, error) {
	dir, err := newAgentTaskDir("tmux-ai-pr-task-")
	if err != nil {
		return nil, err
	}
	return &genericPRTask{dir: dir, number: number, phase: phase, url: url}, nil
}

func newAgentTaskDir(prefix string) (string, error) {
	root, err := filepath.Abs(os.TempDir())
	if err != nil {
		return "", err
	}
	return os.MkdirTemp(root, prefix)
}

func (t *genericPRTask) cleanup(out io.Writer) {
	if t != nil {
		t.forgetDraftTask(out)
		if err := os.RemoveAll(t.dir); err != nil {
			fmt.Fprintf(out, "Could not remove generic PR task directory %q: %v\n", t.dir, err)
		}
	}
}

func (t *genericPRTask) send(ctx context.Context, ex tmux.Executor, pane, prompt string, options prLoopOptions, out io.Writer, beforeEnter prBeforeEnter) error {
	t.pane = pane
	prompt += t.closeRecommendationInstructions() + t.blockerInstructions() + t.repairInstructions()
	if t.phase == prDraft {
		prompt += t.readyCandidateInstructions()
	}
	if t.phase == prReady && options.ReadyToMergeLabel != "" {
		prompt += t.readyToMergeInstructions()
	}
	return sendAgentTask(ctx, ex, pane, t.dir, "generic PR", prompt, options, out, beforeEnter)
}

func (t *genericPRTask) draftApprovalSuperseded(draftEvent string) bool {
	return t != nil && t.phase == prDraft && t.readyAccepted && t.readyDraftEvent != draftEvent
}

const maxDraftIdleNudges = 2

// Call after checking reports and CI handoffs, and only after task delivery.
// Allow time for the terminal to settle and for a final GitHub update to appear.
func (t *genericPRTask) checkDraftProgress(ctx context.Context, ex tmux.Executor, phase prPhase, now time.Time,
	gate *draftReadyGate, options prLoopOptions, out io.Writer,
) error {
	if t == nil || phase != prDraft || t.phase != prDraft || t.pane == "" {
		return nil
	}
	state, err := prForegroundAgentPane(ctx, ex, t.pane)
	if err != nil || state.InMode {
		t.draftIdle = prPaneIdle{}
		return ctx.Err()
	}
	screen, err := ex.CaptureScreenCleanContext(ctx, t.pane)
	if err != nil {
		t.draftIdle = prPaneIdle{}
		return ctx.Err()
	}
	if !t.draftIdle.settled(screen, now) {
		return nil
	}
	current, _, err := queryGenericPRRevision(ctx, t.url, t.number)
	if err != nil || current != prDraft {
		t.draftIdle = prPaneIdle{}
		return nil
	}
	if t.draftNudges >= maxDraftIdleNudges {
		return fmt.Errorf("PR #%d Draft agent in pane %s returned to its input prompt without a handoff or blocker report after %d reminders; PR is still Draft", t.number, t.pane, maxDraftIdleNudges)
	}
	if gate == nil || t.resumeReceipt == "" {
		return fmt.Errorf("PR #%d Draft agent in pane %s returned to its input prompt without a saved task or a report", t.number, t.pane)
	}
	delivery, err := gate.checkDraftTaskPane(ctx, ex, t, t.pane, "idle reminder", options.receiptTimeout())
	if err != nil {
		return err
	}
	verify := func() (prPaneGuard, error) {
		return gate.verifyDraftTaskDelivery(ctx, ex, t, t.pane, "idle reminder", options.receiptTimeout(), nil, delivery)
	}
	if _, err := verify(); err != nil {
		return err
	}
	// The agent may have resumed work while GitHub was being queried. Styles
	// show whether the composer holds a placeholder or text someone typed.
	styled, err := ex.ExecContext(ctx, "capture-pane", "-p", "-e", "-J", "-t", t.pane)
	if err != nil || plainPRCapture(styled) != plainPRCapture(screen) {
		t.draftIdle = prPaneIdle{}
		return ctx.Err()
	}
	if !prStyledComposerEmpty(styled) {
		return fmt.Errorf("PR #%d Draft agent in pane %s returned to its input prompt with unsent text in its composer; no reminder was sent; PR is still Draft", t.number, t.pane)
	}
	// The final tmux guard also checks attachment. A user attaching after
	// this observation must be able to keep editing without an injected Enter.
	const inputFormat = "#{session_attached}|#{window_linked}|#{pane_input_off}"
	inputState, err := ex.ExecContext(ctx, "display-message", "-p", "-t", t.pane, inputFormat)
	if err != nil {
		return fmt.Errorf("check whether pane %s is unattended: %w", t.pane, err)
	}
	if strings.TrimSpace(inputState) != "0|0|0" {
		return fmt.Errorf("PR #%d Draft pane %s is attached, linked, or not accepting input; no reminder was sent", t.number, t.pane)
	}
	prompt := fmt.Sprintf("tmux-ai: continue the PR #%d task in %s. Wait in the foreground for any tests or commands you started instead of ending your turn to wait for background work. Return to the input prompt after writing one of the reports required by the task.", t.number, strconv.Quote(filepath.Join(t.dir, "prompt.txt")))
	beforeEnter := func() (prPaneGuard, error) {
		guard, err := verify()
		if err != nil {
			return prPaneGuard{}, err
		}
		current, err := ex.CaptureScreenCleanContext(ctx, t.pane)
		if err != nil {
			return prPaneGuard{}, fmt.Errorf("verify the reminder in pane %s: %w", t.pane, err)
		}
		if !prReminderEchoMatches(current, prompt) {
			return prPaneGuard{}, fmt.Errorf("pane %s composer does not contain just the reminder; Enter was not sent", t.pane)
		}
		guard.detached = true
		return guard, nil
	}
	if err := submitNativePRCommand(ctx, ex, t.pane, prompt, options.SubmitDelay, nil, beforeEnter); err != nil {
		return fmt.Errorf("%w: remind PR #%d Draft agent in pane %s: %w", errPRPromptDelivery, t.number, t.pane, err)
	}
	t.draftNudges++
	t.draftIdle = prPaneIdle{}
	fmt.Fprintf(out, "PR #%d: Draft agent in pane %s returned to its input prompt without a report; reminded it to continue (%d/%d).\n", t.number, t.pane, t.draftNudges, maxDraftIdleNudges)
	return nil
}

// Preserve task files until tmux can confirm the pane no longer has an agent.
func (t *genericPRTask) keepForLiveAgent(ctx context.Context, ex tmux.Executor, runErr error, out io.Writer) bool {
	if t == nil || runErr == nil || t.pane == "" {
		return false
	}
	probe, cancel := context.WithTimeout(context.WithoutCancel(ctx), taskReceiptProbeInterval)
	defer cancel()
	state := readPaneStateContext(probe, ex, t.pane)
	if state.Known && (state.Dead || isShellCommand(state.Command)) {
		return false
	}
	fmt.Fprintf(out, "PR #%d: kept task directory %q because pane %s may still be using it; remove it after the agent stops.\n", t.number, t.dir, t.pane)
	return true
}

const (
	defaultTaskReceiptTimeout = 5 * time.Minute
	taskReceiptWarning        = time.Minute
	taskReceiptProbeInterval  = 250 * time.Millisecond
)

var errTaskAgentExited = errors.New("agent exited before confirming task receipt")

func sendAgentTask(ctx context.Context, ex tmux.Executor, pane, dir, kind, prompt string, options prLoopOptions, out io.Writer, beforeEnter prBeforeEnter) error {
	path := filepath.Join(dir, "prompt.txt")
	receipt := filepath.Join(dir, "received")
	instructions := "\n\nAfter reading this entire task and before carrying it out, create the empty directory " +
		strconv.Quote(receipt) + " to confirm receipt. Then carry out the task.\n"
	started := time.Now()
	if err := os.WriteFile(path, []byte(prompt+instructions), 0o600); err != nil {
		return fmt.Errorf("write %s task: %w", kind, err)
	}
	// Keep the pasted text short so the agent can read the full task from disk.
	promptKind := strings.TrimPrefix(kind, "generic ")
	if err := submitNativePRCommand(ctx, ex, pane, "Read the entire tmux-ai "+promptKind+" task at "+strconv.Quote(path)+" and follow its instructions.", options.SubmitDelay, nil, beforeEnter); err != nil {
		status := "submission failed"
		if errors.Is(err, errPRSubmitRejected) {
			status = "submission was rejected by tmux"
		}
		return fmt.Errorf("%s task %s in pane %s after %s; inspect the pane before retrying: %w", kind, status, pane, receiptElapsed(started), err)
	}
	return waitForTaskReceipt(ctx, ex, pane, dir, kind, options, time.Now(), out)
}

// waitForTaskReceipt continues to require an on-disk receipt, including when
// the AGY activity check grants more time on the original pane.
func waitForTaskReceipt(parent context.Context, ex tmux.Executor, pane, dir, kind string, options prLoopOptions, submitted time.Time, out io.Writer) error {
	timeout := options.receiptTimeout()
	receipt := filepath.Join(dir, "received")
	fmt.Fprintf(out, "Waiting up to %s for pane %s to confirm receipt of the %s task.\n", timeout, pane, kind)
	deadline := time.Now().Add(timeout)
	// The deadline moves at most twice: for the AGY assessment and for one
	// extension. Each move cancels the previous context, and so does return.
	var ctx context.Context
	cancel := func() {}
	defer func() { cancel() }()
	setDeadline := func(at time.Time) {
		cancel()
		var next context.CancelFunc
		ctx, next = context.WithDeadline(parent, at)
		cancel = next
	}
	setDeadline(deadline)
	poll := min(options.PollInterval, taskReceiptProbeInterval)
	warned, known := false, true
	var agentExited, assessed bool
	var lastState paneState
	var agyGuard prPaneGuard
	var assessment <-chan string
	status := "receipt still pending"
wait:
	for {
		info, err := os.Lstat(receipt)
		switch {
		case err == nil && info.IsDir():
			return nil
		case err == nil:
			return fmt.Errorf("invalid %s task receipt from pane %s", kind, pane)
		case !os.IsNotExist(err):
			return fmt.Errorf("read %s task receipt from pane %s: %w", kind, pane, err)
		}
		if agentExited {
			return fmt.Errorf("pane %s: %s task not received after %s: %w", pane, kind, receiptElapsed(submitted), errTaskAgentExited)
		}
		if parent.Err() != nil || assessed && ctx.Err() != nil {
			break
		}
		select {
		case activity := <-assessment:
			assessment = nil
			if !isAGYReceiptPane(lastState) || lastState.Command != agyGuard.command {
				break wait
			}
			switch activity {
			case "working":
				setDeadline(deadline.Add(agyReceiptGrace))
				fmt.Fprintf(out, "Pane %s: AGY is still working; extending the receipt deadline once by %s.\n", pane, agyReceiptGrace)
			case "needs_input":
				status = "AGY needs operator input and receipt is still pending"
				break wait
			case "idle":
				status = "AGY is idle at its input prompt and receipt is still pending"
				break wait
			default:
				break wait
			}
		default:
		}
		if ctx.Err() != nil {
			if assessed || agyGuard.pid == 0 || !isAGYReceiptPane(lastState) || lastState.Command != agyGuard.command {
				break
			}
			assessed = true
			setDeadline(deadline.Add(agyReceiptAssessmentTimeout))
			assessment = startAGYReceiptAssessment(ctx, ex, pane, agyGuard, options.receiptDiagnoser)
		}
		if !warned && time.Since(submitted) >= taskReceiptWarning {
			fmt.Fprintf(out, "Pane %s: %s task submitted %s ago; receipt still pending. Monitoring the original pane.\n", pane, kind, receiptElapsed(submitted))
			warned = true
		}
		// A stalled tmux probe should not block checking the receipt file or
		// reporting progress for the duration of the whole receipt timeout.
		probeStart := time.Now()
		probe, stop := context.WithTimeout(ctx, taskReceiptProbeInterval)
		state := readPaneStateContext(probe, ex, pane)
		if !assessed && agyGuard.pid == 0 && options.receiptDiagnoser != nil && isAGYReceiptPane(state) {
			agyGuard = readAGYReceiptGuard(probe, ex, pane)
		}
		probeErr := probe.Err()
		stop()
		if probeErr == nil {
			lastState, known = state, state.Known
			if state.Dead || state.Known && (state.Command == "" || isShellCommand(state.Command)) {
				// Recheck the receipt in case the agent wrote it before exiting.
				agentExited = true
				continue
			}
		}
		_ = waitPRPoll(ctx, poll-time.Since(probeStart))
	}
	if !known {
		status = "pane unavailable and receipt unconfirmed"
	}
	err := parent.Err()
	if err == nil {
		err = context.DeadlineExceeded
	}
	return fmt.Errorf("pane %s did not confirm receipt of the %s task: %s after %s: %w", pane, kind, status, receiptElapsed(submitted), err)
}

func (o prLoopOptions) receiptTimeout() time.Duration {
	if o.TaskReceiptTimeout > 0 {
		return o.TaskReceiptTimeout
	}
	return defaultTaskReceiptTimeout
}

func receiptElapsed(started time.Time) time.Duration {
	return time.Since(started).Round(100 * time.Millisecond)
}
