package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/llmore/tmux-ai/internal/ollama"
	"github.com/llmore/tmux-ai/internal/tmux"
	"github.com/spf13/cobra"
)

type prPhase string

const (
	prDraft  prPhase = "draft"
	prReady  prPhase = "ready"
	prQueued prPhase = "waiting for merge train"
	prMerged prPhase = "merged"
)

type prLoopOptions struct {
	Number                           int
	Repo, DraftPane, ReadyPane       string
	DraftAgent, ReadyAgent           string
	ReviewAgents, ReviewCommands     []string
	DraftCommand, ReadyCommand       string
	CloseRecommendationLabel         string
	ReadyToMergeLabel                string
	PollInterval, PhaseTimeout       time.Duration
	SubmitDelay, AgentStartTimeout   time.Duration
	TaskReceiptTimeout               time.Duration
	resumingDraft                    bool
	DiagnoseIdleAfter                time.Duration
	DiagnoseSystemOneModel           string
	StablePolls, MaxActions          int
	MaxAutoDrafts                    int
	Observe, DryRun, WatchPane       bool
	WaitDraftCI                      bool
	GenericPrompts, IsolatedCheckout bool
}

func init() { rootCmd.AddCommand(newPRLoopCommand(), newIssueLoopCommand()) }

func newPRLoopCommand() *cobra.Command { return newLoopCommand(false) }

func newIssueLoopCommand() *cobra.Command { return newLoopCommand(true) }

