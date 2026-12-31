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

// prPaneGuard identifies the agent that owns a tmux pane.
type prPaneGuard struct {
	pid     int
	command string
}

type genericPRTask struct {
	dispatch         *draftDispatch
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
	refreshCandidate bool
	baseRefreshOnly  bool
	readyDraftEvent  string
	resumeReceipt    string
	receiptDigest    string
	boundCandidate   bool
	acceptancePassed bool
	resumeDraftEvent string
	// Repair handoff state; see pr_generic_repair.go.
	repair, pendingRepair, staleRepair *genericPRBlocker
	repairSince                        time.Time
	repairTimeout                      time.Duration
	repairInTime                       bool
	repairWarning                      string
	now                                func() time.Time
}

const maxReportSize = 4096

// Generic reports are small, atomically published files in the active task.
func readGenericPRReport(path string) ([]byte, error) {
	return readTaskReport(path, maxReportSize)
}

func readTaskReport(path string, limit int64) ([]byte, error) {
	return readNewTaskReport(path, limit, nil)
}

// A reviewer publishes by rename. Identify the file actually opened so a
// replacement racing the read is never mistaken for the rejected file.
func readNewTaskReport(path string, limit int64, previous *os.FileInfo) ([]byte, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return nil, fmt.Errorf("invalid generic PR report file")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	if previous != nil {
		current, err := file.Stat()
		if err != nil {
			return nil, err
		}
		if *previous != nil && os.SameFile(*previous, current) {
			return nil, nil
		}
		*previous = current
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("generic PR report is too large")
	}
	return data, nil
}

func publishTaskResult(path, message string, beforeLink func() error) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".result-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	_, writeErr := file.WriteString(message)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	// The staged file is not the result a reader polls for. Run the final
	// verification only now, so nothing but the link follows it.
	if beforeLink != nil {
		if err := beforeLink(); err != nil {
			return err
		}
	}
	// Publish the complete result once, including across concurrent observers.
	if err := os.Link(file.Name(), path); !errors.Is(err, os.ErrExist) {
		return err
	}
	return nil
}

