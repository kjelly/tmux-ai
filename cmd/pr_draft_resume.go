package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/llmore/tmux-ai/internal/tmux"

	"github.com/llmore/tmux-ai/internal/procgroup"
)

type draftTaskReceipt struct {
	AcceptanceKey                                 string         `json:"acceptance_key,omitempty"`
	BoundCandidate                                bool           `json:"bound_candidate,omitempty"`
	Dispatch                                      *draftDispatch `json:"dispatch,omitempty"`
	Dir, Pane, Identity, Session, Checkout, CIDir string
	// Process is the pane process's start time and command line when the task
	// was saved. The pane PID survives an exec, so a launch shell that replaces
	// the agent keeps the PID and foreground group; the command line changes.
	Process    string
	DraftEvent string
	Isolated   bool
	// CheckoutSequence keeps later isolated branches from reusing this one.
	CheckoutSequence int
	// Submitted is when the task was saved, just before Enter. A resume that
	// still has to wait for the receipt reports elapsed time from it.
	Submitted time.Time
}

func (t *genericPRTask) canResumeDraftAfter(ctx context.Context, err error) bool {
	if t == nil || t.phase != prDraft || t.resumeReceipt == "" {
		return false
	}
	var queryErr *prQueryError
	// A task that may have reached a replacement process is not tied to the
	// recorded agent, so --observe must not wait for it.
	if errors.Is(err, errTaskAgentExited) || errors.Is(err, errDraftAssignmentChanged) || errors.Is(err, errPRSubmitForegroundChanged) ||
		errors.Is(err, errTaskUnpublished) {
		return false
	}
	return ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, errDraftHandoff) || errors.As(err, &queryErr) || errors.Is(err, errDraftReadyUpdate) || errors.Is(err, errPRPromptDelivery) || errors.Is(err, errDraftPaneUnverified)
}

func draftPaneIdentity(ctx context.Context, ex tmux.Executor, pane string) (string, error) {
	// #{session_id} is not used: it changes for a pane once its session joins a
	// session group (for example an -eink grouped session). The pane ID is
	// unique within one tmux server and the process ID detects a respawn.
	return ex.ExecContext(ctx, "display-message", "-p", "-t", pane, "#{socket_path}\n#{pane_id}\n#{pane_pid}")
}

// draftPaneIdentityMatches reports whether current names the same pane process
// as saved. A receipt saved before pane IDs were recorded has a session ID
// ("$…") on its second line; it matches on socket and process ID alone.
func draftPaneIdentityMatches(saved, current string) bool {
	if saved == current {
		return true
	}
	a := strings.Split(strings.TrimRight(saved, "\n"), "\n")
	b := strings.Split(strings.TrimRight(current, "\n"), "\n")
	if len(a) != 3 || len(b) != 3 || a[0] != b[0] || a[2] != b[2] {
		return false
	}
	return strings.HasPrefix(a[1], "$") || a[1] == b[1]
}

type draftTaskDelivery struct {
	guard prPaneGuard
	saved []byte
}

func (g *draftReadyGate) checkDraftTaskPane(ctx context.Context, ex tmux.Executor, task *genericPRTask, pane, action string, timeout time.Duration) (draftTaskDelivery, error) {
	data, err := readGenericPRReport(task.resumeReceipt)
	if err != nil {
		return draftTaskDelivery{}, err
	}
	var receipt draftTaskReceipt
	if task.receiptDigest != "" && draftReceiptDigest(data) != task.receiptDigest || json.Unmarshal(data, &receipt) != nil || receipt.Dir != task.dir || receipt.Pane != pane || receipt.DraftEvent != task.resumeDraftEvent {
		return draftTaskDelivery{}, fmt.Errorf("PR #%d saved Draft handoff changed before the %s; rerun with --observe to check the current task", g.number, action)
	}
	identity := strings.Split(strings.TrimRight(receipt.Identity, "\n"), "\n")
	pid, err := strconv.Atoi(identity[len(identity)-1])
	if len(identity) != 3 || err != nil || pid <= 0 {
		return draftTaskDelivery{}, fmt.Errorf("PR #%d saved Draft pane %s has an invalid process ID", g.number, pane)
	}
	paneCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	paneState, err := nativePRPaneStateContext(paneCtx, ex, pane)
	if err != nil {
		return draftTaskDelivery{}, err
	}
	if err := g.verifyDraftPane(paneCtx, ex, receipt, timeout, false); err != nil {
		return draftTaskDelivery{}, err
	}
	if err := verifyDirectPaneAgent(paneCtx, pid); err != nil {
		return draftTaskDelivery{}, err
	}
	return draftTaskDelivery{guard: prPaneGuard{pid: pid, command: paneState.Command}, saved: data}, nil
}