func newLoopCommand(issues bool) *cobra.Command {
	var options prLoopOptions
	var issueAgent string
	command := &cobra.Command{
		Use:         "pr-loop <PR-number> [PR-number...]",
		Short:       "Dispatch coding agents according to GitHub PR state",
		Annotations: map[string]string{noLLMAnnotation: "true"},
		Long: `Poll GitHub PR state with gh, without an LLM.
Draft and Ready PRs receive built-in instructions by default; merged PRs are done.
Set both --draft-command and --ready-command to use your own agent commands.
Ready PRs labeled merge-queue wait for the merge train without dispatching a command.
PRs are processed in the given order. A merge or a verified generic close recommendation advances the batch.
Use --draft-agent and --ready-agent to launch agents in the current working directory.
Use --isolated-checkout to launch them in a dedicated clone.
Use --wait-draft-ci to let the runner poll CI after the managed draft agent hands off a verified revision.
Use --ready-to-merge-label to use the built-in prompts and label a reviewed PR for manual merge.
Repeat --review-command and --review-agent to add reviewers before the Ready prompt.
External commands run first, then interactive reviewers. Each reviewer publishes its findings to the PR.
With prestarted panes, wait for both panes between PRs. Native commands also use /new.
An error stops the batch. A PR that is already merged is skipped.
With prestarted panes, prepare the PR branch in the target pane's local directory.
Switching branches requires a clean worktree. The pane keeps its existing work if already on the PR branch.
If the branch is in another local worktree, the command instructs the prestarted agent to work there.
The runner pastes prompts and submits them with Enter. Native commands keep their skill prefix.
Each observed phase is dispatched once; unchanged state never resends a command.
If a bot, such as a CI-failure workflow, returns a ready PR to Draft, the ready agent
finishes before the draft command is sent; more than --max-auto-drafts such
conversions stop the runner.
When using --draft-pane and --ready-pane, start both agents before invoking pr-loop.
Use --observe to resume a saved Draft task, or wait for the first PR to change state.
Use --watch-pane to report visible agent activity and alert on prompts that may need attention.
Use --diagnose-idle-after to optionally ask Ollama for a diagnostic when a pane stops progressing.
Use --diagnose-systemone-model for asynchronous System One classification (default idle interval 1m).
Without --repo, gh selects the repository from the working directory (or GH_REPO).
Bare window numbers select windows in the session containing $TMUX_PANE.

Example:
  tmux-ai pr-loop 333 334 335 \
    --draft-pane 1 --ready-pane 2`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			kind := "PR"
			if issues {
				kind = "Issue"
			}
			numbers, err := parseLoopNumbers(args, kind)
			if err != nil {
				return err
			}
			runOptions := options
			runOptions.DiagnoseSystemOneModel = strings.TrimSpace(runOptions.DiagnoseSystemOneModel)
			if runOptions.DiagnoseSystemOneModel != "" && !cmd.Flags().Changed("diagnose-idle-after") {
				runOptions.DiagnoseIdleAfter = time.Minute
			}
			customDraft := cmd.Flags().Changed("draft-command")
			customReady := cmd.Flags().Changed("ready-command")
			if cmd.Flags().Changed("ready-to-merge-label") {
				if runOptions.ReadyToMergeLabel == "" {
					return fmt.Errorf("--ready-to-merge-label requires a label name")
				}
				if customDraft || customReady {
					return fmt.Errorf("--ready-to-merge-label cannot be combined with --draft-command or --ready-command")
				}
			}
			if runOptions.GenericPrompts && (customDraft || customReady) {
				return fmt.Errorf("--generic-prompts cannot be combined with --draft-command or --ready-command")
			}
			if customDraft != customReady {
				return fmt.Errorf("--draft-command and --ready-command must be specified together")
			}
			runOptions.GenericPrompts = !customDraft
			if runOptions.GenericPrompts {
				runOptions.DraftCommand, runOptions.ReadyCommand = genericDraftPRPrompt, genericReadyPRPrompt
				if runOptions.ReadyToMergeLabel != "" {
					runOptions.ReadyCommand = genericLabelReadyPRPrompt
				}
			}
			if issues && !runOptions.launchAgents() {
				return fmt.Errorf("issue-loop requires --draft-agent and --ready-agent")
			}
			if issues && issueAgent != "" && strings.TrimSpace(issueAgent) == "" {
				return fmt.Errorf("--issue-agent must be a nonempty shell command")
			}
			if err := runOptions.validate(); err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			out := cmd.OutOrStdout()
			var issueBatch *issueLoop
			if issues {
				repo, err := queryIssueLoopRepository(ctx, runOptions.Repo)
				if err != nil {
					return err
				}
				runOptions.Repo = repo.selector()
				agent := issueAgent
				if agent == "" {
					agent = runOptions.DraftAgent
				}
				issueBatch = &issueLoop{repo: repo, numbers: numbers, agent: agent, options: runOptions, out: out}
			}
			return runPRBatch(ctx, runOptions, numbers, issueBatch, out)
		},
	}
	if issues {
		command.Use = "issue-loop <issue-number> [issue-number...]"
		command.Short = "Implement GitHub issues and process their PRs one at a time"
		command.Long = `Process GitHub issues in the given order. Reuse an existing linked PR or
launch an agent to implement the issue and create a Draft PR. Run the same
Draft, Ready and merge flow as pr-loop before starting the next issue.
The issue agent defaults to --draft-agent.
Issue implementation, Draft and Ready use the current working directory by default.
Issue implementation requires a clean checkout with origin pointing to the target repository.
Use --isolated-checkout for dedicated clones in all stages.
Use --dry-run to query GitHub and show the plan without launching agents.`
	}
	flags := command.Flags()
	if issues {
		flags.StringVar(&issueAgent, "issue-agent", "", "Shell command to launch for issue implementation (default: --draft-agent)")
	} else {
		flags.StringVar(&options.DraftPane, "draft-pane", "", "Prestarted agent for draft PRs: window number, alias, %ID, or session:window.pane")
		flags.StringVar(&options.ReadyPane, "ready-pane", "", "Prestarted agent for ready PRs: window number, alias, %ID, or session:window.pane")
		flags.StringVar(&options.ReadyToMergeLabel, "ready-to-merge-label", "", "Use built-in prompts and apply this existing GitHub label after review for manual merge")
		flags.StringArrayVar(&options.ReviewCommands, "review-command", nil, "Run a shell command that posts its review to the PR before the Ready prompt (repeatable)")
		flags.StringArrayVar(&options.ReviewAgents, "review-agent", nil, "Launch an interactive coding agent that posts its review to the PR before the Ready prompt (repeatable)")
	}
	flags.BoolVar(&options.Observe, "observe", false, "Resume the first PR's saved Draft task, or observe its state without sending")
	flags.StringVar(&options.Repo, "repo", "", "GitHub repository: [HOST/]OWNER/REPO (default: gh's current repository)")
	flags.StringVar(&options.DraftAgent, "draft-agent", "", "Shell command to launch for draft PRs, e.g. claude")
	flags.StringVar(&options.ReadyAgent, "ready-agent", "", "Shell command to launch for ready PRs, e.g. codex")
	flags.BoolVar(&options.WaitDraftCI, "wait-draft-ci", false, "Poll CI after the managed draft agent hands off a verified revision")
	checkoutHelp := "Use a dedicated clone for managed PR agents"
	if issues {
		checkoutHelp = "Use dedicated clones for Issue implementation and PR stages"
	}
	flags.BoolVar(&options.IsolatedCheckout, "isolated-checkout", false, checkoutHelp)
	flags.BoolVar(&options.GenericPrompts, "generic-prompts", false, "Explicitly select the built-in prompts, also used without custom commands")
	flags.StringVar(&options.CloseRecommendationLabel, "recommend-close-label", "", "Apply this existing GitHub label to a verified generic close recommendation")
	flags.DurationVar(&options.AgentStartTimeout, "agent-start-timeout", time.Minute, "Maximum wait for a launched agent to accept input")
	flags.DurationVar(&options.TaskReceiptTimeout, "task-receipt-timeout", defaultTaskReceiptTimeout, "Maximum wait for a task receipt after submission")
	flags.StringVar(&options.DraftCommand, "draft-command", "", "Custom Draft agent command; requires --ready-command; {pr} is replaced by the PR number")
	flags.StringVar(&options.ReadyCommand, "ready-command", "", "Custom Ready agent command; requires --draft-command; {pr} is replaced by the PR number")
	flags.DurationVar(&options.PollInterval, "poll-interval", 10*time.Second, "Interval between GitHub state queries")
	flags.IntVar(&options.StablePolls, "stable-polls", 2, "Consecutive observations required before dispatch")
	flags.DurationVar(&options.PhaseTimeout, "phase-timeout", 24*time.Hour, "Maximum wait for a workflow phase or for panes to return to a prompt between PRs (0 disables)")
	flags.DurationVar(&options.SubmitDelay, "submit-delay", time.Second, "Delay between pasting the native command and pressing Enter")
	flags.IntVar(&options.MaxActions, "max-actions", 20, "Maximum agent prompt dispatches per PR")
	flags.IntVar(&options.MaxAutoDrafts, "max-auto-drafts", 3, "Maximum bot-made Draft conversions per PR, such as after CI failures, handed back to the draft agent")
	flags.BoolVar(&options.WatchPane, "watch-pane", false, "Report visible activity in the active agent pane and alert when it may need attention")
	flags.DurationVar(&options.DiagnoseIdleAfter, "diagnose-idle-after", 0, "Ask Ollama for a diagnostic after this long without visible pane progress (0 disables)")
	flags.StringVar(&options.DiagnoseSystemOneModel, "diagnose-systemone-model", "", "Use this Ollama decision model for idle diagnostics (default interval 1m; 0 disables)")
	if issues {
		flags.BoolVar(&options.DryRun, "dry-run", false, "Preview issue and PR actions without launching agents or writing to GitHub")
	} else {
		flags.BoolVar(&options.DryRun, "dry-run", false, "Show the initial action for each PR without sending input or connecting to tmux")
	}
	return command
}

