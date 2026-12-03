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
	if !resumingDraft {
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
		cache, err := os.UserCacheDir()
		if err != nil {
			return err
		}
		cache = filepath.Join(cache, "tmux-ai")
		if err := os.MkdirAll(cache, 0o700); err != nil {
			return err
		}
		a.checkout, err = os.MkdirTemp(cache, "pr-loop-")
		if err != nil {
			return err
		}
		fmt.Fprintf(a.out, "Managed PR checkout: %s\n", a.checkout)
		if _, err := runPRCheckoutCommand(ctx, "", "gh", "repo", "clone", baseURL, a.checkout); err != nil {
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

func (a *managedPRAgents) verifyCurrentCheckoutHead(ctx context.Context, url string) error {
	if !a.options.UseCurrentCheckout {
		return nil
	}
	data, err := runPRCheckoutCommand(ctx, "", "gh", "pr", "view", url, "--json", "headRefOid")
	if err != nil {
		return err
	}
	var pr struct {
		Head string `json:"headRefOid"`
	}
	if err := json.Unmarshal(data, &pr); err != nil {
		return fmt.Errorf("read PR head: %w", err)
	}
	head, err := runPRCheckoutCommand(ctx, a.checkout, "git", "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	if local := strings.TrimSpace(string(head)); local != pr.Head {
		return fmt.Errorf("local HEAD %s does not match PR head %q in %q; reconcile the branch before retrying", local, pr.Head, a.checkout)
	}
	return nil
}

func (a *managedPRAgents) startAgent(ctx context.Context, number int, phase prPhase) (string, error) {
	program := a.options.ReadyAgent
	if phase == prDraft {
		program = a.options.DraftAgent
	}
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
	name := fmt.Sprintf("tmux-ai-pr-%d-%d", number, os.Getpid())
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
		fmt.Fprintf(a.out, "PR #%d tmux session: %s\n", number, name)
	}
	if len(ids) != 1 || !strings.HasPrefix(ids[0], "%") {
		return "", fmt.Errorf("unexpected tmux pane ID: %q", response)
	}
	pane := ids[0]
	a.panes[phase] = pane
	fmt.Fprintf(a.out, "PR #%d %s agent %s started in pane %s.\n", number, phase, program, pane)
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
	for _, phase := range []prPhase{prDraft, prReady} {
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
