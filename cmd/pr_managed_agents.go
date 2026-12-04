package cmd

import (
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
)

type managedPRAgents struct {
	executor tmux.Executor
	options  prLoopOptions
	out      io.Writer

	checkout     string
	checkedOutPR int
	session      string
	panes        map[prPhase]string
	activePane   string
	pilotBase    *pilotStartupBranch
	pilotTask    *pilotPRTask
	draftCI      *prDraftCI
}

var errPRAgentStartup = errors.New("agent startup failed; PR prompt was not sent")

func managedPRStartupReady(screen string) bool {
	activity, _ := inspectPRPaneScreen(screen)
	return activity == prPanePrompt
}

func (a *managedPRAgents) send(ctx context.Context, number int, phase prPhase, prompt string, deliver prPaneSender) error {
	if a.activePane != "" {
		// The last agent can still be finishing its turn after changing PR state.
		if err := a.waitForActiveAgent(ctx); err != nil {
			return err
		}
	}
	// A CI continuation can ask this same agent to refresh a changed PR head.
	// Keep its checkout intact so it can reconcile that change.
	resumingDraft := phase == prDraft && a.draftCI != nil && a.draftCI.resume
	readyHandoff := a.options.UseCurrentCheckout && phase == prReady && a.checkedOutPR == number &&
		a.activePane != "" && a.activePane == a.panes[prDraft]
	var target prCheckoutTarget
	var head string
	if readyHandoff {
		var err error
		target, head, err = a.prepareReadyHandoff(ctx, number)
		if err != nil {
			return fmt.Errorf("%w: %w", errPRBranchPreparation, err)
		}
	} else if !resumingDraft {
		if err := a.prepareCheckout(ctx, number); err != nil {
			return fmt.Errorf("%w: %w", errPRBranchPreparation, err)
		}
	}
	pane := a.panes[phase]
	if pane == "" {
		var err error
		pane, err = a.startAgent(ctx, number, phase)
		if err != nil {
			return fmt.Errorf("%w: %w", errPRAgentStartup, err)
		}
	}
	if a.options.PilotSkills {
		task, err := a.preparePilotTask(ctx, number, phase)
		if err != nil {
			return err
		}
		a.pilotTask = task
		prompt += " --pr-loop-task=" + strconv.Quote(task.path)
	}
	a.clearDraftCI()
	if phase == prDraft && a.options.WaitDraftCI {
		dir, err := os.MkdirTemp("", "tmux-ai-pr-ci-")
		if err != nil {
			return err
		}
		a.draftCI = &prDraftCI{dir: dir}
		prompt += a.draftCI.prompt()
	}
	if readyHandoff {
		// Agent startup can take time. Verify the pinned head again before
		// sending the prompt, even when the checkout was already current.
		if err := a.verifyReadyHandoff(ctx, target, head); err != nil {
			return fmt.Errorf("%w: %w", errPRBranchPreparation, err)
		}
	}
	if err := deliver(ctx, pane, prompt); err != nil {
		return err
	}
	a.activePane = pane
	return nil
}

func (a *managedPRAgents) prepareCheckout(ctx context.Context, number int) error {
	target, err := queryPRCheckoutTarget(ctx, a.options.Repo, number)
	if err != nil {
		return err
	}
	if a.checkout == "" && !a.options.UseCurrentCheckout {
		baseURL, ok := strings.CutSuffix(target.URL, "/pull/"+strconv.Itoa(number))
		if !ok {
			return fmt.Errorf("cannot determine repository to clone from %q", target.URL)
		}
		if err := a.cloneRepository(ctx, baseURL, "PR"); err != nil {
			return err
		}
	}
	if a.options.PilotSkills {
		return a.verifyPilotStartup(ctx)
	}
	if a.checkout == "" {
		a.checkout, err = os.Getwd()
		if err != nil {
			return fmt.Errorf("read current working directory: %w", err)
		}
		fmt.Fprintf(a.out, "Managed PR checkout: %s\n", a.checkout)
	}
	branch, err := runPRCheckoutCommand(ctx, a.checkout, "git", "branch", "--show-current")
	if err != nil {
		return err
	}
	if a.checkedOutPR != number || strings.TrimSpace(string(branch)) != target.HeadRefName {
		// A new PR may come from a fork whose head branch happens to have
		// the same name as a branch already in the local checkout.
		if err := switchPRBranch(ctx, a.checkout, target, a.out); err != nil {
			return err
		}
		a.checkedOutPR = number
		return a.verifyCurrentCheckoutHead(ctx, target.URL)
	}
	status, err := runPRCheckoutCommand(ctx, a.checkout, "git", "status", "--porcelain=v1", "--untracked-files=normal")
	if err != nil {
		return err
	}
	if len(status) != 0 {
		return fmt.Errorf("managed checkout %q has uncommitted changes", a.checkout)
	}
	return a.verifyCurrentCheckoutHead(ctx, target.URL)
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
	fmt.Fprintf(a.out, "Managed %s checkout: %s\n", kind, a.checkout)
	if _, err := runPRCheckoutCommand(ctx, "", "gh", "repo", "clone", baseURL, a.checkout); err != nil {
		return err
	}
	return nil
}