func runPRBatch(ctx context.Context, options prLoopOptions, numbers []int, issues *issueLoop, out io.Writer) (runErr error) {
	runOptions := options
	ex := tmux.NewExecutor()
	var diagnose func(context.Context, string) (prPaneDiagnosis, error)
	var systemOne prSystemOneDiagnoser
	if runOptions.DiagnoseIdleAfter > 0 && !runOptions.DryRun {
		if runOptions.DiagnoseSystemOneModel != "" {
			systemOne = newPRSystemOneDiagnoser(ollamaHost, runOptions.DiagnoseSystemOneModel)
		} else {
			client := ollama.NewClient(ollamaHost, model)
			diagnose = func(ctx context.Context, screen string) (prPaneDiagnosis, error) {
				return diagnosePRPane(ctx, client, screen)
			}
		}
	}
	if issues != nil {
		issues.systemOne = systemOne
	}
	var managed *managedPRAgents
	if runOptions.launchAgents() {
		managed = &managedPRAgents{executor: ex, options: runOptions, out: out}
	}
	aliases := newResolver().Aliases
	var draftPane, readyPane string
	var genericTask *genericPRTask
	var recovery *draftTaskRecovery
	defer func() {
		if recovery != nil {
			defer recovery.lock.Close()
			if record := recovery.record; record != nil && errors.Is(runErr, errTaskAgentExited) {
				if err := recovery.save(nil); err != nil {
					runErr = errors.Join(runErr, fmt.Errorf("retire the exited Draft task: %w", err))
				} else {
					fmt.Fprintf(out, "PR #%d: pane %s has exited. Inspect it, then rerun without --observe to start a new task.\n", runOptions.Number, record.Pane)
				}
			}
			if record := recovery.record; record != nil {
				fmt.Fprintf(out, "PR #%d: saved Draft task in pane %s; if its agent is still running, rerun the same command with --observe to resume without resending.\n", runOptions.Number, record.Pane)
				if genericTask != nil && genericTask.dir == record.TaskDir {
					genericTask = nil
				}
				if managed != nil && managed.draftCI != nil && managed.draftCI.dir == record.CIDir {
					managed.draftCI = nil
				}
			}
		}
		genericTask.cleanup(out)
		if managed != nil {
			managed.clearDraftCI()
		}
	}()
	paneForPhase := func(phase prPhase) (string, error) {
		if draftPane == "" {
			draft, ready, err := resolvePRLoopTargets(ex, aliases.Resolve, runOptions.DraftPane, runOptions.ReadyPane, os.Getenv("TMUX_PANE"))
			if err != nil {
				return "", err
			}
			draftPane, readyPane = draft, ready
		}
		if phase == prDraft {
			return draftPane, nil
		}
		return readyPane, nil
	}
	for index, item := range numbers {
		number := item
		if issues != nil {
			fmt.Fprintf(out, "[%d/%d] Issue #%d\n", index+1, len(numbers), number)
			resolved, err := issues.resolve(ctx, item)
			if err != nil {
				return fmt.Errorf("Issue #%d [%d/%d]: %w", number, index+1, len(numbers), err)
			}
			if resolved == 0 {
				continue
			}
			number = resolved
		}
		runOptions.Number = number
		runOptions.Observe = options.Observe && index == 0
		runOptions.resumingDraft = false
		if issues == nil && len(numbers) > 1 {
			fmt.Fprintf(out, "[%d/%d] PR #%d\n", index+1, len(numbers), number)
		}
		var reviews *prReadyReviews
		var reviewReady func(context.Context) error
		if len(runOptions.ReviewCommands) > 0 || len(runOptions.ReviewAgents) > 0 {
			reviews = &prReadyReviews{options: runOptions, executor: ex, out: out, diagnose: diagnose, systemOne: systemOne}
			reviewReady = reviews.run
		}
		var promptURL string
		openRecovery := func(ctx context.Context) error {
			if recovery != nil {
				return nil
			}
			if promptURL == "" {
				target, err := queryPRCheckoutTarget(ctx, runOptions.Repo, number)
				if err != nil {
					return err
				}
				promptURL = target.URL
			}
			var err error
			recovery, err = openDraftTaskRecovery(promptURL)
			return err
		}
		if runOptions.Observe && runOptions.GenericPrompts && !runOptions.DryRun {
			if err := openRecovery(ctx); err != nil {
				return fmt.Errorf("open PR #%d Draft recovery: %w", number, err)
			}
			if record := recovery.record; record != nil {
				phase, err := queryPRPhase(ctx, runOptions.Repo, number)
				if err != nil {
					return err
				}
				if phase != prMerged {
					var pane string
					if managed == nil {
						pane, err = paneForPhase(prDraft)
						if err != nil {
							return err
						}
					}
					genericTask, err = record.restore(ex, pane, managed, number)
					if err != nil {
						return err
					}
					fmt.Fprintf(out, "PR #%d: resuming the saved Draft task in pane %s.\n", number, record.Pane)
					if phase == prDraft {
						if err := waitForTaskReceipt(ctx, ex, record.Pane, record.TaskDir, "generic PR", runOptions, record.Submitted, taskReceiptWarning, out); err != nil {
							return err
						}
					}
					runOptions.resumingDraft = true
				}
			}
		}
		send := func(ctx context.Context, phase prPhase, text string) error {
			deliver := func(ctx context.Context, pane, prompt string) error {
				return sendNativePRCommand(ctx, ex, pane, prompt, runOptions.SubmitDelay)
			}
			if runOptions.GenericPrompts {
				if promptURL == "" {
					target, err := queryPRCheckoutTarget(ctx, runOptions.Repo, number)
					if err != nil {
						return fmt.Errorf("%w: resolve PR URL for the built-in prompt: %w", errPRBranchPreparation, err)
					}
					promptURL = target.URL
				}
				text = strings.Replace(text, "{pr-url}", promptURL, 1)
				if reviews != nil && phase == prReady {
					text += " Read the supplemental reviewers' PR comments and reviews for the current HEAD and evaluate their findings under repository policy."
				}
				if issues != nil && phase == prReady {
					text += fmt.Sprintf(" Before merging or enqueuing, recheck that GitHub still lists %s/issues/%d in the PR's closing issue references. Report a blocker if that link is missing.", issues.repo.URL, item)
				}
				if err := openRecovery(ctx); err != nil {
					return fmt.Errorf("%w: open PR #%d Draft recovery: %w", errTaskDelivery, number, err)
				}
				if record := recovery.record; record != nil {
					if genericTask == nil || genericTask.dir != record.TaskDir {
						return fmt.Errorf("%w: PR #%d already has a saved Draft task in pane %s; rerun with --observe", errTaskDelivery, number, record.Pane)
					}
					if phase != prDraft {
						if err := recovery.save(nil); err != nil {
							return fmt.Errorf("retire Draft recovery before Ready dispatch: %w", err)
						}
					}
				}
				next, err := newGenericPRTask(number, phase, promptURL)
				if err != nil {
					return fmt.Errorf("prepare generic PR task: %w", err)
				}
				previous := genericTask
				defer func() {
					if genericTask == next {
						previous.cleanup(out)
					} else if recovery == nil || recovery.record == nil || recovery.record.TaskDir != next.dir {
						next.cleanup(out)
					}
				}()
				deliver = func(ctx context.Context, pane, prompt string) error {
					if phase != prDraft {
						genericTask = next
						return next.send(ctx, ex, pane, prompt, runOptions, out, nil)
					}
					finding, err := previous.repairPrompt(ctx, number, out)
					if err != nil {
						return err
					}
					prior := recovery.record
					saveTask := func() error {
						identity, err := captureDraftPaneIdentity(ex, pane)
						if err != nil {
							return err
						}
						hash, err := draftPromptHash(next.dir)
						if err != nil {
							return err
						}
						record := &draftTaskRecord{
							URL: promptURL, Pane: pane, Identity: identity, TaskDir: next.dir, Submitted: time.Now(), PromptHash: hash,
						}
						if managed != nil {
							record.Checkout, record.Session, record.OwnedCheckout = managed.checkout, managed.session, managed.ownedCheckout
							record.CheckoutSequence = managed.checkoutSequence
							if pane := managed.panes[prReady]; pane != "" {
								if identity, err := captureDraftPaneIdentity(ex, pane); err == nil {
									record.ReadyPane, record.ReadyIdentity = pane, identity
								}
							}
							if managed.draftCI != nil {
								record.CIDir = managed.draftCI.dir
							}
						}
						if err := recovery.save(record); err != nil {
							return fmt.Errorf("save Draft task before Enter: %w", err)
						}
						genericTask = next
						return nil
					}
					err = next.send(ctx, ex, pane, prompt+finding, runOptions, out, saveTask)
					if errors.Is(err, errPRNotSubmitted) && genericTask == next {
						if rollbackErr := recovery.save(prior); rollbackErr != nil {
							return errors.Join(err, fmt.Errorf("restore previous Draft task: %w", rollbackErr))
						}
						genericTask = previous
					}
					return err
				}
			}
			if phase == prReady && reviews != nil {
				sendPrompt := deliver
				deliver = func(ctx context.Context, pane, prompt string) error {
					if err := reviews.verify(ctx); err != nil {
						return fmt.Errorf("%w: %w", errPRReadyReviews, err)
					}
					return sendPrompt(ctx, pane, prompt)
				}
			}
			if issues != nil {
				sendPrompt := deliver
				deliver = func(ctx context.Context, pane, prompt string) error {
					if err := issues.verifyHandoff(ctx, item, number); err != nil {
						return fmt.Errorf("%w: %w", errIssuePRHandoff, err)
					}
					return sendPrompt(ctx, pane, prompt)
				}
			}
			if managed != nil {
				return managed.send(ctx, number, phase, text, deliver)
			}
			pane, err := paneForPhase(phase)
			if err != nil {
				return err
			}
			return sendPreparedPRCommand(ctx, ex, pane, runOptions.Repo, number, text, deliver, out)
		}

		resetPanes := managed == nil && index+1 < len(numbers) && !runOptions.DryRun
		prActive := false
		watch := prPaneWatch{executor: ex, number: number, out: out, quiet: !runOptions.WatchPane,
			diagnoseAfter: runOptions.DiagnoseIdleAfter, diagnose: diagnose, systemOne: systemOne, systemOneContext: ctx}
		checkPane := func(ctx context.Context, phase prPhase) (string, error) {
			prActive = true
			if err := genericTask.checkReadyBlocker(ctx, number, phase, out); err != nil {
				return "", err
			}
			var beforeAccept func(context.Context) error
			if issues != nil {
				beforeAccept = func(ctx context.Context) error {
					return issues.verifyHandoff(ctx, item, number)
				}
			}
			if err := genericTask.checkCloseRecommendation(ctx, number, phase, runOptions.CloseRecommendationLabel, beforeAccept, out); err != nil {
				return "", err
			}
			if err := genericTask.checkReadyToMerge(ctx, phase, runOptions.ReadyToMergeLabel, out); err != nil {
				return "", err
			}
			if managed != nil {
				if phase == prDraft && managed.draftCI != nil {
					followup, waiting, err := managed.pollDraftCI(ctx, number)
					if waiting || err != nil {
						watch.resetSystemOne()
						return followup, err
					}
				}
				if pane := managed.panes[phase]; pane != "" {
					return "", watch.poll(ctx, phase, pane, time.Now())
				}
				return "", nil
			}
			pane, err := paneForPhase(phase)
			if err != nil {
				return "", err
			}
			return "", watch.poll(ctx, phase, pane, time.Now())
		}
		queryPhase := boundPRPhaseQuery(func() *genericPRTask { return genericTask }, queryPRPhase)
		query := queryPhase
		if issues != nil {
			query = func(ctx context.Context, repo string, pr int) (prPhase, error) {
				phase, err := queryPhase(ctx, repo, pr)
				if err == nil && phase == prMerged {
					err = issues.waitForIssueClosure(ctx, item, pr)
				}
				return phase, err
			}
		}
		var handBack func(context.Context) (bool, error)
		if !runOptions.DryRun {
			guard := &prDraftHandBack{number: number, limit: runOptions.MaxAutoDrafts, out: out,
				query: func(ctx context.Context) (prDraftCause, error) {
					return queryPRDraftCause(ctx, runOptions.Repo, number)
				},
				repair: func(ctx context.Context) (prRepairStatus, error) {
					return genericTask.confirmRepairHandoff(ctx, number, out)
				},
				waitRepair: func(ctx context.Context) error {
					return waitPRPoll(ctx, genericTask.repairPollDelay(runOptions.PollInterval))
				}}
			if managed != nil {
				guard.waitIdle = managed.waitForIdleAgent
			} else {
				guard.waitIdle = func(ctx context.Context) (bool, error) {
					pane, err := paneForPhase(prReady)
					if err != nil {
						return false, err
					}
					return waitForPRPaneIdle(ctx, ex, pane, runOptions, out)
				}
			}
			handBack = guard.beforeDraft
		}
		wait := func(ctx context.Context, delay time.Duration) error {
			return waitPRPoll(ctx, genericTask.repairPollDelay(delay))
		}
		waitingForDraftCI := func() bool {
			return managed != nil && managed.draftCI != nil && managed.draftCI.handoff != nil
		}
		err := runPRLoop(ctx, runOptions, query, send, reviewReady, checkPane, handBack, waitingForDraftCI, wait, time.Now, out)
		watch.resetSystemOne()
		if err != nil {
			if issues != nil {
				return fmt.Errorf("Issue #%d -> PR #%d [%d/%d]: %w", item, number, index+1, len(numbers), err)
			}
			if len(numbers) == 1 {
				return err
			}
			return fmt.Errorf("PR #%d [%d/%d]: %w", number, index+1, len(numbers), err)
		}
		if recovery != nil {
			if record := recovery.record; record != nil {
				if err := recovery.save(nil); err != nil {
					return fmt.Errorf("remove completed Draft recovery: %w", err)
				}
				if genericTask == nil {
					(&genericPRTask{dir: record.TaskDir}).cleanup(out)
					(&managedPRAgents{draftCI: draftCIFromRecord(record), out: out}).clearDraftCI()
				}
			}
			recovery.lock.Close()
			recovery = nil
		}
		if managed != nil {
			if err := managed.finishPR(ctx); err != nil {
				if issues != nil {
					return fmt.Errorf("after Issue #%d -> PR #%d: %w", item, number, err)
				}
				return fmt.Errorf("after PR #%d: %w", number, err)
			}
		} else if resetPanes && prActive {
			if _, err := paneForPhase(prDraft); err != nil {
				return fmt.Errorf("after PR #%d: %w", number, err)
			}
			if err := resetPRPanes(ctx, ex, []string{draftPane, readyPane}, runOptions, out); err != nil {
				return fmt.Errorf("after PR #%d: %w", number, err)
			}
		}
		genericTask.cleanup(out)
		genericTask = nil
	}
	if managed != nil {
		managed.cleanupCheckout(ctx)
	}
	return nil
}

