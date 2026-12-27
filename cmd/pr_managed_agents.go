package cmd

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/llmore/tmux-ai/internal/agentsession"
	"github.com/llmore/tmux-ai/internal/tmux"
)

type managedPRAgents struct {
	draftModel    string
	issueDispatch *issueDispatch
	executor      tmux.Executor
	options       prLoopOptions
	out           io.Writer

	checkout         string
	ownedCheckout    bool
	checkoutSequence int
	isolatedRevision isolatedPRRevision
	checkedOutPR     int
	prURL            string
	session          string
	sessionName      string
	sessionAnchor    string
	panes            map[prPhase]string
	activePane       string
	runPanes         map[string]paneState
	panePIDs         map[string]int
	handoff          agentWait
	draftCI          *prDraftCI
	// launches maps each managed pane to its native session record.
	launches map[string]*agentsession.Record
	// pendingArchives holds launches whose session archive failed; their
	// panes and checkout are kept for a retry. The checkout stays even after
	// a retry archives them.
	pendingArchives []string
	// adoptedCheckout marks a dedicated checkout taken over from an earlier
	// runner; it is never removed automatically.
	adoptedCheckout bool
	// unrecordedPanes holds panes kept because they have no launch record;
	// nothing can archive them, so their checkout is kept as well.
	unrecordedPanes []string
}

var errPRAgentStartup = errors.New("agent startup failed; PR prompt was not sent")
var errPRPromptPreparation = errors.New("prepare PR task; prompt was not sent")
var errPRPromptDelivery = errors.New("deliver PR task")

// errPRAgentNeedsConfirmation reports a folder trust prompt (or a similar
// startup menu) that only a person can answer. The runner keeps the pane and
// does not send the task.
var errPRAgentNeedsConfirmation = errors.New("agent is waiting for a manual confirmation (folder trust prompt); the pane was kept and the PR prompt was not sent")

// errPRAgentUpdateMenu reports an agent update menu left on the screen at
// startup. The runner never picks an option: "Update now" runs a remotely
// downloaded install script, and the other choices belong to the user.
var errPRAgentUpdateMenu = errors.New("agent startup stopped at an update menu that needs a person")

// prStartupUpdateMenu matches the update menu of Codex: the "Update available"
// banner, or its "Update now" / "Skip until next version" options.
var prStartupUpdateMenu = regexp.MustCompile(`(?i)^(?:update available\b|[›❯>]?` + prHorizontalSpace + `*(?:[0-9]+[.)]` + prHorizontalSpace + `*)?(?:update now\b|skip until next version\b))`)

// managedPRStartupUpdateMenu returns the first screen line of an update menu,
// or "" when the bottom of the screen shows none. A menu needs the banner or
// "Update now" plus a skip option, so a prompt that merely mentions an update
// is not stopped.
func managedPRStartupUpdateMenu(screen string) string {
	lines := strings.Split(strings.TrimRight(screen, " \t\r\n"), "\n")
	first, banner, update, skip := "", false, false, false
	for _, line := range lines[max(0, len(lines)-20):] {
		line = strings.TrimSpace(line)
		if !prStartupUpdateMenu.MatchString(line) {
			continue
		}
		if first == "" {
			first = line
		}
		lower := strings.ToLower(strings.TrimLeft(line, "›❯> 0123456789.)\t"))
		switch {
		case strings.HasPrefix(lower, "update available"):
			banner = true
		case strings.HasPrefix(lower, "update now"):
			update = true
		case strings.HasPrefix(lower, "skip until next version"):
			skip = true
		}
	}
	if (banner && (update || skip)) || (update && skip) {
		return first
	}
	return ""
}

// prStartupStable is how long an input prompt must stay up, without a trust
// prompt, before the task is sent. Codex draws its input prompt about a second
// before its folder trust prompt, so the window must outlast that gap.
var prStartupStable = 2 * time.Second

// prStartupTrustPrompt matches the folder trust prompts of Claude Code ("Do you
// trust this folder?", "❯ No, exit") and Codex ("Trust this folder?", "Trust
// and continue"), and of Pi ("Trust project folder?").
var prStartupTrustPrompt = regexp.MustCompile(`(?i)\btrust (?:the files in )?this (?:folder|directory)\b|\btrust project folder\?|\btrust and continue\b|^[›❯>]` + prHorizontalSpace + `*(?:[0-9]+[.)]` + prHorizontalSpace + `*)?(?:yes, i trust|no, exit)\b`)

// managedPRStartupTrustPrompt reports whether the bottom of the screen shows a
// trust prompt. It applies only during startup, where no transcript exists yet.
func managedPRStartupTrustPrompt(screen string) bool {
	lines := strings.Split(strings.TrimRight(screen, " \t\r\n"), "\n")
	for _, line := range lines[max(0, len(lines)-20):] {
		if prStartupTrustPrompt.MatchString(strings.TrimSpace(line)) {
			return true
		}
	}
	return false
}

// prStartupGate turns screens into a startup decision. Readiness needs
// positive evidence: an input prompt that stayed up for prStartupStable
// without any trust prompt.
type prStartupGate struct{ promptSince time.Time }