var errPRCIIndirectAgent = errors.New("the agent does not own its tmux pane")

// tmux can compare the pane PID as it sends Enter, but cannot atomically
// identify a foreground child of a launch shell. For automatic CI delivery,
// require the agent itself to hold the pane PID.
//
// tmux names the pane after the foreground group leader, so a group led by the
// pane PID means tmux's pane_current_command describes that process. Do not
// compare it with ps: ps truncates or expands names differently by platform.
func verifyDirectPaneAgent(ctx context.Context, pid int) error {
	group, err := paneForegroundGroup(ctx, pid)
	if err != nil {
		return err
	}
	if pid != group {
		return fmt.Errorf("%w; use exec in the launch command for automatic follow-ups", errPRCIIndirectAgent)
	}
	return nil
}

func (g *draftReadyGate) verifyDraftAgentOwnsPane(ctx context.Context, receipt draftTaskReceipt, timeout time.Duration) error {
	identity := strings.Split(strings.TrimRight(receipt.Identity, "\n"), "\n")
	pid, err := strconv.Atoi(identity[len(identity)-1])
	if len(identity) != 3 || err != nil || pid <= 0 {
		return fmt.Errorf("PR #%d saved Draft pane %s has an invalid process ID", g.number, receipt.Pane)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	err = verifyDirectPaneAgent(ctx, pid)
	if err != nil && !errors.Is(err, errPRCIIndirectAgent) {
		// ps could not answer: not a confirmed replacement.
		return fmt.Errorf("PR #%d could not verify the agent in Draft pane %s: %w: %w", g.number, receipt.Pane, errDraftPaneUnverified, err)
	}
	if err != nil {
		return err
	}
	if receipt.Process == "" {
		return fmt.Errorf("PR #%d saved Draft task has no agent process identity for CI delivery; omit --observe to send a new task", g.number)
	}
	process, err := draftPaneProcess(ctx, receipt.Identity)
	if err != nil {
		return fmt.Errorf("PR #%d could not verify the agent in Draft pane %s: %w: %w", g.number, receipt.Pane, errDraftPaneUnverified, err)
	}
	if process != receipt.Process {
		return fmt.Errorf("PR #%d Draft pane %s runs a different process than the recorded agent; omit --observe to send a new task", g.number, receipt.Pane)
	}
	return nil
}

// draftPaneProcess returns the start time and command line of the pane PID in
// a draft pane identity. Both are fixed for the life of one agent process.
func draftPaneProcess(ctx context.Context, identity string) (string, error) {
	parts := strings.Split(strings.TrimRight(identity, "\n"), "\n")
	pid, err := strconv.Atoi(parts[len(parts)-1])
	if len(parts) != 3 || err != nil || pid <= 0 {
		return "", fmt.Errorf("invalid pane process ID in %q", identity)
	}
	command := exec.CommandContext(ctx, "ps", "-o", "lstart=,args=", "-p", strconv.Itoa(pid))
	procgroup.Isolate(command)
	command.WaitDelay = 100 * time.Millisecond
	output, err := command.Output()
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return "", fmt.Errorf("read process of pane PID %d: %w", pid, err)
	}
	process := strings.Join(strings.Fields(string(output)), " ")
	if process == "" {
		return "", fmt.Errorf("pane PID %d has no process", pid)
	}
	image, err := procExecImage(pid)
	if err != nil {
		return "", err
	}
	return process + " " + image, nil
}

// draftProcRoot is where procExecImage reads process files; tests point it at
// a fixture.
var draftProcRoot = "/proc"