func parseLoopNumbers(args []string, kind string) ([]int, error) {
	numbers := make([]int, 0, len(args))
	seen := make(map[int]bool, len(args))
	for _, arg := range args {
		number, err := strconv.Atoi(arg)
		if err != nil || number <= 0 {
			return nil, fmt.Errorf("%s number must be a positive integer: %q", kind, arg)
		}
		if seen[number] {
			return nil, fmt.Errorf("duplicate %s number: %d", kind, number)
		}
		seen[number] = true
		numbers = append(numbers, number)
	}
	return numbers, nil
}

// Anchor numeric windows to the caller pane's session, never tmux's most recent
// client or a numeric session name. Resolve both targets once to pin pane IDs.
func resolvePRLoopTargets(ex tmux.Executor, alias func(string) string, draft, ready, callerPane string) (string, string, error) {
	targets := []string{alias(draft), alias(ready)}
	session := ""
	for i, target := range targets {
		if target != "" && strings.Trim(target, "0123456789") == "" {
			if callerPane == "" {
				return "", "", fmt.Errorf("window numbers require a current tmux pane (TMUX_PANE); use session:window outside tmux")
			}
			if session == "" {
				out, err := ex.Exec("display-message", "-p", "-t", callerPane, "#{session_id}")
				if err != nil {
					return "", "", fmt.Errorf("find current tmux session: %w", err)
				}
				session = strings.TrimSpace(out)
				if session == "" {
					return "", "", fmt.Errorf("cannot determine the current tmux session; use session:window")
				}
			}
			target = session + ":" + target
		}
		pane, err := ex.ResolveTarget(target)
		if err != nil {
			return "", "", fmt.Errorf("resolve pane %q: %w", target, err)
		}
		if pane == "" {
			return "", "", fmt.Errorf("cannot resolve pane %q", target)
		}
		targets[i] = pane
	}
	if targets[0] == targets[1] {
		return "", "", fmt.Errorf("draft and ready targets resolve to the same pane")
	}
	return targets[0], targets[1], nil
}