func (a *managedPRAgents) verifyCurrentCheckoutHead(ctx context.Context, url string) error {
	if !a.options.UseCurrentCheckout {
		return nil
	}
	head, err := queryPRCheckoutHead(ctx, url)
	if err != nil {
		return err
	}
	local, err := runPRCheckoutCommand(ctx, a.checkout, "git", "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	if local := strings.TrimSpace(string(local)); local != head {
		return fmt.Errorf("local HEAD %s does not match PR head %q in %q; reconcile the branch before retrying", local, head, a.checkout)
	}
	return nil
}

func queryPRCheckoutHead(ctx context.Context, url string) (string, error) {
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
	current, err := runPRCheckoutCommand(ctx, a.checkout, "git", "branch", "--show-current")
	if err != nil {
		return "", err
	}
	if current := strings.TrimSpace(string(current)); current != branch {
		return "", fmt.Errorf("managed checkout %q is on branch %q; expected PR branch %q", a.checkout, current, branch)
	}
	status, err := runPRCheckoutCommand(ctx, a.checkout, "git", "status", "--porcelain=v1", "--untracked-files=normal", "--ignore-submodules=none")
	if err != nil {
		return "", err
	}
	if len(status) != 0 {
		return "", fmt.Errorf("managed checkout %q has uncommitted changes", a.checkout)
	}
	head, err := runPRCheckoutCommand(ctx, a.checkout, "git", "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(head)), nil
}

func (a *managedPRAgents) fastForwardReadyCheckout(ctx context.Context, target prCheckoutTarget, local, head string) error {
	number := strconv.Itoa(target.Number)
	baseURL, ok := strings.CutSuffix(target.URL, "/pull/"+number)
	if !ok {
		return fmt.Errorf("cannot determine repository to fetch from %q", target.URL)
	}
	// The base repository publishes the PR ref even for fork PRs. Fetch it
	// without updating local branches or their configured tracking refs.
	ref := "refs/pull/" + number + "/head"
	credential := "credential." + baseURL + ".helper=!gh auth git-credential"
	if _, err := runPRCheckoutCommand(ctx, a.checkout, "git", "-c", credential, "fetch",
		"--no-tags", "--no-prune", "--no-recurse-submodules", "--refmap=", baseURL, ref); err != nil {
		return fmt.Errorf("fetch PR head: %w", err)
	}
	fetched, err := runPRCheckoutCommand(ctx, a.checkout, "git", "rev-parse", "--verify", "FETCH_HEAD")
	if err != nil {
		return err
	}
	if fetched := strings.TrimSpace(string(fetched)); fetched != head {
		return fmt.Errorf("PR head changed during checkout synchronization: expected %s, fetched %s", head, fetched)
	}
	if _, err := runPRCheckoutCommand(ctx, a.checkout, "git", "merge-base", "--is-ancestor", local, head); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return fmt.Errorf("local HEAD %s in %q is not an ancestor of PR head %s; reconcile the branch before retrying", local, a.checkout, head)
		}
		return fmt.Errorf("check local HEAD ancestry: %w", err)
	}
	if err := verifyPRHeadUnchanged(ctx, target.URL, head); err != nil {
		return err
	}
	current, err := a.cleanPRBranchHead(ctx, target.HeadRefName)
	if err != nil {
		return err
	}
	if current != local {
		return fmt.Errorf("local HEAD in %q changed during checkout synchronization: expected %s, found %s", a.checkout, local, current)
	}
	if _, err := runPRCheckoutCommand(ctx, a.checkout, "git", "merge", "--ff-only", "--no-autostash", "--no-overwrite-ignore", head); err != nil {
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

func (a *managedPRAgents) launchAgent(ctx context.Context, number int, phase prPhase, program string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	command := program
	// Preserve literal executable paths, including paths containing spaces.
	if path, err := exec.LookPath(program); err == nil {
		path, err = filepath.Abs(path)
		if err != nil {
			return "", err
		}
		command = "exec " + shellQuote(path)
	}
	paneName := string(phase)
	kind := "PR"
	switch phase {
	case issueImplementation:
		kind = "Issue"
	case prSupplementalReview:
		kind = "Review"
	}
	name := fmt.Sprintf("tmux-ai-%s-%d-%d", strings.ToLower(kind), number, os.Getpid())
	var response string
	var err error
	if a.session == "" {
		response, err = a.executor.Exec("new-session", "-d", "-P", "-F", "#{session_id} #{pane_id}",
			"-s", name, "-n", paneName, "-c", a.checkout, "--", command)
	} else {
		response, err = a.executor.Exec("new-window", "-d", "-P", "-F", "#{pane_id}",
			"-t", a.session+":", "-n", paneName, "-c", a.checkout, "--", command)
	}
	if err != nil {
		return "", fmt.Errorf("launch %s agent: %w", phase, err)
	}
	ids := strings.Fields(response)
	if a.session == "" {
		if len(ids) != 2 || !strings.HasPrefix(ids[0], "$") || !strings.HasPrefix(ids[1], "%") {
			return "", fmt.Errorf("unexpected tmux session and pane IDs: %q", response)
		}
		a.session = ids[0]
		a.panes = make(map[prPhase]string, 2)
		ids = ids[1:]
		fmt.Fprintf(a.out, "%s #%d tmux session: %s\n", kind, number, name)
	}
	if len(ids) != 1 || !strings.HasPrefix(ids[0], "%") {
		return "", fmt.Errorf("unexpected tmux pane ID: %q", response)
	}
	pane := ids[0]
	a.panes[phase] = pane
	fmt.Fprintf(a.out, "%s #%d %s agent %s started in pane %s.\n", kind, number, phase, program, pane)
	if _, err := a.executor.Exec("set-option", "-w", "-t", pane, "remain-on-exit", "on"); err != nil {
		return "", fmt.Errorf("preserve agent pane %s: %w", pane, err)
	}
	if err := a.waitForStartup(ctx, pane); err != nil {
		return "", err
	}
	return pane, nil
}

func (a *managedPRAgents) waitForStartup(ctx context.Context, pane string) error {
	ctx, cancel := context.WithTimeout(ctx, a.options.AgentStartTimeout)
	defer cancel()
	poll := min(a.options.PollInterval, 250*time.Millisecond)
	var promptSince time.Time
	for ctx.Err() == nil {
		state := readPaneState(a.executor, pane)
		if !state.Known || state.Dead {
			return fmt.Errorf("agent in pane %s exited or became unavailable during startup", pane)
		}
		ready := false
		if state.Command != "" && !state.InMode && !isShellCommand(state.Command) {
			screen, err := a.executor.CaptureScreenClean(pane)
			if err != nil {
				return fmt.Errorf("read agent startup in pane %s: %w", pane, err)
			}
			ready = managedPRStartupReady(screen)
		}
		if ready {
			// A newly drawn prompt can still be starting up. Let generic agents
			// get through startup notifications before pasting the task.
			if !a.options.GenericPrompts || !promptSince.IsZero() && time.Since(promptSince) >= time.Second {
				return nil
			}
			if promptSince.IsZero() {
				promptSince = time.Now()
			}
		} else {
			promptSince = time.Time{}
		}
		if err := waitPRPoll(ctx, poll); err != nil {
			break
		}
	}
	return fmt.Errorf("waiting for the launched agent's input prompt in pane %s: %w", pane, ctx.Err())
}

func (a *managedPRAgents) waitForActiveAgent(ctx context.Context) error {
	if readPaneState(a.executor, a.activePane).Dead {
		return nil
	}
	return waitForPRPaneScreen(ctx, a.executor, a.activePane, a.options.PollInterval, a.options.PhaseTimeout,
		"return to its input prompt", a.out, func(screen string) (bool, error) {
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
			if err := a.executor.KillPane(pane); err != nil {
				return fmt.Errorf("close managed %s agent pane %s: %w", phase, pane, err)
			}
		}
	}
	a.session, a.activePane, a.panes = "", "", nil
	a.pilotTask = nil
	a.clearDraftCI()
	return nil
}

func (a *managedPRAgents) cleanupCheckout(ctx context.Context) {
	if a.checkout == "" || a.options.UseCurrentCheckout {
		return
	}
	if a.options.PilotSkills {
		if _, err := os.Lstat(filepath.Join(a.checkout, ".pr-ready")); !os.IsNotExist(err) {
			fmt.Fprintf(a.out, "Retained managed checkout at %s for Pilot's PR evidence.\n", a.checkout)
			return
		}
	}
	for _, args := range [][]string{
		{"status", "--porcelain=v1", "--untracked-files=normal"},
		{"rev-list", "--max-count=1", "HEAD", "--branches", "--not", "--remotes"},
		{"stash", "list"},
	} {
		data, err := runPRCheckoutCommand(ctx, a.checkout, "git", args...)
		if err != nil || len(data) != 0 {
			fmt.Fprintf(a.out, "Retained managed checkout at %s (local work is present or could not be ruled out).\n", a.checkout)
			return
		}
	}
	if err := os.RemoveAll(a.checkout); err != nil {
		fmt.Fprintf(a.out, "Could not remove managed checkout at %s: %v\n", a.checkout, err)
	}
}

// waitForIdleAgent lets a bot-made Draft hand-back wait for the active agent,
// then the runner confirms the PR state before it starts the next agent.
func (a *managedPRAgents) waitForIdleAgent(ctx context.Context) (bool, error) {
	if a.activePane == "" || readPaneState(a.executor, a.activePane).Dead {
		return false, nil
	}
	if screen, err := a.executor.CaptureScreenClean(a.activePane); err == nil && managedPRStartupReady(screen) {
		return false, nil
	}
	return true, a.waitForActiveAgent(ctx)
}