// procExecImage fingerprints the program image a PID currently runs. An exec
// keeps the PID, process group, start time and, for a rerun of the same
// command, the command line, but maps a new image: the kernel hands the new
// image fresh ASLR addresses (vDSO, stack, AT_RANDOM) in its auxiliary vector
// and stat. Without it a same-command exec cannot be told from the recorded
// agent, so an unreadable image is an error, never an empty identity.
func procExecImage(pid int) (string, error) {
	auxv, err := os.ReadFile(fmt.Sprintf("%s/%d/auxv", draftProcRoot, pid))
	if err != nil {
		return "", fmt.Errorf("read exec image of pane PID %d: %w", pid, err)
	}
	stat, err := os.ReadFile(fmt.Sprintf("%s/%d/stat", draftProcRoot, pid))
	if err != nil {
		return "", fmt.Errorf("read exec image of pane PID %d: %w", pid, err)
	}
	// comm may contain spaces; the fields after its closing parenthesis are
	// numbered from 3. Keep start stack (28) and the arg/env ranges (48-51).
	text := string(stat)
	end := strings.LastIndexByte(text, ')')
	if end < 0 || len(auxv) == 0 {
		return "", fmt.Errorf("exec image of pane PID %d is unreadable", pid)
	}
	fields := strings.Fields(text[end+1:])
	if len(fields) < 49 {
		return "", fmt.Errorf("exec image of pane PID %d is unreadable", pid)
	}
	return fmt.Sprintf("auxv=%x stat=%s,%s", auxv, fields[25], strings.Join(fields[45:49], ",")), nil
}

func (g *draftReadyGate) verifyDraftTaskDelivery(ctx context.Context, ex tmux.Executor, task *genericPRTask, pane, action string, timeout time.Duration, ciResult *prDraftCIHandoff, expected draftTaskDelivery) (prPaneGuard, error) {
	currentPane, err := g.checkDraftTaskPane(ctx, ex, task, pane, action, timeout)
	if err != nil {
		return prPaneGuard{}, err
	}
	if currentPane.guard != expected.guard || !bytes.Equal(currentPane.saved, expected.saved) {
		return prPaneGuard{}, fmt.Errorf("PR #%d pane %s or its Draft handoff changed during delivery; Enter was not sent", g.number, pane)
	}
	// Keep the GitHub check last. The agent owns the pane process, which tmux
	// can verify in the same command that sends Enter.
	revision, err := g.savedDraftRevision(ctx, task.receiptDigest, task.resumeDraftEvent)
	if err != nil {
		return prPaneGuard{}, err
	}
	if ciResult != nil && (revision.head != ciResult.Head || revision.base != ciResult.Base) {
		return prPaneGuard{}, fmt.Errorf("PR #%d %w; rerun with --observe to refresh CI", g.number, errDraftCIRevisionChanged)
	}
	current, err := readGenericPRReport(task.resumeReceipt)
	if err != nil {
		return prPaneGuard{}, err
	}
	if !bytes.Equal(current, expected.saved) {
		return prPaneGuard{}, fmt.Errorf("PR #%d saved Draft handoff changed before the %s; rerun with --observe to check the current task", g.number, action)
	}
	return expected.guard, nil
}

// verifyDraftAgentIdentity checks that the agent recorded with the task still
// holds its pane. It is local and fast, so pollDraftCI runs it again as the last
// step before the result is published, after every GitHub query.
func (g *draftReadyGate) verifyDraftAgentIdentity(ctx context.Context, ex tmux.Executor, task *genericPRTask, ciDir string, timeout time.Duration) error {
	data, err := readGenericPRReport(task.resumeReceipt)
	if err != nil {
		return err
	}
	var receipt draftTaskReceipt
	if task.receiptDigest != "" && draftReceiptDigest(data) != task.receiptDigest || json.Unmarshal(data, &receipt) != nil || receipt.Dir != task.dir || receipt.Pane != task.pane ||
		receipt.DraftEvent != task.resumeDraftEvent || receipt.CIDir != ciDir {
		return fmt.Errorf("PR #%d saved Draft handoff changed before publishing the CI result", g.number)
	}
	if err := g.verifyDraftPane(ctx, ex, receipt, timeout, true); err != nil {
		return err
	}
	// A foreground command name is not an identity: a launch shell can run a
	// replacement process in the same pane. Require the recorded agent to hold
	// the pane PID itself, as automatic follow-up delivery does.
	if err := g.verifyDraftAgentOwnsPane(ctx, receipt, timeout); err != nil {
		return err
	}
	return nil
}