func (g *prStartupGate) observe(screen string, now time.Time) (bool, error) {
	if managedPRStartupTrustPrompt(screen) {
		return false, errPRAgentNeedsConfirmation
	}
	if first := managedPRStartupUpdateMenu(screen); first != "" {
		return false, fmt.Errorf("%w: the screen shows %q", errPRAgentUpdateMenu, first)
	}
	if !managedPRStartupReady(screen) {
		g.promptSince = time.Time{}
		return false, nil
	}
	if g.promptSince.IsZero() {
		g.promptSince = now
	}
	return now.Sub(g.promptSince) >= prStartupStable, nil
}

func managedPRStartupReady(screen string) bool {
	activity, _ := inspectPRPaneScreen(screen)
	return activity == prPanePrompt
}

func (a *managedPRAgents) send(ctx context.Context, number int, phase prPhase, prompt string, deliver prPaneSender) error {
	if a.activePane != "" {
		// The last agent can still be finishing its turn after changing PR state.
		if err := a.waitForActiveAgent(ctx); err != nil {
			return fmt.Errorf("%w: wait for active pane: %w", errPRPromptDelivery, err)
		}
	}
	readyHandoff := !a.options.IsolatedCheckout && phase == prReady && a.checkedOutPR == number &&
		a.activePane != "" && a.activePane == a.panes[prDraft]
	var target prCheckoutTarget
	var head string
	if readyHandoff {
		var err error
		target, head, err = a.prepareReadyHandoff(ctx, number)
		if err != nil {
			return fmt.Errorf("%w: %w", errPRBranchPreparation, err)
		}
	} else if a.options.IsolatedCheckout {
		var err error
		target, head, err = a.prepareIsolatedCheckout(ctx, number)
		if err != nil {
			return fmt.Errorf("%w: %w", errPRBranchPreparation, err)
		}
	} else {
		if err := a.prepareCheckout(ctx, number); err != nil {
			return fmt.Errorf("%w: %w", errPRBranchPreparation, err)
		}
	}
	if target.URL != "" {
		a.prURL = target.URL
	}
	pane := a.panes[phase]
	if pane == "" {
		// The wait and checkout above can take minutes: a person may have
		// paused the PR meanwhile.
		if err := checkPersonPause(ctx, a.options, number, a.out); err != nil {
			return err
		}
		var err error
		pane, err = a.startAgent(ctx, number, phase)
		if err != nil {
			return fmt.Errorf("%w: %w", errPRAgentStartup, err)
		}
	}
	if readyHandoff {
		// Agent startup can take time. Verify the pinned head again before
		// sending the prompt, even when the checkout was already current.
		if err := a.verifyReadyHandoff(ctx, target, head); err != nil {
			return fmt.Errorf("%w: %w", errPRBranchPreparation, err)
		}
	}
	if a.options.IsolatedCheckout {
		if err := a.verifyIsolatedCheckout(ctx, target, head); err != nil {
			return fmt.Errorf("%w: %w", errPRBranchPreparation, err)
		}
	}
	var nextCI *prDraftCI
	if phase == prDraft && a.options.WaitDraftCI {
		nextCI = &prDraftCI{}
		if !a.options.GenericPrompts {
			// Custom prompts have no generic task receipt to pin the assignment.
			if target.URL == "" {
				var err error
				target, err = queryPRCheckoutTarget(ctx, a.options.Repo, number)
				if err != nil {
					return fmt.Errorf("%w: prepare CI handoff: %w", errPRPromptPreparation, err)
				}
			}
			revision, err := readGenericPRRevision(ctx, target.URL, number)
			if err != nil {
				return fmt.Errorf("%w: prepare CI handoff: %w", errPRPromptPreparation, err)
			}
			if err := validateCIDraftAssignment(revision, number, nil); err != nil {
				return fmt.Errorf("%w: %w", errPRPromptPreparation, err)
			}
			nextCI.prURL, nextCI.draftEvent = target.URL, &revision.draftEvent
		}
		dir, err := os.MkdirTemp("", "tmux-ai-pr-ci-")
		if err != nil {
			return err
		}
		nextCI.dir = dir
		prompt += nextCI.prompt()
	}
	previousCI := a.draftCI
	a.draftCI = nextCI
	if err := a.markCodexDispatch(pane); err != nil {
		return err
	}
	err := deliver(ctx, pane, prompt)
	if errors.Is(err, errPRPromptPreparation) {
		a.clearDraftCI()
		a.draftCI = previousCI
		return err
	}
	a.removeDraftCI(previousCI)
	if err != nil {
		return err
	}
	a.activePane = pane
	return nil
}

func (a *managedPRAgents) prepareCheckout(ctx context.Context, number int) error {
	return forgeFor(ctx).preparePR(ctx, a, number)
}

