package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/llmore/tmux-ai/internal/tmux"
)

const prSupplementalReview prPhase = "review"

var errPRReadyReviews = errors.New("supplemental PR review failed; Ready prompt was not sent")

type prReadyReviews struct {
	options   prLoopOptions
	executor  tmux.Executor
	out       io.Writer
	diagnose  func(context.Context, string) (prPaneDiagnosis, error)
	systemOne prSystemOneDiagnoser
	target    prWorkflowView
	// managed, when set, holds the PR's tmux session for review agents.
	managed   *managedPRAgents
	readyPane func(context.Context) (string, error)
}

func (a *managedPRAgents) launchReviewer(ctx context.Context, number int, agent reviewAgent) (string, error) {
	a.options.ReviewAgentMode = agent.Mode
	return a.launchAgent(ctx, number, prSupplementalReview, agent.Program)
}

func (a *managedPRAgents) useReadySession(ctx context.Context, pane string) error {
	if a.checkout == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return err
		}
		a.checkout = cwd
	}
	session, err := a.executor.ExecContext(ctx, "display-message", "-p", "-t", pane, "#{session_id}")
	if err != nil {
		return fmt.Errorf("read Ready pane %s session: %w", pane, err)
	}
	a.session = strings.TrimSpace(session)
	if !strings.HasPrefix(a.session, "$") {
		return fmt.Errorf("unexpected Ready pane %s session ID: %q", pane, session)
	}
	return nil
}

func showDraftReviewPlan(o prLoopOptions, out io.Writer) {
	display := func(a reviewAgent) string {
		if a.Program == "" {
			return "Ready pane " + o.ReadyPane
		}
		o.ReviewAgentMode = a.Mode
		return o.agentDisplay(prSupplementalReview, a.Program)
	}
	fmt.Fprintf(out, "Draft acceptance reviewer: %s\nScope reviewer (if needed): %s\n", display(o.Reviewer), display(o.Scope))
}

func showPRReviewPlan(o prLoopOptions, out io.Writer) {
	for i, command := range o.ReviewCommands {
		fmt.Fprintf(out, "Would run review command %d: %s\n", i+1, command)
	}
	for i, agent := range o.ReviewAgents {
		fmt.Fprintf(out, "Would launch review agent %d: %s\n", i+1, o.reviewOptions(i).agentDisplay(prSupplementalReview, agent))
	}
}

func (r *prReadyReviews) readReady(ctx context.Context) (prWorkflowView, error) {
	view, err := readPRWorkflowView(ctx, r.options.Repo, r.options.Number)
	if err != nil {
		return view, err
	}
	if view.phase != prReady {
		return view, fmt.Errorf("PR #%d is now %s; expected Ready", r.options.Number, view.phase)
	}
	return view, nil
}

func (r *prReadyReviews) verify(ctx context.Context) error {
	view, err := r.readReady(ctx)
	if err != nil {
		return err
	}
	if view.URL != r.target.URL || view.Head != r.target.Head {
		return fmt.Errorf("PR #%d changed during supplemental review (reviewed HEAD %s, current HEAD %s)", r.options.Number, r.target.Head, view.Head)
	}
	return nil
}

func (r *prReadyReviews) run(ctx context.Context) error {
	if r.options.PhaseTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, r.options.PhaseTimeout)
		defer cancel()
	}
	view, err := r.readReady(ctx)
	if err != nil {
		return err
	}
	r.target = view
	repo, err := forgeFor(ctx).reviewRepo(view.URL, r.options.Number)
	if err != nil {
		return err
	}
	for i, command := range r.options.ReviewCommands {
		if err := stopBeforeWork(ctx); err != nil {
			return err
		}
		startedLoopItem(ctx, fmt.Sprintf("PR #%d, waiting for review command %d", r.options.Number, i+1))
		fmt.Fprintf(r.out, "PR #%d review command %d/%d started for %s.\n", r.options.Number, i+1, len(r.options.ReviewCommands), view.Head)
		if err := r.runCommand(ctx, command, repo); err != nil {
			return fmt.Errorf("review command %d: %w", i+1, err)
		}
		if err := r.verify(ctx); err != nil {
			return err
		}
	}
	for i, program := range r.options.ReviewAgents {
		// A review agent is another agent: a label added during the run,
		// even during a review command, pauses the PR before it starts.
		if err := checkPersonPause(ctx, r.options, r.options.Number, r.out); err != nil {
			return err
		}
		fmt.Fprintf(r.out, "PR #%d review agent %d/%d started for %s.\n", r.options.Number, i+1, len(r.options.ReviewAgents), view.Head)
		reviewer := *r
		reviewer.options = r.options.reviewOptions(i)
		if err := reviewer.runAgent(ctx, program); err != nil {
			return fmt.Errorf("review agent %d: %w", i+1, err)
		}
		if err := r.verify(ctx); err != nil {
			return err
		}
	}
	return nil
}