// verifyDraftCIResult gates publishing a CI result: the Draft assignment and
// revision must still match, and the recorded agent must still hold its pane,
// since a result for a replaced agent has no reader.
//
// The agent is checked on both sides of the GitHub read. GitHub is slow, so a
// replacement that appears during it is caught by the second agent check; the
// GitHub read itself never runs between that check and the caller's publish.
// What remains is the few milliseconds after the last local check, which no
// ordering can close: the two requirements (GitHub last, agent last) cannot
// both hold, and a push or exec right after any check is indistinguishable from
// one right after publication. The result therefore names its HEAD and base and
// tells the agent to recheck the live revision (see draftCIFollowup), so a
// result that lost that race is corrected by its reader, not trusted.
// pollDraftCI runs this as the last step after staging the result and links it
// into place right after, so no readable result exists before the final check.
func (g *draftReadyGate) verifyDraftCIResult(ctx context.Context, ex tmux.Executor, task *genericPRTask, ciDir string, result *prDraftCIHandoff, timeout time.Duration) error {
	if err := g.verifyDraftAgentIdentity(ctx, ex, task, ciDir, timeout); err != nil {
		return err
	}
	// An expiry notice names no verdict: it must reach the task that is waiting
	// for it even though the pinned version it asked under no longer attests
	// the candidate. Only a result that reports checks needs a valid pin.
	if result == nil {
		return nil
	}
	revision, err := g.savedDraftRevision(ctx, task.receiptDigest, task.resumeDraftEvent)
	if errors.As(err, new(*draftRevisionChangedError)) {
		return errors.Join(errDraftCIRevisionChanged, err)
	}
	if err != nil {
		return err
	}
	if result != nil && (revision.head != result.Head || revision.base != result.Base) {
		return fmt.Errorf("%w: PR #%d %w; rerun with --observe to refresh CI", errPRPromptDelivery, g.number, errDraftCIRevisionChanged)
	}
	return g.verifyDraftAgentIdentity(ctx, ex, task, ciDir, timeout)
}