func (githubForge) preparePR(ctx context.Context, a *managedPRAgents, number int) error {
	target, err := queryPRCheckoutTarget(ctx, a.options.Repo, number)
	if err != nil {
		return err
	}
	if a.checkout == "" {
		a.checkout, err = os.Getwd()
		if err != nil {
			return fmt.Errorf("read current working directory: %w", err)
		}
		fmt.Fprintf(a.out, "Using caller PR checkout: %s\n", a.checkout)
	}
	current, err := a.runCheckoutCommand(ctx, "git", "branch", "--show-current")
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(current)) == "" {
		return fmt.Errorf("checkout %q has detached HEAD; select a branch before preparing PR #%d", a.checkout, number)
	}
	status, err := a.runCheckoutCommand(ctx, "git", "status", "--porcelain=v1", "--untracked-files=normal", "--ignore-submodules=none")
	if err != nil {
		return err
	}
	branchRef := "refs/heads/" + target.HeadRefName
	if _, err := a.runCheckoutCommand(ctx, "git", "check-ref-format", branchRef); err != nil {
		return err
	}
	if len(status) != 0 {
		return fmt.Errorf("checkout %q has uncommitted changes; cannot prepare %s", a.checkout, branchRef)
	}
	worktree, err := prBranchWorktree(ctx, a.checkout, target.HeadRefName)
	if err != nil {
		return err
	}
	if worktree != "" {
		root, err := a.runCheckoutCommand(ctx, "git", "rev-parse", "--show-toplevel")
		if err != nil {
			return err
		}
		if filepath.Clean(strings.TrimSuffix(string(root), "\n")) != filepath.Clean(worktree) {
			return fmt.Errorf("%s is checked out in worktree %q", branchRef, worktree)
		}
	}
	head, err := queryPRCheckoutHead(ctx, target.URL)
	if err != nil {
		return err
	}
	local, err := a.runCheckoutCommand(ctx, "git", "rev-parse", "--verify", "--quiet", branchRef)
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 {
			return err
		}
		if err := switchPRBranch(ctx, a.checkout, target, a.out); err != nil {
			return err
		}
	} else {
		localHead := strings.TrimSpace(string(local))
		if localHead != head {
			if err := a.checkPRFastForward(ctx, target, localHead, head); err != nil {
				return err
			}
		}
		if strings.TrimSpace(string(current)) != target.HeadRefName {
			if _, err := a.runCheckoutCommand(ctx, "git", "switch", "--no-overwrite-ignore", "--", target.HeadRefName); err != nil {
				return err
			}
		}
		if localHead != head {
			if err := a.mergePRFastForward(ctx, target, localHead, head); err != nil {
				return err
			}
		}
	}
	a.checkedOutPR = number
	a.prURL = target.URL
	return a.verifyReadyHandoff(ctx, target, head)
}

func (a *managedPRAgents) runCheckoutCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	if a.ownedCheckout {
		return runOwnedCheckoutCommand(ctx, a.checkout, name, args...)
	}
	return runPRCheckoutCommand(ctx, a.checkout, name, args...)
}

func (a *managedPRAgents) cloneRepository(ctx context.Context, baseURL, kind string) error {
	cache, err := os.UserCacheDir()
	if err != nil {
		return err
	}
	cache = filepath.Join(cache, "tmux-ai")
	if err := os.MkdirAll(cache, 0o700); err != nil {
		return err
	}
	a.checkout, err = os.MkdirTemp(cache, strings.ToLower(kind)+"-loop-")
	if err != nil {
		return err
	}
	a.ownedCheckout, a.adoptedCheckout = true, false
	fmt.Fprintf(a.out, "Managed %s checkout: %s\n", kind, a.checkout)
	if _, err := runOwnedCheckoutCommand(ctx, "", "gh", "repo", "clone", baseURL, a.checkout); err != nil {
		return err
	}
	return writeCheckoutMarker(a.checkout)
}

func queryPRCheckoutHead(ctx context.Context, url string) (string, error) {
	return forgeFor(ctx).head(ctx, url)
}

func (githubForge) head(ctx context.Context, url string) (string, error) {
	data, err := runPRCheckoutCommand(ctx, "", "gh", "pr", "view", url, "--json", "headRefOid")
	if err != nil {
		return "", err
	}
	var pr struct {
		Head string `json:"headRefOid"`
	}
	if err := json.Unmarshal(data, &pr); err != nil {
		return "", fmt.Errorf("read PR head: %w", err)
	}
	if pr.Head == "" {
		return "", fmt.Errorf("GitHub response for %s is missing headRefOid", url)
	}
	return pr.Head, nil
}

func (a *managedPRAgents) prepareReadyHandoff(ctx context.Context, number int) (prCheckoutTarget, string, error) {
	target, err := queryPRCheckoutTarget(ctx, a.options.Repo, number)
	if err != nil {
		return target, "", err
	}
	local, err := a.cleanPRBranchHead(ctx, target.HeadRefName)
	if err != nil {
		return target, "", err
	}
	head, err := queryPRCheckoutHead(ctx, target.URL)
	if err != nil || local == head {
		return target, head, err
	}
	return target, head, a.fastForwardReadyCheckout(ctx, target, local, head)
}