func (o prLoopOptions) validate() error {
	if o.IsolatedCheckout && !o.launchAgents() {
		return fmt.Errorf("--isolated-checkout requires --draft-agent and --ready-agent")
	}
	if label := o.CloseRecommendationLabel; label != "" {
		if !o.GenericPrompts {
			return fmt.Errorf("--recommend-close-label requires built-in prompts")
		}
		if strings.TrimSpace(label) != label || strings.IndexFunc(label, unicode.IsControl) >= 0 || strings.EqualFold(label, "merge-queue") {
			return fmt.Errorf("--recommend-close-label must be a non-queue label without surrounding whitespace or control characters")
		}
	}
	if label := o.ReadyToMergeLabel; label != "" {
		if strings.TrimSpace(label) != label || strings.IndexFunc(label, unicode.IsControl) >= 0 || strings.EqualFold(label, "merge-queue") {
			return fmt.Errorf("--ready-to-merge-label must be a non-queue label without surrounding whitespace or control characters")
		}
		if strings.EqualFold(label, o.CloseRecommendationLabel) {
			return fmt.Errorf("--ready-to-merge-label and --recommend-close-label must use different labels")
		}
	}
	if o.WaitDraftCI && !o.launchAgents() {
		return fmt.Errorf("--wait-draft-ci requires --draft-agent and --ready-agent")
	}
	if o.Repo != "" {
		parts := strings.Split(o.Repo, "/")
		if len(parts) < 2 || len(parts) > 3 || strings.IndexFunc(o.Repo, unicode.IsSpace) >= 0 || strings.ContainsAny(o.Repo, "\\:") {
			return fmt.Errorf("--repo must be [HOST/]OWNER/REPO")
		}
		for _, part := range parts {
			if part == "" || strings.HasPrefix(part, "-") || part == "." || part == ".." {
				return fmt.Errorf("--repo must be [HOST/]OWNER/REPO")
			}
		}
	}
	if (o.launchAgents() || o.GenericPrompts) && o.AgentStartTimeout <= 0 {
		return fmt.Errorf("--agent-start-timeout must be positive")
	}
	if o.TaskReceiptTimeout <= 0 {
		return fmt.Errorf("--task-receipt-timeout must be positive")
	}
	if o.launchAgents() {
		if strings.TrimSpace(o.DraftAgent) == "" || strings.TrimSpace(o.ReadyAgent) == "" {
			return fmt.Errorf("--draft-agent and --ready-agent must be specified together")
		}
		if o.DraftPane != "" || o.ReadyPane != "" {
			return fmt.Errorf("choose either --draft-agent and --ready-agent or --draft-pane and --ready-pane")
		}
	} else if strings.TrimSpace(o.DraftPane) == "" || strings.TrimSpace(o.ReadyPane) == "" || o.DraftPane == o.ReadyPane {
		return fmt.Errorf("--draft-pane and --ready-pane must be nonempty, different targets")
	}
	for _, text := range []string{o.DraftCommand, o.ReadyCommand} {
		if strings.TrimSpace(text) == "" || strings.IndexFunc(text, unicode.IsControl) >= 0 {
			return fmt.Errorf("native commands must be nonempty single lines without control characters")
		}
	}
	for _, commands := range [][]string{o.ReviewCommands, o.ReviewAgents} {
		for _, command := range commands {
			if strings.TrimSpace(command) == "" || strings.ContainsRune(command, 0) {
				return fmt.Errorf("--review-command and --review-agent require nonempty shell commands without NUL characters")
			}
		}
	}
	if o.PollInterval <= 0 || o.StablePolls <= 0 || o.MaxActions <= 0 || o.PhaseTimeout < 0 || o.SubmitDelay < 0 {
		return fmt.Errorf("poll interval, stable polls, and max actions must be positive; timeouts/delays must not be negative")
	}
	if o.DiagnoseIdleAfter < 0 {
		return fmt.Errorf("--diagnose-idle-after must not be negative")
	}
	if o.MaxAutoDrafts < 0 {
		return fmt.Errorf("--max-auto-drafts must not be negative")
	}
	return nil
}