// The returned rollback undoes an unsent save. It reports whether a saved
// handoff from before the save is still offered to --observe. A previous task
// whose handoff it removes can no longer be resumed.
func (g *draftReadyGate) prepareDraftTaskReceipt(ctx context.Context, ex tmux.Executor, task *genericPRTask, managed *managedPRAgents, rejection *draftReadyRejection) (save func() error, rollback func(previous *genericPRTask) (bool, error), err error) {
	identity, err := draftPaneIdentity(ctx, ex, task.pane)
	if err != nil || strings.TrimSpace(identity) == "" {
		return nil, nil, fmt.Errorf("could not identify Draft pane %s", task.pane)
	}
	revision, err := g.readRevision(ctx)
	if err != nil {
		return nil, nil, err
	}
	// Check before even pasting the pointer. The final guard still runs
	// immediately before Enter or the socket write.
	if rejection != nil && (revision.draftEvent != rejection.draftEvent ||
		g.verifyRevision(revision, prDraft, rejection.draftReadyCandidate) != nil) {
		return nil, nil, errDraftRepairSuperseded
	}
	if revision.phase != prDraft {
		return nil, nil, fmt.Errorf("PR #%d changed phase before the Draft task could be saved", g.number)
	}
	dispatch := &draftDispatch{Head: revision.head, Base: revision.base}
	if managed != nil {
		dispatch.Model, dispatch.Issue = managed.draftModel, managed.issueDispatch
	}
	task.boundCandidate = task.boundCandidate && forgeFor(ctx).name() == "github"
	receipt := draftTaskReceipt{AcceptanceKey: g.acceptanceKey, BoundCandidate: task.boundCandidate, Dispatch: dispatch, Dir: task.dir, Pane: task.pane, Identity: identity, DraftEvent: revision.draftEvent}
	// Only automatic CI delivery relies on the agent's process identity, which
	// needs Linux procfs. A Draft task without a CI handoff must keep working on
	// platforms that lack it.
	if managed != nil && managed.draftCI != nil {
		process, err := draftPaneProcess(ctx, identity)
		if err != nil {
			return nil, nil, fmt.Errorf("could not identify the agent in Draft pane %s for CI delivery (needs readable /proc on Linux; run without --wait-ci elsewhere): %w", task.pane, err)
		}
		receipt.Process = process
	}
	if managed != nil {
		receipt.Session, receipt.Checkout, receipt.Isolated = managed.session, managed.checkout, managed.ownedCheckout
		receipt.CheckoutSequence = managed.checkoutSequence
		if managed.draftCI != nil {
			receipt.CIDir = managed.draftCI.dir
		}
	}
	path := filepath.Join(g.dir, "active-draft.json")
	previous, err := readGenericPRReport(path)
	if err != nil {
		return nil, nil, err
	}
	save = func() error {
		currentIdentity, err := draftPaneIdentity(ctx, ex, task.pane)
		if err != nil {
			return fmt.Errorf("verify Draft pane %s before saving its task: %w", task.pane, err)
		}
		if !draftPaneIdentityMatches(receipt.Identity, currentIdentity) {
			return fmt.Errorf("%w: Draft pane %s changed before saving its task", errPRSubmitRejected, task.pane)
		}
		if receipt.Process != "" {
			if currentProcess, err := draftPaneProcess(ctx, currentIdentity); err != nil || currentProcess != receipt.Process {
				return fmt.Errorf("%w: Draft pane %s agent changed before saving its task", errPRSubmitRejected, task.pane)
			}
		}
		receipt.Submitted = time.Now()
		dispatch.Started = receipt.Submitted.UTC().Format(time.RFC3339)
		data, err := json.Marshal(receipt)
		// Optional attribution must not make a previously readable handoff
		// exceed the report limit (e.g. a long saved process command line).
		if len(data) > maxReportSize && dispatch.Issue != nil && len(dispatch.Issue.Validation) > 0 {
			receipt.Dispatch = dispatch.withoutValidation()
			data, err = json.Marshal(receipt)
		}
		if len(data) > maxReportSize && dispatch.Issue != nil && dispatch.Issue.Skills != nil {
			receipt.Dispatch = receipt.Dispatch.withoutSkills()
			data, err = json.Marshal(receipt)
		}
		if len(data) > maxReportSize {
			withoutDispatch := receipt
			withoutDispatch.Dispatch = nil
			data, err = json.Marshal(withoutDispatch)
		}
		if err != nil {
			return err
		}
		if err := atomicReplaceFile(path, data); err != nil {
			return err
		}
		task.dispatch = dispatch
		task.resumeReceipt = path
		task.receiptDigest = draftReceiptDigest(data)
		task.resumeDraftEvent = receipt.DraftEvent
		return nil
	}
	var restorePrevious bool
	var old draftTaskReceipt
	if previous != nil && json.Unmarshal(previous, &old) == nil && old.Pane != "" && old.Identity != "" && old.DraftEvent == receipt.DraftEvent &&
		validDraftTempDir(old.Dir, "tmux-ai-pr-task-") {
		// A previous submission can still receive its receipt after a rejected
		// replacement. Resume verifies the old pane and waits if needed.
		received, err := os.Lstat(filepath.Join(old.Dir, "received"))
		restorePrevious = os.IsNotExist(err) || err == nil && received.IsDir()
	}
	rollback = func(previousTask *genericPRTask) (bool, error) {
		data, err := readGenericPRReport(path)
		if err != nil {
			return false, err
		}
		task.resumeReceipt = ""
		var current draftTaskReceipt
		if data == nil || json.Unmarshal(data, &current) != nil || current.Dir != task.dir {
			// The save did not happen, so any earlier handoff is untouched.
			return data != nil, nil
		}
		if restorePrevious {
			if err := atomicReplaceFile(path, previous); err != nil {
				return false, err
			}
			return true, nil
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return false, err
		}
		if previousTask != nil && previousTask.resumeReceipt == path {
			previousTask.resumeReceipt = ""
		}
		return false, nil
	}
	return save, rollback, nil
}