func (a *managedPRAgents) cleanPRBranchHead(ctx context.Context, branch string) (string, error) {
	current, err := a.runCheckoutCommand(ctx, "git", "branch", "--show-current")
	if err != nil {
		return "", err
	}
	if current := strings.TrimSpace(string(current)); current != branch {
		return "", fmt.Errorf("managed checkout %q is on branch %q; expected PR branch %q", a.checkout, current, branch)
	}
	status, err := a.runCheckoutCommand(ctx, "git", "status", "--porcelain=v1", "--untracked-files=normal", "--ignore-submodules=none")
	if err != nil {
		return "", err
	}
	if len(status) != 0 {
		return "", fmt.Errorf("managed checkout %q has uncommitted changes", a.checkout)
	}
	head, err := a.runCheckoutCommand(ctx, "git", "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(head)), nil
}

func (a *managedPRAgents) fastForwardReadyCheckout(ctx context.Context, target prCheckoutTarget, local, head string) error {
	if err := a.checkPRFastForward(ctx, target, local, head); err != nil {
		return err
	}
	return a.mergePRFastForward(ctx, target, local, head)
}

func (a *managedPRAgents) checkPRFastForward(ctx context.Context, target prCheckoutTarget, local, head string) error {
	baseURL, err := prBaseURL(target)
	if err != nil {
		return err
	}
	fetched, err := a.fetchPRHead(ctx, baseURL, target.Number)
	if err != nil {
		return err
	}
	if fetched != head {
		return fmt.Errorf("PR head changed during checkout synchronization: expected %s, fetched %s", head, fetched)
	}
	if _, err := a.runCheckoutCommand(ctx, "git", "merge-base", "--is-ancestor", local, head); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return fmt.Errorf("refs/heads/%s at %s in %q is not an ancestor of PR head %s; reconcile the branch before retrying", target.HeadRefName, local, a.checkout, head)
		}
		return fmt.Errorf("check local HEAD ancestry: %w", err)
	}
	return verifyPRHeadUnchanged(ctx, target.URL, head)
}

func (a *managedPRAgents) mergePRFastForward(ctx context.Context, target prCheckoutTarget, local, head string) error {
	current, err := a.cleanPRBranchHead(ctx, target.HeadRefName)
	if err != nil {
		return err
	}
	if current != local {
		return fmt.Errorf("local HEAD in %q changed during checkout synchronization: expected %s, found %s", a.checkout, local, current)
	}
	if _, err := a.runCheckoutCommand(ctx, "git", "merge", "--ff-only", "--no-autostash", "--no-overwrite-ignore", head); err != nil {
		return fmt.Errorf("fast-forward managed checkout to PR head %s: %w", head, err)
	}
	fmt.Fprintf(a.out, "Fast-forwarded PR branch %q in %q to %s.\n", target.HeadRefName, a.checkout, head)
	return nil
}

func verifyPRHeadUnchanged(ctx context.Context, url, expected string) error {
	head, err := queryPRCheckoutHead(ctx, url)
	if err != nil {
		return err
	}
	if head != expected {
		return fmt.Errorf("PR head changed during checkout synchronization: expected %s, GitHub reports %s", expected, head)
	}
	return nil
}

func (a *managedPRAgents) verifyReadyHandoff(ctx context.Context, target prCheckoutTarget, head string) error {
	if err := verifyPRHeadUnchanged(ctx, target.URL, head); err != nil {
		return err
	}
	local, err := a.cleanPRBranchHead(ctx, target.HeadRefName)
	if err != nil {
		return err
	}
	if local != head {
		return fmt.Errorf("local HEAD %s does not match PR head %q in %q; reconcile the branch before retrying", local, head, a.checkout)
	}
	return nil
}

func (a *managedPRAgents) startAgent(ctx context.Context, number int, phase prPhase) (string, error) {
	program := a.options.DraftAgent
	if phase == prReady {
		program = a.options.ReadyAgent
	}
	return a.launchAgent(ctx, number, phase, program)
}

func managedAgentCommand(program string, extra ...string) (string, error) {
	var args string
	for _, arg := range extra {
		args += " " + shellQuote(arg)
	}
	// Preserve literal executable paths, including paths containing spaces.
	if path, err := exec.LookPath(program); err == nil {
		path, err = filepath.Abs(path)
		if err != nil {
			return "", err
		}
		return "exec " + shellQuote(path) + args, nil
	}

	return program + args, nil
}