func reviewRepoFromPRURL(rawURL string, number int) (string, error) {
	link, err := url.Parse(rawURL)
	if err == nil && (link.Scheme == "https" || link.Scheme == "http") && link.Hostname() != "" &&
		link.User == nil && link.RawQuery == "" && link.Fragment == "" {
		parts := strings.Split(strings.TrimPrefix(link.Path, "/"), "/")
		if len(parts) == 4 && parts[0] != "" && parts[1] != "" && parts[2] == "pull" && parts[3] == strconv.Itoa(number) {
			repo := parts[0] + "/" + parts[1]
			if !strings.EqualFold(link.Host, "github.com") {
				repo = link.Host + "/" + repo
			}
			return repo, nil
		}
	}
	return "", fmt.Errorf("GitHub did not supply a valid PR URL for #%d", number)
}

func (r *prReadyReviews) runCommand(ctx context.Context, command, repo string) error {
	process := exec.CommandContext(ctx, "sh", "-c", command)
	process.Env = append(os.Environ(),
		"TMUX_AI_PR_REPO="+repo,
		"TMUX_AI_PR_NUMBER="+strconv.Itoa(r.options.Number),
		"TMUX_AI_PR_URL="+r.target.URL,
		"TMUX_AI_PR_HEAD="+r.target.Head,
		"GH_PROMPT_DISABLED=1",
		"GIT_TERMINAL_PROMPT=0",
	)
	process.Stdout, process.Stderr = r.out, r.out
	process.WaitDelay = 2 * time.Second
	setPRReviewCommandCancellation(process)
	if err := process.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	return nil
}

func (r *prReadyReviews) runAgent(ctx context.Context, program string) (result error) {
	dir, err := newAgentTaskDir("tmux-ai-pr-review-")
	if err != nil {
		return err
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			result = errors.Join(result, err)
		}
	}()
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	agent := managedPRAgents{executor: r.executor, options: r.options, out: r.out, checkout: cwd}
	if r.managed != nil {
		if err := r.managed.holdPRSession(ctx, r.target.URL, r.options.Number, ""); err != nil {
			return err
		}
		agent.session = r.managed.session
		agent.prURL = r.target.URL
	} else if r.readyPane != nil {
		pane, err := r.readyPane(ctx)
		if err != nil {
			return err
		}
		if err := agent.useReadySession(ctx, pane); err != nil {
			return err
		}
	}
	agent.options.GenericPrompts = true
	defer func() {
		if pane := agent.panes[prSupplementalReview]; pane != "" {
			if err := killPRPane(ctx, r.executor, pane); err != nil {
				result = errors.Join(result, fmt.Errorf("close review agent pane %s: %w", pane, err))
			}
		}
	}()
	pane, err := agent.launchAgent(ctx, r.options.Number, prSupplementalReview, program)
	if err != nil {
		return err
	}
	receipt := filepath.Join(dir, "published")
	blocked := filepath.Join(dir, "blocked")
	prompt := forgeFor(ctx).reviewPrompt(r.target, receipt, blocked)
	if err := sendAgentTask(ctx, r.executor, pane, dir, "PR review", prompt, "", r.options, r.out, nil, false); err != nil {
		return err
	}

	watch := prPaneWatch{executor: r.executor, number: r.options.Number, out: r.out, quiet: !r.options.WatchPane,
		diagnoseAfter: r.options.DiagnoseIdleAfter, diagnose: r.diagnose, systemOne: r.systemOne}
	defer watch.resetSystemOne()
	fmt.Fprintf(r.out, "Waiting for review agent pane %s to publish its review.\n", pane)
	for ctx.Err() == nil {
		info, err := os.Lstat(receipt)
		switch {
		case err == nil && info.IsDir():
			return agent.waitRunExit(ctx, pane)
		case err == nil:
			return fmt.Errorf("invalid publication receipt from pane %s", pane)
		case !os.IsNotExist(err):
			return fmt.Errorf("read publication receipt from pane %s: %w", pane, err)
		}
		report, err := readGenericPRReport(blocked)
		if err != nil {
			return fmt.Errorf("read blocker from pane %s: %w", pane, err)
		}
		if len(report) > 0 {
			return fmt.Errorf("pane %s reported a blocker: %q", pane, strings.TrimSpace(string(report)))
		}
		if err := watch.poll(ctx, prSupplementalReview, pane, time.Now()); err != nil {
			return err
		}
		if err := waitPRPoll(ctx, min(r.options.PollInterval, time.Second)); err != nil {
			break
		}
	}
	return fmt.Errorf("waiting for pane %s to publish its review: %w", pane, ctx.Err())
}

func (githubForge) reviewRepo(ref string, number int) (string, error) {
	return reviewRepoFromPRURL(ref, number)
}

func (githubForge) reviewPrompt(target prWorkflowView, receipt, blocked string) string {
	return fmt.Sprintf("Review PR %s at HEAD %s. Use the GitHub PR URL to read the diff and the repository instructions and files at that revision as needed. "+
		"The current working directory may belong to a different repository or branch. Verify the PR head before reviewing and again before publishing. "+
		supplementalReviewRules+
		"After confirming the review was published, create the empty directory %q as your last action and return to the input prompt. "+
		"If publishing fails or the head changes, write a short explanation to %q and leave the publication directory absent.",
		target.URL, target.Head, receipt, blocked)
}