func newGenericPRTask(number int, phase prPhase, url string) (*genericPRTask, error) {
	dir, err := newAgentTaskDir("tmux-ai-pr-task-")
	if err != nil {
		return nil, err
	}
	return &genericPRTask{dir: dir, boundCandidate: phase == prDraft, number: number, phase: phase, url: url}, nil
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

func (t *genericPRTask) baseRefreshPrompt(change *draftRevisionChangedError) string {
	t.baseRefreshOnly = true
	return fmt.Sprintf("PR #%d (%s) needs fresh independent review because its live base moved from %s to %s. "+
		"Do not merge, enqueue, enable auto-merge or report manual readiness. Verify on GitHub that the PR is still open and Ready at HEAD %s. "+
		"If HEAD changed, report a blocker. Otherwise, while still Ready, use the repair.json handoff below to return it to Draft. "+
		"Request revalidation against the current live base even if no code change is needed. Base movement alone requires neither a rebase nor a blocker.",
		t.number, t.url, change.base, change.readyBase, change.head)
}

func (t *genericPRTask) send(ctx context.Context, ex tmux.Executor, pane, prompt string, options prLoopOptions, out io.Writer, beforeEnter func() error) error {
	t.pane = pane
	if !t.baseRefreshOnly {
		prompt += t.closeRecommendationInstructions()
	}
	prompt += t.blockerInstructions() + t.repairInstructions()
	note := t.mergeAuthorization(options)
	if t.phase == prDraft {
		if options.RunnerPush {
			prompt = strings.Replace(prompt, draftPushInstruction, "commit locally and hand off the commit as described below", 1)
			prompt += fmt.Sprintf(` No agent push or PR edit. For each local repair (including retained commits), atomically write {"sha":"<full git rev-parse HEAD>"} to %q. Wait for the runner to remove that request and verify GitHub shows that SHA before CI or candidate verification. Keep the checkout unchanged while waiting.`, filepath.Join(t.dir, "publish.json"))
		}
		prompt += skillReportNotice + validationNotice("Finish reporting before draft-candidate submit.") + t.readyCandidateInstructions()
		if options.AcceptanceCommand != "" {
			prompt += fmt.Sprintf("After begin the runner performs external acceptance. Before submit, wait for %q and confirm result passed for the pinned HEAD and live base. Never write this file or run the command yourself. On a non-pass, stop and report the result to the operator without attempting repair or submitting verified. No PR comment is needed.\n", filepath.Join(t.dir, acceptanceFile))
		}
		note = " Use draft-candidate begin and submit for this prompt.txt only."
	}
	if t.phase == prReady && !t.baseRefreshOnly && options.ReadyToMergeLabel != "" {
		prompt += t.readyToMergeInstructions()
	}
	err := sendAgentTask(ctx, ex, pane, t.dir, "generic PR", prompt, note, options, out, beforeEnter, t.phase == prDraft && beforeEnter != nil)
	if t.phase == prReady && errors.Is(err, errTaskAgentExited) {
		// A Ready agent can acknowledge and exit after queuing the PR. Draft
		// tasks must stay associated with the process that received them.
		if info, statErr := os.Lstat(filepath.Join(t.dir, "received")); statErr == nil && info.IsDir() {
			return nil
		}
	}
	return err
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
	if err != nil || state.InMode || state.runSocket != "" {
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
	verify := func(ctx context.Context) (prPaneGuard, error) {
		return gate.verifyDraftTaskDelivery(ctx, ex, t, t.pane, "idle reminder", options.receiptTimeout(), nil, delivery)
	}
	guard, err := verify(ctx)
	if err != nil {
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
	if err := submitDraftReminder(ctx, ex, t.pane, styled, prompt, options.SubmitDelay, guard, verify); err != nil {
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
	return keepAgentTask(ctx, ex, fmt.Sprintf("PR #%d", t.number), t.pane, t.dir, out)
}

func keepAgentTask(ctx context.Context, ex tmux.Executor, label, pane, dir string, out io.Writer) bool {
	probe, cancel := context.WithTimeout(context.WithoutCancel(ctx), taskReceiptProbeInterval)
	defer cancel()
	state := readPaneStateContext(probe, ex, pane)
	if state.Known && (state.Dead || isShellCommand(state.Command)) {
		return false
	}
	fmt.Fprintf(out, "%s: kept task directory %q because pane %s may still be using it; remove it after the agent stops.\n", label, dir, pane)
	return true
}

const (
	defaultTaskReceiptTimeout = 5 * time.Minute
	taskReceiptWarning        = time.Minute
	taskReceiptProbeInterval  = 250 * time.Millisecond
)

var errTaskAgentExited = errors.New("agent exited before confirming task receipt")

// draftTaskStagedPrompt holds a recorded Draft task until Enter is known to
// have reached the recorded agent. --observe never waits for a task left here.
const draftTaskStagedPrompt = "prompt.pending"

var errTaskUnpublished = errors.New("submitted task file could not be published")

// sendAgentTask writes the task to dir and submits a short pointer to it.
// With publishAfterEnter, the task file appears only after the foreground
// sample following Enter still shows the recorded agent. tmux cannot keep a
// replacement process from reading the pasted pointer and Enter, so a
// replacement detected after Enter finds no task to carry out.
func sendAgentTask(ctx context.Context, ex tmux.Executor, pane, dir, kind, prompt, note string, options prLoopOptions, out io.Writer, beforeEnter func() error, publishAfterEnter bool) error {
	// Every PR task an agent receives passes here, after agent startup and
	// the final GitHub verification: a person's needs-human label stops the
	// handoff. An issue task has no PR yet.
	if options.Number > 0 {
		if err := checkPersonPause(ctx, options, options.Number, out); err != nil {
			return err
		}
	}
	path := filepath.Join(dir, "prompt.txt")
	staged := path
	if publishAfterEnter {
		staged = filepath.Join(dir, draftTaskStagedPrompt)
	}
	receipt := filepath.Join(dir, "received")
	started := time.Now()
	if err := os.WriteFile(staged, []byte(agentTaskDocument(prompt, receipt)), 0o600); err != nil {
		return fmt.Errorf("write %s task: %w", kind, err)
	}
	pointer := agentTaskPointer(kind, path, note, publishAfterEnter)
	guard, reachedEnter := beforeEnter, false
	if publishAfterEnter {
		guard = func() error {
			if err := beforeEnter(); err != nil {
				return err
			}
			reachedEnter = true
			return nil
		}
	}
	req := loopRunRequest{Prompt: pointer, TaskFile: path}
	err := submitPRPrompt(ctx, ex, pane, req, options.SubmitDelay, nil, guard)
	if publishAfterEnter {
		if err == nil || reachedEnter && !errors.Is(err, errPRSubmitForegroundChanged) && !errors.Is(err, errPRSubmitRejected) {
			// Enter reached the recorded agent, or the outcome is ambiguous and
			// --observe may still wait for the recorded agent's receipt. A
			// failure before Enter leaves nothing to publish.
			if publishErr := os.Rename(staged, path); publishErr != nil {
				err = errors.Join(err, fmt.Errorf("%w: %w", errTaskUnpublished, publishErr))
			}
		} else if removeErr := os.Remove(staged); removeErr != nil && !os.IsNotExist(removeErr) {
			fmt.Fprintf(out, "Could not remove unpublished %s task %q: %v\n", kind, staged, removeErr)
		}
	}
	if err != nil {
		status := "submission failed"
		if errors.Is(err, errPRSubmitRejected) {
			status = "submission was rejected by tmux"
		} else if errors.Is(err, errPRSubmitForegroundChanged) {
			status = "submission may have reached a replacement process"
		} else if errors.Is(err, errTaskUnpublished) {
			status = "task file could not be published"
		}
		return fmt.Errorf("%s task %s in pane %s after %s; inspect the pane before retrying: %w", kind, status, pane, receiptElapsed(started), err)
	}
	item := fmt.Sprintf("PR #%d", options.Number)
	if t := timingFor(ctx); t != nil && t.item != "" {
		item = t.item
	}
	startedLoopItem(ctx, fmt.Sprintf("%s %s task in pane %s, waiting for receipt and agent handoff", item, kind, pane))
	if publishAfterEnter {
		return waitForDraftTaskReceipt(ctx, ex, pane, dir, kind, options, time.Now(), out)
	}
	return waitForTaskReceipt(ctx, ex, pane, dir, kind, options, time.Now(), out)
}

// agentTaskDocument puts the receipt step first, where a long task such as a
// review follow-up cannot bury it, and repeats it at the end for an agent that
// started working without it. A late receipt still beats a timeout.
func agentTaskDocument(prompt, receipt string) string {
	quoted := strconv.Quote(receipt)
	return "Receipt first: after reading this entire task and before running any other command or editing any file, " +
		"create the empty directory " + quoted + " to confirm receipt. Then carry out the task.\n\n" +
		prompt +
		"\n\nReminder: if the directory " + quoted + " does not exist yet, create it now, before continuing.\n"
}

// mergeAuthorization is pasted with a Ready task that may merge. An agent's
// approval reviewer, such as Codex's auto review, judges a command that leaves
// its sandbox by the user message alone; a merge authorized only in the task
// file was refused as unauthorized (PR #90). A label-only Ready task and a
// Draft task get none.
func (t *genericPRTask) mergeAuthorization(options prLoopOptions) string {
	if t.phase != prReady || t.baseRefreshOnly || options.ReadyToMergeLabel != "" {
		return ""
	}
	return options.forgeCommands().mergeAuthorization(t.number, t.url)
}

// agentTaskPointer is the short text pasted into the pane. It names the
// receipt step so an agent that skims the file still confirms receipt first.
// note carries what the agent's approval reviewer must see in the user
// message itself.
func agentTaskPointer(kind, path, note string, publishAfterEnter bool) string {
	promptKind := strings.TrimPrefix(kind, "generic ")
	pointer := "Read the entire tmux-ai " + promptKind + " task at " + strconv.Quote(path) +
		" and follow its instructions; confirm receipt as its first step says before any other work." + note
	if publishAfterEnter {
		pointer += " If the file does not exist yet, wait up to one minute for it; if it never appears, do nothing and return to the input prompt."
	}
	return pointer
}

// waitForTaskReceipt continues to require an on-disk receipt, including when
// the AGY activity check grants more time on the original pane.
func waitForTaskReceipt(parent context.Context, ex tmux.Executor, pane, dir, kind string, options prLoopOptions, submitted time.Time, out io.Writer) error {
	return waitForReceipt(parent, ex, pane, dir, kind, options, submitted, out, nil)
}

// draft is nil unless the task is a recorded Draft handoff.
func waitForReceipt(parent context.Context, ex tmux.Executor, pane, dir, kind string, options prLoopOptions, submitted time.Time, out io.Writer, draft *draftReceiptWatch) error {
	timeout := options.receiptTimeout()
	receipt := filepath.Join(dir, "received")
	fmt.Fprintf(out, "Waiting up to %s for pane %s to confirm receipt of the %s task.\n", timeout, pane, kind)
	deadline := time.Now().Add(timeout)
	// The deadline moves for the AGY assessment, for one AGY extension and while
	// a Draft agent is seen working; parent bounds the last. Each move cancels
	// the previous context, and so does return.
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
			if draft.replaced(parent) {
				return fmt.Errorf("pane %s: another process replaced the agent; its receipt of the %s task is not trusted: %w", pane, kind, errTaskAgentExited)
			}
			return nil
		case err == nil:
			return fmt.Errorf("invalid %s task receipt from pane %s", kind, pane)
		case !os.IsNotExist(err):
			return fmt.Errorf("read %s task receipt from pane %s: %w", kind, pane, err)
		}
		if agentExited {
			return fmt.Errorf("pane %s: %s task not received after %s: %w", pane, kind, receiptElapsed(submitted), errTaskAgentExited)
		}
		if draft != nil && stopRequested(parent) {
			return errLoopStopped
		}
		if parent.Err() == nil && ctx.Err() != nil && draft.stillWorking() {
			deadline = time.Now().Add(draft.window)
			setDeadline(deadline)
			if !draft.extended {
				draft.extended = true
				limit, _ := parent.Deadline()
				fmt.Fprintf(out, "Pane %s: no receipt after %s, but the original agent still looks busy; waiting up to %s more while it works. The task is not resent.\n", pane, receiptElapsed(submitted), time.Until(limit).Round(time.Second))
			}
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
			if state.runSocket != "" {
				busy, err := state.runRequest(ctx, loopRunRequest{})
				if err != nil {
					return fmt.Errorf("%w: %w", errTaskAgentExited, err)
				}
				if !busy {
					agentExited = true
					continue
				}
				draft.busy()
			}
			if state.Dead || state.Known && (state.Command == "" || isShellCommand(state.Command)) {
				// Recheck the receipt in case the agent wrote it before exiting.
				agentExited = true
				continue
			}
			if draft.replaced(ctx) {
				agentExited = true
				continue
			}
			draft.sample(ctx, deadline)
		}
		_ = waitPRPoll(ctx, poll-time.Since(probeStart))
	}
	if !known {
		status = "pane unavailable and receipt unconfirmed"
	} else if status == "receipt still pending" {
		status = draft.status(status)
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