func prLaunchWindowName() (string, error) {
	var launchID [16]byte
	if _, err := rand.Read(launchID[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("tmux-ai-launch-%x", launchID), nil
}

// tagLaunchRecord ties a launch to the server job item it works for, so the
// task projection can list it as an attempt. number is the Issue or PR the
// agent was started for; the job item is the Issue when an issue-loop job
// moves on to its PR. The record is saved when the pane is bound.
func tagLaunchRecord(record *agentsession.Record, options prLoopOptions, number int, phase prPhase) {
	record.JobID, record.Phase, record.Item = options.jobID, string(phase), number
	if p := options.jobProgress; p != nil && p.Item != 0 {
		record.Item = p.Item
	}
}

func (a *managedPRAgents) launchAgent(ctx context.Context, number int, phase prPhase, program string) (string, error) {
	if err := stopBeforeWork(ctx); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	// Launch the agent in the tmux server the job was submitted with.
	if a.options.verifyJobTargets != nil {
		if err := a.options.verifyJobTargets(ctx); err != nil {
			return "", err
		}
	}
	kind := "PR"
	switch phase {
	case issueImplementation:
		kind = "Issue"
	case prSupplementalReview:
		kind = "Review"
	}
	runArgs, err := agentsession.ParseRun(program, a.options.agentMode(phase))
	if err != nil {
		return "", err
	}
	var record *agentsession.Record
	var extra []string
	if a.options.ArchiveSessions && phase != prSupplementalReview {
		var err error
		record, extra, err = prepareLaunchSession(ctx, program, a.checkout, a.ownedCheckout, fmt.Sprintf("%s #%d %s agent", kind, number, phase), runArgs)
		if err != nil {
			return "", fmt.Errorf("prepare %s agent session record: %w", phase, err)
		}
		tagLaunchRecord(record, a.options, number, phase)
	}
	var command string
	if runArgs != nil {
		command, err = loopRunCommand(runArgs, extra)
	} else {
		command, err = managedAgentCommand(program, extra...)
	}
	if err != nil {
		return "", err
	}
	if a.ownedCheckout {
		// A running tmux server can still export Git variables from another
		// repository. Strip them before starting the shell that runs the agent.
		command = "exec env -u " + strings.Join(checkoutGitEnvironment, " -u ") + " \"$SHELL\" -c " + shellQuote(command)
	}
	// Any new agent, such as an Issue agent while the saved phase is still
	// ready, leaves no Ready agent record for a resume to trust.
	if err := forgetLoopReadyPane(a.options); err != nil {
		return "", err
	}
	paneName := string(phase)
	launchWindow, err := prLaunchWindowName()
	if err != nil {
		return "", fmt.Errorf("identify %s agent launch: %w", phase, err)
	}
	var target prSessionTarget
	shared := phase != issueImplementation && a.prURL != ""
	if phase == issueImplementation {
		target, err = a.options.sessionTarget("issue", "", number)
		if err != nil {
			return "", err
		}
	} else if shared {
		target, err = a.options.sessionTarget("pr", a.prURL, number)
		if err != nil {
			return "", err
		}
	} else {
		target.name = fmt.Sprintf("tmux-ai-%s-%d-%d", strings.ToLower(kind), number, os.Getpid())
	}
	// Record the intent first: from here a crash can leave an agent behind
	// that this runner's lock no longer vouches for.
	if err := a.options.admission.markDispatch(); err != nil {
		return "", err
	}
	var response string
	if a.session == "" {
		response, err = a.startSessionWindow(ctx, &target, launchWindow, a.checkout, "", command)
	} else {
		response, err = a.executor.ExecContext(ctx, "new-window", "-d", "-P", "-F", "#{pane_id}",
			"-t", a.session+":", "-n", launchWindow, "-c", a.checkout, "--", command)
	}
	if err != nil {
		if ctx.Err() != nil && !errors.Is(err, tmux.ErrClientNotStarted) {
			a.removeInterruptedLaunch(ctx, target.name, launchWindow)
		}
		return "", fmt.Errorf("launch %s agent: %w", phase, err)
	}
	var pane string
	if a.session == "" {
		a.session, pane, err = tmuxSessionPaneIDs(response)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(a.out, "%s #%d tmux session: %s\n", kind, number, target.name)
		a.sessionName = target.name
	} else {
		ids := strings.Fields(response)
		if len(ids) != 1 || !strings.HasPrefix(ids[0], "%") {
			return "", fmt.Errorf("unexpected tmux pane ID: %q", response)
		}
		pane = ids[0]
	}
	if a.panes == nil {
		a.panes = make(map[prPhase]string, 2)
	}
	a.panes[phase] = pane
	if phase == prDraft {
		a.draftModel = agentsession.ConfiguredModel(program)
	}
	if err := a.options.admission.recordPane(ctx, a.executor, pane); err != nil {
		return "", a.diagnoseAgentStartupError(ctx, phase, program, pane, err)
	}
	fmt.Fprintf(a.out, "%s #%d %s agent %s started in pane %s.\n", kind, number, phase, program, pane)
	if target.hash != "" {
		if err := a.markLoopRunner(ctx, pane); err != nil {
			return "", a.diagnoseAgentStartupError(ctx, phase, program, pane, fmt.Errorf("mark %s agent pane %s: %w", phase, pane, err))
		}
	}
	if _, err := a.executor.ExecContext(ctx, "rename-window", "-t", pane, paneName); err != nil {
		return "", a.diagnoseAgentStartupError(ctx, phase, program, pane, fmt.Errorf("name %s agent window for pane %s: %w", phase, pane, err))
	}
	if _, err := a.executor.ExecContext(ctx, "set-option", "-w", "-t", pane, "remain-on-exit", "on"); err != nil {
		return "", a.diagnoseAgentStartupError(ctx, phase, program, pane, fmt.Errorf("preserve agent pane %s: %w", pane, err))
	}
	if record != nil {
		if err := a.bindAgentSession(ctx, record, a.sessionName, pane); err != nil {
			return "", a.diagnoseAgentStartupError(ctx, phase, program, pane, err)
		}
	}
	if err := refreshLoopPane(ctx, a.executor, a.options, pane, phase); err != nil {
		return "", a.diagnoseAgentStartupError(ctx, phase, program, pane, err)
	}
	if err := a.waitForStartupMode(ctx, pane, runArgs != nil); err != nil {
		return "", a.diagnoseAgentStartupError(ctx, phase, program, pane, err)
	}
	if err := a.releasePRSessionHold(ctx); err != nil {
		return "", err
	}
	if shared {
		a.focusReplacement(ctx, pane)
	}
	return pane, nil
}

type paneExitStatus struct {
	dead      bool
	hasStatus bool
	status    int
	signal    string
}

func agentRoleLabel(phase prPhase) string {
	switch phase {
	case prDraft:
		return "Draft agent"
	case prReady:
		return "Ready agent"
	case issueImplementation:
		return "Issue agent"
	case prSupplementalReview:
		return "Review agent"
	default:
		return string(phase) + " agent"
	}
}

func readPaneExitStatus(ctx context.Context, ex tmux.Executor, pane string) paneExitStatus {
	probe, cancel := context.WithTimeout(ctx, stallPaneStateTimeout)
	defer cancel()
	out, err := ex.ExecContext(probe, "display-message", "-p", "-t", pane, "#{pane_dead}|#{pane_dead_status}|#{pane_dead_signal}")
	if err != nil {
		return paneExitStatus{}
	}
	fields := strings.Split(strings.TrimRight(out, "\r\n"), "|")
	if len(fields) != 3 {
		return paneExitStatus{}
	}
	info := paneExitStatus{dead: fields[0] == "1"}
	if !info.dead {
		return info
	}
	if fields[1] != "" {
		if status, err := strconv.Atoi(fields[1]); err == nil {
			info.status = status
			info.hasStatus = true
		}
	}
	if fields[2] != "" {
		info.signal = fields[2]
	}
	return info
}

func isShellIdentifier(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if !isAlpha && (i == 0 || !isDigit) {
			return false
		}
	}
	return true
}

func isShellBuiltin(name string) bool {
	switch name {
	case "exit", "exec", "eval", "cd", ".", ":", "return", "set", "export", "unset", "command", "builtin", "true", "false":
		return true
	default:
		return false
	}
}

// missingAgentCommand returns the executable name when a simple launch command
// cannot be found in PATH or on disk, omitting flags and arguments so secrets
// are never included in startup diagnostics.
//
// The lookup uses the runner's PATH, so a launch command that overrides PATH
// inline (env PATH=... cmd or PATH=... cmd) is not checked: its executable may
// exist only in the overridden PATH, or be missing from it while present here.
func missingAgentCommand(program string) (string, bool) {
	program = strings.TrimSpace(program)
	if program == "" {
		return "", false
	}
	if _, err := exec.LookPath(program); err == nil {
		return "", false
	}
	if strings.ContainsAny(program, "'\"\\;|&<>()`$*?[]{}#~\n") {
		return "", false
	}
	fields := strings.Fields(program)
	for len(fields) > 0 {
		if fields[0] == "env" {
			fields = fields[1:]
			if len(fields) > 0 && strings.HasPrefix(fields[0], "-") {
				return "", false
			}
			continue
		}
		if name, _, ok := strings.Cut(fields[0], "="); ok && isShellIdentifier(name) {
			if name == "PATH" {
				return "", false
			}
			fields = fields[1:]
			continue
		}
		break
	}
	if len(fields) == 0 {
		return "", false
	}
	executable := fields[0]
	if isShellBuiltin(executable) {
		return "", false
	}
	_, err := exec.LookPath(executable)
	if err == nil {
		return "", false
	}
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
		return executable, true
	}
	return "", false
}