func (o prLoopOptions) launchAgents() bool {
	return o.DraftAgent != "" || o.ReadyAgent != ""
}

// GitHub has OPEN/CLOSED/MERGED and a separate isDraft boolean. A merge-train
// label on a ready PR indicates a handoff to the train, not a completed merge.
func parsePRPhase(data []byte, number int) (prPhase, error) {
	var pr struct {
		Number  int    `json:"number"`
		State   string `json:"state"`
		IsDraft *bool  `json:"isDraft"`
		Labels  []struct {
			Name string `json:"name"`
		} `json:"labels"`
	}
	if err := json.Unmarshal(data, &pr); err != nil {
		return "", fmt.Errorf("invalid GitHub PR JSON: %w", err)
	}
	if pr.Number != number {
		return "", fmt.Errorf("GitHub returned PR #%d, expected #%d", pr.Number, number)
	}
	switch pr.State {
	case "MERGED":
		return prMerged, nil
	case "OPEN":
		if pr.IsDraft == nil {
			return "", fmt.Errorf("GitHub PR response is missing isDraft")
		}
		if *pr.IsDraft {
			return prDraft, nil
		}
		for _, label := range pr.Labels {
			if strings.EqualFold(label.Name, "merge-queue") {
				return prQueued, nil
			}
		}
		return prReady, nil
	case "CLOSED":
		return "", fmt.Errorf("PR #%d is closed without being merged; stopping", number)
	default:
		return "", fmt.Errorf("unknown GitHub PR state %q", pr.State)
	}
}

func queryPRPhase(ctx context.Context, repo string, number int) (prPhase, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	args := []string{"pr", "view", strconv.Itoa(number)}
	if repo != "" {
		args = append(args, "--repo", repo)
	}
	args = append(args, "--json", "number,state,isDraft,labels")
	data, err := runPRCheckoutCommand(ctx, "", "gh", args...)
	if err != nil {
		return "", &prQueryError{err}
	}
	return parsePRPhase(data, number)
}

// Only execution failures are retryable; a valid CLOSED response or invalid
// JSON must stop immediately rather than participate in state selection.
type prQueryError struct{ error }

type prPhaseQuery func(context.Context, string, int) (prPhase, error)
type prCommandSender func(context.Context, prPhase, string) error

type prWorkflowView struct {
	URL   string `json:"url"`
	Head  string `json:"headRefOid"`
	phase prPhase
}

var prHeadSHA = regexp.MustCompile("^[a-f0-9]{40}$")

func readPRWorkflowView(ctx context.Context, repo string, number int) (prWorkflowView, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	args := []string{"pr", "view", strconv.Itoa(number), "--json", "number,state,isDraft,labels,headRefOid,url"}
	if repo != "" {
		args = append(args, "--repo", repo)
	}
	var view prWorkflowView
	data, err := runPRCheckoutCommand(ctx, "", "gh", args...)
	if err != nil {
		return view, &prQueryError{err}
	}
	view.phase, err = parsePRPhase(data, number)
	if err != nil {
		return view, err
	}
	if err := json.Unmarshal(data, &view); err != nil {
		return view, fmt.Errorf("invalid GitHub PR #%d response: %w", number, err)
	}
	if view.phase != prMerged && !prHeadSHA.MatchString(view.Head) {
		return view, fmt.Errorf("GitHub PR #%d did not supply a valid HEAD SHA", number)
	}
	return view, nil
}