func (g *draftReadyGate) resumeDraftTask(ctx context.Context, ex tmux.Executor, pane string, managed *managedPRAgents, options prLoopOptions, out io.Writer) (*genericPRTask, error) {
	path := filepath.Join(g.dir, "active-draft.json")
	data, err := readGenericPRReport(path)
	if err != nil {
		return nil, err
	}
	var receipt draftTaskReceipt
	if data == nil || json.Unmarshal(data, &receipt) != nil || (pane != "" && receipt.Pane != pane) ||
		!validDraftTempDir(receipt.Dir, "tmux-ai-pr-task-") {
		return nil, fmt.Errorf("PR #%d has no resumable Draft task; omit --observe to send a new task", g.number)
	}
	if receipt.AcceptanceKey != g.acceptanceKey {
		return nil, errors.New("saved Draft acceptance settings changed. Resume with the original settings or start a fresh Draft task without --observe")
	}
	// The runner saves the task before Enter, so a runner that stopped while
	// waiting leaves no receipt yet. Resume that wait on the same pane below.
	received, err := os.Lstat(filepath.Join(receipt.Dir, "received"))
	pending := os.IsNotExist(err)
	if !pending && (err != nil || !received.IsDir()) {
		return nil, fmt.Errorf("PR #%d saved Draft task has an invalid receipt; inspect pane %s before retrying", g.number, receipt.Pane)
	}
	if pending {
		// The runner publishes the task file only after it sees the recorded
		// agent still in the foreground after Enter. A runner stopped before
		// that left a task no agent could read, so there is nothing to wait for.
		if _, err := os.Lstat(filepath.Join(receipt.Dir, "prompt.txt")); os.IsNotExist(err) {
			if retireErr := g.retireDraftTask(path, data, receipt, out); retireErr != nil {
				return nil, retireErr
			}
			return nil, fmt.Errorf("PR #%d saved Draft task was never published and its handoff was retired; inspect pane %s, then omit --observe to send a new task", g.number, receipt.Pane)
		}
	}
	if err := g.verifyDraftPane(ctx, ex, receipt, options.receiptTimeout(), !pending); err != nil {
		return nil, err
	}
	// The caller's phase context bounds both checks, including any backoff.
	verifyRevision := func() error {
		_, err := retryGitHubRead(ctx, out, fmt.Sprintf("PR #%d Draft recovery", g.number), options.PollInterval, func() (genericPRRevision, error) {
			return g.savedDraftRevision(ctx, draftReceiptDigest(data), receipt.DraftEvent)
		})
		return err
	}
	if err := verifyRevision(); err != nil {
		return nil, err
	}
	if managed != nil {
		if !strings.HasPrefix(receipt.Session, "$") || !filepath.IsAbs(receipt.Checkout) || receipt.Isolated != managed.options.IsolatedCheckout {
			return nil, fmt.Errorf("PR #%d saved Draft task does not match the managed checkout options", g.number)
		}
		if receipt.Isolated {
			cache, err := os.UserCacheDir()
			if err != nil || !privateChildDir(receipt.Checkout, filepath.Join(cache, "tmux-ai"), "pr-loop-") {
				return nil, fmt.Errorf("PR #%d saved Draft checkout is unavailable", g.number)
			}
		}
		if receipt.CIDir != "" {
			if !validDraftTempDir(receipt.CIDir, "tmux-ai-pr-ci-") {
				return nil, fmt.Errorf("PR #%d saved Draft CI task is unavailable", g.number)
			}
		}
	}
	if pending {
		// Leave the saved handoff and managed state untouched until the
		// receipt arrives, so another --observe can continue the same wait.
		submitted := receipt.Submitted
		if submitted.IsZero() {
			submitted = time.Now()
		}
		if err := g.verifySavedDraftProcess(ctx, receipt, options.receiptTimeout()); err != nil {
			return nil, err
		}
		fmt.Fprintf(out, "PR #%d: saved Draft task in pane %s has no receipt yet.\n", g.number, receipt.Pane)
		if err := waitForDraftTaskReceipt(ctx, ex, receipt.Pane, receipt.Dir, "generic PR", options, submitted, out); err != nil {
			if errors.Is(err, errLoopStopped) {
				return &genericPRTask{dir: receipt.Dir, pane: receipt.Pane, number: g.number, phase: prDraft, resumeReceipt: path, receiptDigest: draftReceiptDigest(data)}, err
			}
			if errors.Is(err, errTaskAgentExited) {
				// A replacement agent started in the same shell keeps the pane
				// identity but never read this task, so it cannot be resumed.
				if retireErr := g.retireDraftTask(path, data, receipt, out); retireErr != nil {
					err = errors.Join(err, retireErr)
				}
				return nil, fmt.Errorf("PR #%d saved Draft task was not received and its handoff was retired; inspect pane %s, then omit --observe to send a new task: %w", g.number, receipt.Pane, err)
			}
			return nil, fmt.Errorf("PR #%d saved Draft task is still unconfirmed; inspect pane %s, then rerun with --observe to keep waiting: %w", g.number, receipt.Pane, err)
		}
		if err := g.verifyDraftPane(ctx, ex, receipt, options.receiptTimeout(), false); err != nil {
			return nil, err
		}
		if err := verifyRevision(); err != nil {
			return nil, err
		}
	}
	// GitHub verification can outlast the original pane. Check its identity
	// again before adopting the saved task and CI state. A pane identity cannot
	// return once changed, so passing here means the pane and the Draft
	// assignment matched together when GitHub answered. An assignment that
	// changes after that is refused by accept through resumeDraftEvent.
	if err := g.verifyDraftPane(ctx, ex, receipt, options.receiptTimeout(), false); err != nil {
		return nil, err
	}
	if err := g.verifySavedDraftProcess(ctx, receipt, options.receiptTimeout()); err != nil {
		return nil, err
	}
	current, err := readGenericPRReport(path)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(current, data) {
		return nil, fmt.Errorf("PR #%d saved Draft handoff changed during verification; rerun with --observe to check the current task", g.number)
	}
	if managed != nil {
		if err := managed.adoptPRSession(ctx, g.url, g.number, receipt.Pane); err != nil {
			return nil, fmt.Errorf("adopt saved Draft pane %s: %w", receipt.Pane, err)
		}
		if receipt.CIDir != "" {
			managed.draftCI = &prDraftCI{dir: receipt.CIDir}
		}
		managed.adoptCheckout(receipt.Checkout, receipt.Isolated, g.number, receipt.CheckoutSequence)
		managed.activePane = receipt.Pane
		managed.draftModel, managed.issueDispatch = "", nil
		if receipt.Dispatch != nil {
			managed.draftModel, managed.issueDispatch = receipt.Dispatch.Model, receipt.Dispatch.Issue
		}
		managed.panes = map[prPhase]string{prDraft: receipt.Pane}
		if managed.options.ArchiveSessions {
			managed.adoptAgentSession(ctx, receipt.Pane)
		}
	}
	fmt.Fprintf(out, "PR #%d: resumed Draft handoff from pane %s.\n", g.number, receipt.Pane)
	return &genericPRTask{dispatch: receipt.Dispatch, dir: receipt.Dir, pane: receipt.Pane, number: g.number, phase: prDraft, url: g.url,
		boundCandidate: receipt.BoundCandidate, resumeReceipt: path, receiptDigest: draftReceiptDigest(data), resumeDraftEvent: receipt.DraftEvent, recordFinding: g.recordFinding}, nil
}