func (a *managedPRAgents) diagnoseAgentStartupError(ctx context.Context, phase prPhase, program, pane string, err error) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errPRAgentNeedsConfirmation) || errors.Is(err, errPRAgentUpdateMenu) {
		return err
	}
	role := agentRoleLabel(phase)
	if source := a.options.agentSource(phase); source != "" {
		role = fmt.Sprintf("%s (configured via %s)", role, source)
	}
	exitInfo := readPaneExitStatus(ctx, a.executor, pane)
	if exitInfo.signal != "" {
		return fmt.Errorf("%s: pane %s terminated by signal %s: %w", role, pane, exitInfo.signal, err)
	}
	if exitInfo.hasStatus && exitInfo.status != 127 {
		return fmt.Errorf("%s: pane %s exited with status %d: %w", role, pane, exitInfo.status, err)
	}
	if missingCmd, missing := missingAgentCommand(program); missing {
		if exitInfo.hasStatus {
			return fmt.Errorf("%s: command %q not found (exit status %d); check the agents preset name spelling or PATH in the launch environment: %w", role, missingCmd, exitInfo.status, err)
		}
		return fmt.Errorf("%s: command %q not found; check the agents preset name spelling or PATH in the launch environment: %w", role, missingCmd, err)
	}
	if exitInfo.hasStatus {
		return fmt.Errorf("%s: pane %s exited with status %d: %w", role, pane, exitInfo.status, err)
	}
	return fmt.Errorf("%s: %w", role, err)
}