// handBack runs before a PR returns from the ready phase to the draft agent. It
// reports whether the Draft state must be confirmed again.
func runPRLoop(ctx context.Context, o prLoopOptions, query prPhaseQuery, send prCommandSender, reviewReady func(context.Context) error, checkPane func(context.Context, prPhase) (string, error), handBack func(context.Context) (bool, error), waitingForDraftCI func() bool, wait func(context.Context, time.Duration) error, now func() time.Time, out io.Writer) error {
	var dispatched, candidate prPhase
	var phaseStarted time.Time
	stable, actions, queryErrors := 0, 0, 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		keepCIHandoff := dispatched == prDraft && waitingForDraftCI != nil && waitingForDraftCI()
		queryCtx, cancelQuery := ctx, func() {}
		if keepCIHandoff && o.PhaseTimeout > 0 {
			remaining := o.PhaseTimeout - now().Sub(phaseStarted)
			if remaining <= 0 {
				return fmt.Errorf("PR #%d stayed in %s for %s; no command resent", o.Number, dispatched, o.PhaseTimeout)
			}
			queryCtx, cancelQuery = context.WithTimeout(ctx, remaining)
		}
		phase, err := query(queryCtx, o.Repo, o.Number)
		cancelQuery()
		var inspect prPhase
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			var retryable *prQueryError
			if !errors.As(err, &retryable) {
				return err
			}
			queryErrors++
			candidate, stable = "", 0
			if keepCIHandoff {
				fmt.Fprintf(out, "PR #%d: PR query failed (%d consecutive); retrying while waiting for Draft CI: %v\n", o.Number, queryErrors, err)
			} else if queryErrors >= 3 {
				return fmt.Errorf("PR query failed 3 consecutive times; no command resent: %w", err)
			} else {
				fmt.Fprintf(out, "PR query failed (%d/3): %v\n", queryErrors, err)
			}
		} else {
			queryErrors = 0
			switch phase {
			case prMerged:
				fmt.Fprintf(out, "PR %s#%d: merged; stopped.\n", o.Repo, o.Number)
				return nil
			case prQueued:
				if dispatched != prQueued {
					fmt.Fprintf(out, "PR #%d is in the merge train (merge-queue); waiting for GitHub to confirm merge.\n", o.Number)
					dispatched, phaseStarted = prQueued, now()
				}
				if o.DryRun {
					return nil
				}
				o.Observe = false
				candidate, stable = "", 0
			case prDraft, prReady:
				if phase == prReady && dispatched == prQueued {
					return fmt.Errorf("PR #%d left the merge train while still ready; inspect GitHub before retrying", o.Number)
				}
				if phase != candidate {
					candidate, stable = phase, 1
				} else if stable < o.StablePolls {
					stable++
				}
				if stable >= o.StablePolls && phase != dispatched {
					if o.Observe && dispatched == "" && (!o.resumingDraft || phase == prDraft) {
						fmt.Fprintf(out, "PR %s#%d: observing %s; initial command skipped.\n", o.Repo, o.Number, phase)
						o.Observe = false
					} else {
						if handBack != nil && !o.DryRun && phase == prDraft && (dispatched == prReady || dispatched == prQueued) {
							retry, err := handBack(ctx)
							if err != nil {
								return err
							}
							if retry {
								fmt.Fprintf(out, "PR %s#%d: confirming Draft again before handing it back.\n", o.Repo, o.Number)
								candidate, stable, phaseStarted = "", 0, now()
								continue
							}
						}
						if actions >= o.MaxActions {
							return fmt.Errorf("reached --max-actions=%d before merge", o.MaxActions)
						}
						if phase == prReady {
							if o.DryRun {
								showPRReviewPlan(o, out)
							} else if reviewReady != nil {
								if err := reviewReady(ctx); err != nil {
									return fmt.Errorf("%w: %w", errPRReadyReviews, err)
								}
							}
						}
						text, pane := o.ReadyCommand, o.ReadyPane
						if phase == prDraft {
							text, pane = o.DraftCommand, o.DraftPane
						}
						if o.launchAgents() {
							pane = o.ReadyAgent
							if phase == prDraft {
								pane = o.DraftAgent
							}
						}
						text = strings.ReplaceAll(text, "{pr}", strconv.Itoa(o.Number))
						shown := text
						if o.GenericPrompts {
							shown = "built-in " + string(phase) + " prompt"
						}
						fmt.Fprintf(out, "PR %s#%d: %s -> %s: %s\n", o.Repo, o.Number, phase, pane, shown)
						if o.DryRun && o.launchAgents() {
							if o.IsolatedCheckout {
								fmt.Fprintln(out, "Would prepare a dedicated clone before launching the agent.")
							} else {
								fmt.Fprintln(out, "Would check out the PR in the current working directory and verify its head before launching the agent.")
							}
							if phase == prDraft && o.WaitDraftCI {
								fmt.Fprintln(out, "Would poll CI after the draft agent hands off a verified revision.")
							}
						} else if o.DryRun {
							fmt.Fprintln(out, "Would prepare the PR branch in the target pane's working directory, or append instructions to use its existing worktree, before sending the native command.")
						}
						if o.DryRun {
							if o.ReadyToMergeLabel != "" {
								fmt.Fprintf(out, "Would apply label %q after a successful review for manual merge.\n", o.ReadyToMergeLabel)
							}
							return nil
						}
						if err := send(ctx, phase, text); err != nil {
							if errors.Is(err, errPRBranchPreparation) || errors.Is(err, errPRAgentStartup) || errors.Is(err, errIssuePRHandoff) || errors.Is(err, errPRReadyReviews) || errors.Is(err, errPRRepairDelivery) || errors.Is(err, errTaskDelivery) {
								return err
							}
							return fmt.Errorf("PR prompt delivery failed; delivery may be partial, inspect pane before restarting: %w", err)
						}
						actions++
					}
					if o.DryRun {
						return nil
					}
					dispatched, phaseStarted = phase, now()
					fmt.Fprintln(out, "Waiting for PR state to change; unchanged state will not resend the command.")
				}
				if phase == dispatched {
					inspect = phase
				}
			default:
				return fmt.Errorf("invalid PR workflow phase %q", phase)
			}
		}
		if inspect != "" && checkPane != nil && ctx.Err() == nil {
			checkCtx, cancel := ctx, func() {}
			if !phaseStarted.IsZero() && o.PhaseTimeout > 0 {
				checkCtx, cancel = context.WithTimeout(ctx, o.PhaseTimeout-now().Sub(phaseStarted))
			}
			followup, err := checkPane(checkCtx, inspect)
			if err == nil && followup != "" {
				if actions >= o.MaxActions {
					err = fmt.Errorf("reached --max-actions=%d before merge", o.MaxActions)
				} else {
					text := strings.ReplaceAll(o.DraftCommand, "{pr}", strconv.Itoa(o.Number))
					err = send(checkCtx, prDraft, text+" "+followup)
					if err != nil {
						err = fmt.Errorf("resume draft agent after CI: %w", err)
					}
					actions++
					phaseStarted = now()
				}
			}
			cancel()
			if errors.Is(err, errPRCloseRecommended) || errors.Is(err, errPRLabeledForMerge) {
				return nil
			}
			if err != nil {
				return err
			}
		}
		pollDelay := o.PollInterval
		if !phaseStarted.IsZero() && o.PhaseTimeout > 0 {
			remaining := o.PhaseTimeout - now().Sub(phaseStarted)
			if remaining <= 0 {
				return fmt.Errorf("PR #%d stayed in %s for %s; no command resent", o.Number, dispatched, o.PhaseTimeout)
			}
			pollDelay = min(pollDelay, remaining)
		}
		if err := wait(ctx, pollDelay); err != nil {
			return err
		}
	}
}