func (g *draftReadyGate) verifyDraftPane(ctx context.Context, ex tmux.Executor, receipt draftTaskReceipt, timeout time.Duration, requireForeground bool) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if requireForeground {
		if state, err := prForegroundAgentPane(ctx, ex, receipt.Pane); err != nil {
			if !state.Known {
				// tmux could not answer: that is not a confirmed foreground change.
				return fmt.Errorf("PR #%d could not verify Draft pane %s foreground; retry --observe after checking tmux: %w: %w", g.number, receipt.Pane, errDraftPaneUnverified, err)
			}
			return err
		}
	}
	identity, err := draftPaneIdentity(ctx, ex, receipt.Pane)
	if err != nil {
		return fmt.Errorf("PR #%d could not verify Draft pane %s; retry --observe after checking tmux: %w: %w", g.number, receipt.Pane, errDraftPaneUnverified, err)
	}
	if !draftPaneIdentityMatches(receipt.Identity, identity) {
		return fmt.Errorf("PR #%d Draft pane %s changed; omit --observe to send a new task", g.number, receipt.Pane)
	}
	return nil
}

// verifySavedDraftProcess refuses to credit a receipt to a
// program that replaced the recorded agent under the same pane PID. Only tasks
// with a CI handoff record that process.
func (g *draftReadyGate) verifySavedDraftProcess(ctx context.Context, receipt draftTaskReceipt, timeout time.Duration) error {
	if receipt.Process == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	process, err := draftPaneProcess(ctx, receipt.Identity)
	if err != nil {
		return fmt.Errorf("PR #%d could not verify the agent in Draft pane %s; retry --observe: %w: %w", g.number, receipt.Pane, errDraftPaneUnverified, err)
	}
	if process != receipt.Process {
		return fmt.Errorf("PR #%d Draft pane %s runs a different process than the recorded agent; confirm the old task stopped before redispatch", g.number, receipt.Pane)
	}
	return nil
}