// removeInterruptedLaunch releases an agent that an interrupted new-session or
// new-window may have started without reporting its pane. The temporary name
// identifies this launch even when other windows have the same phase name or
// the requested session name already exists.
func (a *managedPRAgents) removeInterruptedLaunch(ctx context.Context, session, window string) {
	cleanup, cancel := prTmuxCleanupContext(ctx)
	defer cancel()
	target := a.session
	if target == "" {
		target = "=" + session
	}
	out, err := a.executor.ExecContext(cleanup, "list-windows", "-t", target, "-F", "#{window_id}|#{window_name}")
	if err != nil {
		return
	}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		id, name, ok := strings.Cut(line, "|")
		if ok && name == window && strings.HasPrefix(id, "@") {
			_, _ = a.executor.ExecContext(cleanup, "kill-window", "-t", id)
			return
		}
	}
}

// prTmuxCleanupTimeout bounds tmux cleanup that runs after the caller's
// context has ended, so a stalled server cannot hold the runner.
const prTmuxCleanupTimeout = 500 * time.Millisecond

func prTmuxCleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx.Err() == nil {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(context.WithoutCancel(ctx), prTmuxCleanupTimeout)
}

// killPRPane closes a runner-owned pane within the caller's context, or within
// a short cleanup window once that context has ended.
func killPRPane(ctx context.Context, ex tmux.Executor, pane string) error {
	cleanup, cancel := prTmuxCleanupContext(ctx)
	defer cancel()
	_, err := ex.ExecContext(cleanup, "kill-pane", "-t", pane)
	return err
}

func (a *managedPRAgents) waitForStartup(ctx context.Context, pane string) error {
	return a.waitForStartupMode(ctx, pane, false)
}

func (a *managedPRAgents) waitForStartupMode(ctx context.Context, pane string, run bool) error {
	// The timeout bounds the wait for the prompt to appear; the stability
	// window that confirms it is added on top so short timeouts stay valid.
	poll := min(a.options.PollInterval, 250*time.Millisecond)
	ctx, cancel := context.WithTimeout(ctx, a.options.AgentStartTimeout+prStartupStable+poll)
	defer cancel()
	var gate prStartupGate
	for ctx.Err() == nil {
		state := readPaneStateContext(ctx, a.executor, pane)
		if ctx.Err() != nil {
			break
		}
		if !state.Known || state.Dead {
			return fmt.Errorf("agent in pane %s exited or became unavailable during startup", pane)
		}
		if run {
			if state.runSocket != "" {
				if _, err := state.runRequest(ctx, loopRunRequest{}); err != nil {
					return err
				}
				if a.runPanes == nil {
					a.runPanes = make(map[string]paneState)
				}
				a.runPanes[pane] = state
				return nil
			}
		} else if state.Command != "" && !state.InMode && !isShellCommand(state.Command) {
			screen, err := a.executor.CaptureScreenCleanContext(ctx, pane)
			if ctx.Err() != nil {
				break
			}
			if err != nil {
				return fmt.Errorf("read agent startup in pane %s: %w", pane, err)
			}
			ready, err := gate.observe(screen, time.Now())
			if errors.Is(err, errPRAgentUpdateMenu) {
				return fmt.Errorf("pane %s: %w; the task was not sent and the pane was kept; the runner chooses no option (\"Update now\" runs a downloaded install script). Handle the menu in the pane, then rerun the same batch (issue-loop reconnects to the PR it already created)", pane, err)
			}
			if err != nil {
				return fmt.Errorf("pane %s: %w", pane, err)
			}
			if ready {
				if state.HasPID {
					if a.panePIDs == nil {
						a.panePIDs = make(map[string]int)
					}
					a.panePIDs[pane] = state.PID
				}
				return nil
			}
		} else {
			gate = prStartupGate{}
		}
		if err := waitPRPoll(ctx, poll); err != nil {
			break
		}
	}
	return fmt.Errorf("waiting for the launched agent's input prompt in pane %s: %w", pane, ctx.Err())
}

func (a *managedPRAgents) waitForActiveAgent(ctx context.Context) error {
	if _, ok := a.runPanes[a.activePane]; ok {
		return a.waitRunExit(ctx, a.activePane)
	}
	w := a.newAgentWait(a.activePane)
	initial := readPaneStateContext(ctx, a.executor, a.activePane)
	if w.pid == 0 {
		w.pid = initial.PID
	}
	if initial.Dead && (!initial.HasPID || initial.PID == w.pid) {
		return nil
	}
	return waitForPaneScreen(ctx, &w, a.executor, a.activePane, a.options.PollInterval, a.options.PhaseTimeout,
		"return to its input prompt", a.out, func(screen string) (bool, error) {
			if stopRequested(ctx) {
				if activity, _ := inspectPRPaneScreen(screen); activity == prPaneNeedsInput {
					return false, stopForInspection(ctx, fmt.Sprintf("Agent in pane %s needs input. Respond there and verify its handoff.", a.activePane))
				}
			}
			return managedPRStartupReady(screen), nil
		})
}