func waitPRPoll(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

const prNewSessionCommand = "/new"

var (
	prNewInput           = regexp.MustCompile(`(?m)^` + prHorizontalSpace + `*[›❯>]` + prHorizontalSpace + `*/new` + prHorizontalSpace + `*$`)
	prNewCurrentWorktree = regexp.MustCompile(`(?m)^` + prHorizontalSpace + `*[›❯>]` + prHorizontalSpace + `*(?:1\.` + prHorizontalSpace + `*)?Use current Git worktree(?:` + prHorizontalSpace + `|$)`)
	prNewError           = regexp.MustCompile("(?i)(?:unknown command:?\\s*/new|failed to (?:start a fresh session|read new session defaults))")
)

func resetPRPanes(ctx context.Context, ex tmux.Executor, panes []string, o prLoopOptions, out io.Writer) error {
	// GitHub can report a merge while the previous agents are still finishing.
	for _, pane := range panes {
		if err := waitForPRPanePrompt(ctx, ex, pane, o, out); err != nil {
			return err
		}
	}
	if o.GenericPrompts {
		return nil
	}
	for _, pane := range panes {
		fmt.Fprintf(out, "Starting a new conversation in pane %s with %s.\n", pane, prNewSessionCommand)
		if err := resetPRPane(ctx, ex, pane, o, out); err != nil {
			return fmt.Errorf("reset pane %s: %w", pane, err)
		}
	}
	return nil
}

func resetPRPane(ctx context.Context, ex tmux.Executor, pane string, o prLoopOptions, out io.Writer) error {
	poll := min(o.PollInterval, 200*time.Millisecond)
	// Require the slash command to reach the composer before submitting. The
	// prompt can look identical in the old and new conversations.
	confirmPaste := func() error {
		return waitForPRPaneScreen(ctx, ex, pane, poll, promptEchoTimeout, "show /new in its input prompt", io.Discard,
			func(screen string) (bool, error) { return prNewInput.MatchString(screen), nil })
	}
	if err := submitNativePRCommand(ctx, ex, pane, prNewSessionCommand, o.SubmitDelay, confirmPaste); err != nil {
		return err
	}
	sawWorktreePicker, selected := false, false
	return waitForPRPaneScreen(ctx, ex, pane, poll, o.PhaseTimeout, "finish /new and return to its input prompt", out,
		func(screen string) (bool, error) {
			if prNewError.MatchString(screen) {
				return false, fmt.Errorf("agent reported a failure starting a new conversation")
			}
			if strings.Contains(screen, "Where should the new conversation run?") {
				sawWorktreePicker = true
				if !selected && prNewCurrentWorktree.MatchString(screen) {
					if err := ctx.Err(); err != nil {
						return false, err
					}
					if _, err := ex.Exec("send-keys", "-t", pane, "Enter"); err != nil {
						return false, err
					}
					selected = true
				}
				return false, nil
			}
			activity, _ := inspectPRPaneScreen(screen)
			if activity != prPanePrompt || prNewInput.MatchString(screen) {
				return false, nil
			}
			if sawWorktreePicker && !selected {
				return false, fmt.Errorf("/new checkout selection was not confirmed")
			}
			return true, nil
		})
}

func waitForPRPanePrompt(ctx context.Context, ex tmux.Executor, pane string, o prLoopOptions, out io.Writer) error {
	return waitForPRPaneScreen(ctx, ex, pane, o.PollInterval, o.PhaseTimeout, "return to its input prompt", out,
		func(screen string) (bool, error) {
			activity, _ := inspectPRPaneScreen(screen)
			return activity == prPanePrompt, nil
		})
}

func waitForPRPaneScreen(ctx context.Context, ex tmux.Executor, pane string, poll, timeout time.Duration, expectation string, out io.Writer, check func(string) (bool, error)) error {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	reported := false
	for ctx.Err() == nil {
		if _, err := nativePRPaneState(ex, pane); err != nil {
			return err
		}
		screen, err := ex.CaptureScreenClean(pane)
		if err != nil {
			return fmt.Errorf("read pane %s before starting the next PR: %w", pane, err)
		}
		if ready, err := check(screen); ready || err != nil {
			return err
		}
		if !reported {
			fmt.Fprintf(out, "Waiting for pane %s to %s.\n", pane, expectation)
			reported = true
		}
		if err := waitPRPoll(ctx, poll); err != nil {
			return fmt.Errorf("waiting for pane %s to %s: %w", pane, expectation, err)
		}
	}
	return fmt.Errorf("waiting for pane %s to %s: %w", pane, expectation, ctx.Err())
}

func sendNativePRCommand(ctx context.Context, ex tmux.Executor, pane, text string, delay time.Duration) error {
	return submitNativePRCommand(ctx, ex, pane, text, delay, nil)
}

var errPRNotSubmitted = errors.New("Enter was not sent")

func submitNativePRCommand(ctx context.Context, ex tmux.Executor, pane, text string, delay time.Duration, beforeEnter func() error) (err error) {
	entered := false
	defer func() {
		if err != nil && !entered {
			err = fmt.Errorf("%w: %w", errPRNotSubmitted, err)
		}
	}()
	if err := ctx.Err(); err != nil {
		return err
	}
	state, err := nativePRPaneState(ex, pane)
	if err != nil {
		return err
	}
	if err := ex.SendTextContext(ctx, pane, text); err != nil {
		return err
	}
	if err := waitPRPoll(ctx, delay); err != nil {
		return err
	}
	// The agent may have exited during the paste/submit delay. Never press
	// Enter into a shell that replaced it, and never retry an ambiguous send.
	after := readPaneState(ex, pane)
	if !after.Known || after.Dead || after.InMode || after.Command != state.Command {
		return fmt.Errorf("pane %s changed during delivery", pane)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if beforeEnter != nil {
		if err := beforeEnter(); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	entered = true
	_, err = ex.Exec("send-keys", "-t", pane, "Enter")
	return err
}

func nativePRPaneState(ex tmux.Executor, pane string) (paneState, error) {
	state := readPaneState(ex, pane)
	if !state.Known || state.Dead || state.InMode || isShellCommand(state.Command) || state.Command == "" {
		return state, fmt.Errorf("pane %s must have a live foreground agent outside copy-mode; state=%+v", pane, state)
	}
	return state, nil
}