// retireDraftTask removes a saved Draft task that its agent exited without
// receiving, together with its task and CI handoff directories. It leaves a
// handoff that another runner replaced while this one waited.
func (g *draftReadyGate) retireDraftTask(path string, saved []byte, receipt draftTaskReceipt, out io.Writer) error {
	current, err := readGenericPRReport(path)
	if err != nil {
		return fmt.Errorf("retire unreceived Draft task: %w", err)
	}
	if !bytes.Equal(current, saved) {
		return nil
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("retire unreceived Draft task: %w", err)
	}
	for _, dir := range []struct{ path, prefix string }{{receipt.Dir, "tmux-ai-pr-task-"}, {receipt.CIDir, "tmux-ai-pr-ci-"}} {
		if dir.path != "" && validDraftTempDir(dir.path, dir.prefix) {
			if err := os.RemoveAll(dir.path); err != nil {
				fmt.Fprintf(out, "Could not remove unreceived Draft task directory %q: %v\n", dir.path, err)
			}
		}
	}
	return nil
}

func (g *draftReadyGate) savedDraftRevision(ctx context.Context, id, event string) (genericPRRevision, error) {
	v, _, err := g.pinnedVersion(id, event)
	if err != nil {
		return genericPRRevision{}, err
	}
	if v.Head == "" {
		return g.readDraftTaskAssignment(ctx, event)
	}
	rev, err := g.readRevision(ctx)
	return rev, g.checkPin(v, rev, err)
}

func (g *draftReadyGate) readDraftTaskAssignment(ctx context.Context, draftEvent string) (genericPRRevision, error) {
	revision, err := g.readRevision(ctx)
	if err != nil {
		return genericPRRevision{}, err
	}
	if revision.phase != prDraft || revision.draftEvent != draftEvent {
		return genericPRRevision{}, fmt.Errorf("PR #%d %w; omit --observe to send a new task", g.number, errDraftAssignmentChanged)
	}
	return revision, nil
}

// errDraftPaneUnverified means tmux could not answer, not that the pane changed.
var errDraftPaneUnverified = errors.New("Draft pane could not be queried")
var errDraftAssignmentChanged = errors.New("has a new Draft assignment")
var errDraftCIRevisionChanged = errors.New("HEAD or base changed before publishing CI results")

func validDraftTempDir(dir, prefix string) bool {
	root, err := filepath.Abs(os.TempDir())
	return err == nil && privateChildDir(dir, root, prefix)
}

func privateChildDir(dir, root, prefix string) bool {
	if !filepath.IsAbs(dir) || filepath.Dir(dir) != root || !strings.HasPrefix(filepath.Base(dir), prefix) {
		return false
	}
	info, err := os.Lstat(dir)
	return err == nil && info.IsDir() && info.Mode().Perm()&0o077 == 0
}

func (t *genericPRTask) forgetDraftTask(out io.Writer) {
	if t.resumeReceipt == "" {
		return
	}
	data, err := readGenericPRReport(t.resumeReceipt)
	var receipt draftTaskReceipt
	if err == nil && data != nil && json.Unmarshal(data, &receipt) == nil && receipt.Dir == t.dir {
		if err := os.Remove(t.resumeReceipt); err != nil && !os.IsNotExist(err) {
			fmt.Fprintf(out, "Could not remove Draft task receipt %q: %v\n", t.resumeReceipt, err)
		}
	}
}

func (t *genericPRTask) verifyStopPane(ctx context.Context, ex tmux.Executor, o prLoopOptions) error {
	data, err := readGenericPRReport(t.resumeReceipt)
	if err != nil {
		return err
	}
	var receipt draftTaskReceipt
	if json.Unmarshal(data, &receipt) != nil || receipt.Dir != t.dir || receipt.Pane != t.pane || t.receiptDigest != "" && draftReceiptDigest(data) != t.receiptDigest {
		return errors.New("saved Draft task changed")
	}
	g := draftReadyGate{number: t.number}
	if err := g.verifyDraftPane(ctx, ex, receipt, o.receiptTimeout(), true); err != nil {
		return err
	}
	return g.verifySavedDraftProcess(ctx, receipt, o.receiptTimeout())
}