func (a *managedPRAgents) finishPR(ctx context.Context) error {
	if a.activePane != "" {
		if err := a.waitForActiveAgent(ctx); err != nil {
			return err
		}
	}
	for _, phase := range []prPhase{prDraft, prReady, issueImplementation} {
		if pane := a.panes[phase]; pane != "" {
			if a.options.ArchiveSessions && !a.archiveAgentSession(ctx, pane) {
				continue // kept for a retry; reported separately from the task
			}
			if err := killPRPane(ctx, a.executor, pane); err != nil {
				return fmt.Errorf("close managed %s agent pane %s: %w", phase, pane, err)
			}
		}
	}
	if err := a.releasePRSessionHold(ctx); err != nil {
		return err
	}
	a.sessionName = ""
	a.runPanes = nil
	a.panePIDs = nil
	a.handoff = agentWait{}
	a.prURL, a.session, a.activePane, a.panes, a.launches = "", "", "", nil, nil
	a.clearDraftCI()
	return nil
}

// cleanupCheckout removes a dedicated checkout only when this runner is sure
// that nothing uses it. Whenever anything is uncertain, it keeps the
// checkout and tells how to remove it with tmux-ai agent-sessions checkouts.
func (a *managedPRAgents) cleanupCheckout(ctx context.Context) {
	if a.checkout == "" || !a.ownedCheckout {
		return
	}
	retain := func(format string, args ...any) {
		fmt.Fprintf(a.out, "Retained managed checkout at %s: %s\n", a.checkout, fmt.Sprintf(format, args...))
		fmt.Fprintf(a.out, "  %s\n", manualCleanupHint(a.checkout))
	}
	if a.adoptedCheckout {
		retain("it was taken over from an earlier runner, which may have kept panes in it")
		return
	}
	// A retry may archive one of these launches while this runner runs, and
	// closes its pane only afterwards, so an archived status does not show
	// that the pane is gone. The runner keeps the checkout either way.
	if len(a.pendingArchives) > 0 {
		retain("session archive failed for launch %s, whose pane may still use it; retry with tmux-ai agent-sessions archive LAUNCH", strings.Join(a.pendingArchives, ", "))
		return
	}
	if len(a.unrecordedPanes) > 0 {
		retain("kept pane %s has no launch record", strings.Join(a.unrecordedPanes, ", "))
		return
	}
	// Launches this runner did not see are known only from saved records.
	if pending, err := launchesNeedingCheckout(a.checkout); err != nil || len(pending) > 0 {
		if err != nil {
			retain("%v; a launch may still need it", err)
		} else {
			retain("launch %s has not archived its session; retry with tmux-ai agent-sessions archive LAUNCH", strings.Join(pending, ", "))
		}
		return
	}
	if panes, err := panesInCheckout(ctx, a.executor, a.checkout); err != nil || len(panes) > 0 {
		if err != nil {
			retain("cannot check for panes using it: %v", err)
		} else {
			retain("pane %s is working in it", strings.Join(panes, ", "))
		}
		return
	}
	if err := a.checkCheckoutCleanup(ctx); err != nil {
		retain("%v", err)
		return
	}
	if err := os.RemoveAll(a.checkout); err != nil {
		fmt.Fprintf(a.out, "Could not remove managed checkout at %s: %v\n", a.checkout, err)
	}
}

func (a *managedPRAgents) checkCheckoutCleanup(ctx context.Context) error {
	if err := a.verifyCheckoutOwnership(ctx); err != nil {
		return err
	}
	worktrees, err := a.runCheckoutCommand(ctx, "git", "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return err
	}
	count := 0
	for _, field := range strings.Split(string(worktrees), "\x00") {
		if strings.HasPrefix(field, "worktree ") {
			count++
		}
	}
	if count != 1 {
		return fmt.Errorf("expected a single worktree, found %d", count)
	}
	for _, args := range [][]string{
		{"status", "--porcelain=v1", "--untracked-files=normal", "--ignore-submodules=none"},
		{"rev-list", "--max-count=1", "HEAD", "--branches", "--tags", "--not", "--remotes", "--glob=refs/tmux-ai/pr/*"},
		{"stash", "list"},
	} {
		data, err := a.runCheckoutCommand(ctx, "git", args...)
		if err != nil {
			return err
		}
		if len(data) != 0 {
			return errors.New("local work is present")
		}
	}
	return nil
}

// waitForIdleAgent lets a bot-made Draft hand-back wait for the active agent,
// then the runner confirms the PR state before it starts the next agent.
func (a *managedPRAgents) waitForIdleAgent(ctx context.Context) (bool, error) {
	if a.activePane == "" {
		return false, nil
	}
	state := readPaneStateContext(ctx, a.executor, a.activePane)
	if state.runSocket != "" {
		busy, err := state.runRequest(ctx, loopRunRequest{})
		if err != nil || !busy {
			return false, err
		}
		return true, a.waitForActiveAgent(ctx)
	}
	if state.Dead {
		return false, nil
	}
	if screen, err := a.executor.CaptureScreenCleanContext(ctx, a.activePane); err == nil && managedPRStartupReady(screen) {
		return false, nil
	}
	return true, a.waitForActiveAgent(ctx)
}
