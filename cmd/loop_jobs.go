package cmd

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/llmore/tmux-ai/internal/tmux"
	"github.com/spf13/cobra"
)

const loopPaneIdentity = tmuxServerFormat + "\t#{pane_pid}"

func init() {
	rootCmd.AddCommand(newLoopServerCommand(), newLoopJobsCommand(), newLoopMonitorCommand(), &cobra.Command{
		Use: "loop-worker DIR ID", Hidden: true, SilenceUsage: true, Args: cobra.ExactArgs(2),
		PersistentPreRunE: func(*cobra.Command, []string) error { return nil },
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			// The server holds the write end. EOF also stops this runner if
			// the server is killed without a chance to signal its child.
			parent := os.NewFile(3, "loop server lifetime")
			defer parent.Close()
			syscall.CloseOnExec(3)
			go func() {
				_, _ = io.Copy(io.Discard, parent)
				stop()
			}()
			return runLoopWorker(ctx, cmd.OutOrStdout(), args[0], args[1])
		},
	})
}

func loopCommand(use, short string) *cobra.Command {
	return &cobra.Command{Use: use, Short: short, Annotations: map[string]string{noLLMAnnotation: "true"}}
}

func newLoopServerCommand() *cobra.Command {
	group := loopCommand("server", "Manage the local loop server")
	for _, action := range []string{"start", "serve", "status", "stop"} {
		action := action
		command := loopCommand(action, map[string]string{
			"start": "Start in the background", "serve": "Run in the foreground",
			"status": "Check whether the server is accepting requests", "stop": "Stop the server and its active runner",
		}[action])
		command.Args = cobra.NoArgs
		command.PersistentPreRunE = func(*cobra.Command, []string) error { return nil }
		command.RunE = func(cmd *cobra.Command, _ []string) error {
			dir, err := loopStateDir()
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			out := cmd.OutOrStdout()
			switch action {
			case "start":
				return startLoopServer(ctx, out, dir)
			case "serve":
				return serveLoopJobs(ctx, dir)
			case "status":
				if _, err := loopCall(ctx, dir, loopRequest{Action: "status"}); err != nil {
					return err
				}
				_, err = fmt.Fprintln(out, "tmux-ai server is running.")
				return err
			default:
				if _, err := loopCall(ctx, dir, loopRequest{Action: "shutdown"}); err != nil {
					return err
				}
				// The service lock is released only after the worker has stopped
				// and its result has been persisted.
				wait, cancel := context.WithTimeout(ctx, 50*time.Second)
				defer cancel()
				if err := waitLoopLock(wait, filepath.Join(dir, "server.lock")); err != nil {
					return err
				}
				_, err = fmt.Fprintln(out, "tmux-ai server stopped.")
				return err
			}
		}
		group.AddCommand(command)
	}
	return group
}

func waitLoopLock(ctx context.Context, path string) error {
	for ctx.Err() == nil {
		lock, err := lockLoopFile(path, syscall.LOCK_EX)
		if err == nil {
			return lock.Close()
		}
		if !errors.Is(err, errLoopLocked) {
			return err
		}
		if err := waitPRPoll(ctx, 100*time.Millisecond); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func startLoopServer(ctx context.Context, out io.Writer, dir string) error {
	if _, err := loopCall(ctx, dir, loopRequest{Action: "status"}); err == nil {
		_, err = fmt.Fprintln(out, "tmux-ai server is already running.")
		return err
	}
	if err := prepareLoopDir(dir); err != nil {
		return err
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	logPath := filepath.Join(dir, "server.log")
	log, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer log.Close()
	daemon := exec.Command(executable, "server", "serve")
	daemon.Stdout, daemon.Stderr = log, log
	daemon.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := daemon.Start(); err != nil {
		return err
	}
	if err := daemon.Process.Release(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for ctx.Err() == nil {
		if _, err := loopCall(ctx, dir, loopRequest{Action: "status"}); err == nil {
			_, err = fmt.Fprintln(out, "tmux-ai server started.")
			return err
		}
		if err := waitPRPoll(ctx, 50*time.Millisecond); err != nil {
			break
		}
	}
	return fmt.Errorf("server did not start; see %s: %w", logPath, ctx.Err())
}

func lockForegroundLoop() (*os.File, error) {
	dir, err := loopStateDir()
	if err != nil {
		return nil, err
	}
	// A server and its runners need the state directory and its runner lock.
	// When this loop cannot use them, neither can a background job, so there
	// is nothing to coordinate with and the loop runs as without a server.
	if err := prepareLoopDir(dir); err != nil {
		return nil, nil
	}
	lock, err := lockLoopFile(filepath.Join(dir, "runner.lock"), syscall.LOCK_SH)
	if errors.Is(err, errLoopLocked) {
		return nil, err
	}
	if err != nil {
		return nil, nil
	}
	// Without a server no runner works on a record left Running, so it counts
	// as the next server start would count it: only saved item progress means
	// that work may have been dispatched.
	serverless := false
	if server, err := lockLoopFile(filepath.Join(dir, "server.lock"), syscall.LOCK_SH); err == nil {
		serverless = true
		server.Close()
	}
	entries, err := os.ReadDir(dir)
	if err == nil {
		for _, entry := range entries {
			id, ok := strings.CutSuffix(entry.Name(), ".job.json")
			if !ok || !validLoopID(id) {
				continue
			}
			var job loopJob
			if err = readLoopJSON(filepath.Join(dir, entry.Name()), &job); err != nil {
				break
			}
			// A preview dispatches nothing and takes no runner lock. Its record
			// can stay Running after a server crash until the next start.
			active := job.State == jobRunning || job.State == jobStopping
			if active && serverless {
				var progress loopProgress
				readErr := readLoopJSON(loopJobPath(dir, id, ".progress.json"), &progress)
				active = progress.Item != 0 || (readErr != nil && !errors.Is(readErr, os.ErrNotExist))
			}
			if !job.Spec.Options.DryRun && (job.Hold || active) {
				err = fmt.Errorf("job %s owns the loop runner; see tmux-ai jobs list", id)
				break
			}
		}
	}
	if err != nil {
		lock.Close()
		return nil, err
	}
	return lock, nil
}

func submitLoopJob(ctx context.Context, out io.Writer, kind string, options prLoopOptions, numbers []int, issueAgent string) error {
	dir, err := loopStateDir()
	if err != nil {
		return err
	}
	work, err := os.Getwd()
	if err != nil {
		return err
	}
	if options.Forge != "local" && (options.Repo == "" || forgeFor(ctx).name() != "github") {
		repo, err := queryIssueLoopRepository(ctx, options.Repo)
		if err != nil {
			return fmt.Errorf("resolve background job repository: %w", err)
		}
		options.Repo = repo.selector()
		options.ForgeRepoID = repo.ID
	}
	spec := loopJobSpec{Kind: kind, Dir: work, TMUX: os.Getenv("TMUX"), TMUXPane: os.Getenv("TMUX_PANE"),
		Options: options, Numbers: numbers, IssueAgent: issueAgent, Model: model, Host: ollamaHost,
		LegacyDiagnostics: options.legacyPaneDiagnostics}
	ex := tmux.NewExecutor()
	if !options.DryRun {
		server, err := ex.ExecContext(ctx, "display-message", "-p", tmuxServerFormat)
		if err != nil && (!options.launchAgents() || !isTmuxServerAbsent(err)) {
			return fmt.Errorf("identify submitted tmux server: %w", err)
		}
		spec.Server = strings.TrimSpace(server)
		if !options.launchAgents() {
			draft, ready, err := resolvePRLoopTargets(ctx, ex, newResolver().Aliases.Resolve, options.DraftPane, options.ReadyPane, spec.TMUXPane)
			if err != nil {
				return err
			}
			spec.Options.DraftPane, spec.Options.ReadyPane = draft, ready
			if spec.Panes, err = pinLoopPanes(ctx, ex, draft, ready); err != nil {
				return err
			}
		}
	}
	result, err := loopCall(ctx, dir, loopRequest{Action: "submit", Spec: &spec})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, result.ID)
	return err
}

func (o prLoopOptions) saveItemResult(paused bool) error {
	p := o.jobProgress
	if p == nil {
		return nil
	}
	if p.Results == nil {
		p.Results = make(map[int]loopItemResult)
	}
	p.Results[p.Item] = loopItemResult{PR: p.PR, Reason: p.Phase, Paused: paused}
	return o.saveJobProgress()
}

func runLoopWorker(ctx context.Context, out io.Writer, dir, id string) error {
	if !filepath.IsAbs(dir) || !validLoopID(id) {
		return errors.New("invalid loop worker arguments")
	}
	var job loopJob
	if err := readLoopJSON(loopJobPath(dir, id, ".job.json"), &job); err != nil {
		return err
	}
	if job.ID != id || job.State != jobRunning {
		return errors.New("job is no longer scheduled")
	}
	options := job.Spec.Options
	if !options.DryRun {
		for {
			lock, err := lockLoopFile(filepath.Join(dir, "runner.lock"), syscall.LOCK_EX)
			if err == nil {
				defer lock.Close()
				break
			}
			if !errors.Is(err, errLoopLocked) {
				return err
			}
			if err := waitPRPoll(ctx, 100*time.Millisecond); err != nil {
				return err
			}
		}
	}
	path := loopJobPath(dir, id, ".progress.json")
	var progress loopProgress
	if err := readLoopJSON(path, &progress); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	numbers := job.Spec.Numbers
	if job.Spec.Kind == "issue-loop" && progress.Dependencies != nil {
		numbers = append(numbers, progress.Dependencies.Extra...)
	}
	if progress.Index < 0 || progress.Index >= len(numbers) {
		return errors.New("invalid saved loop position")
	}
	options.jobProgress = &progress
	options.jobID = id
	options.jobStartIndex = progress.Index
	options.jobNumbers = job.Spec.Numbers
	options.saveJobProgress = func() error { return saveLoopJSON(path, progress) }
	options.legacyPaneDiagnostics = job.Spec.LegacyDiagnostics
	model, ollamaHost = job.Spec.Model, job.Spec.Host
	// A queued or merged PR needs no pane, so a confirmed retry accepts the
	// merge even after the pane or tmux server went away.
	options.verifyJobTargets = loopJobServer(job)
	options.pinnedPanes = job.Spec.Panes
	if progress.Phase == loopPhaseBatchDeferred || progress.Phase == inputError {
		progress.Phase = "checking GitHub"
		if err := options.saveJobProgress(); err != nil {
			return err
		}
	}
	err := executeLoop(ctx, out, options, numbers[progress.Index:], job.Spec.Kind == "issue-loop", job.Spec.IssueAgent)
	_, deferred := err.(deferredIssueBatch)
	switch {
	case isWrongTarget(err):
		progress.Phase = inputError
	case deferred:
		progress.Phase = loopPhaseBatchDeferred
	default:
		return err
	}
	if saveErr := options.saveJobProgress(); saveErr != nil {
		return errors.Join(err, saveErr)
	}
	return err
}

// loopJobServer checks that the tmux server the job was submitted with is
// still running. Pane IDs are unique within one server's lifetime, so a pane
// ID can only name another pane after a server restart. A pane respawned
// under the same ID is caught by loopPaneGuard. A job submitted without a
// tmux server launches managed agents in whichever server runs, since it
// names no pane of its own.
func loopJobServer(job loopJob) func(context.Context) error {
	return func(ctx context.Context) error {
		if expected := job.Spec.Server; expected != "" {
			actual, err := tmux.NewExecutor().ExecContext(ctx, "display-message", "-p", tmuxServerFormat)
			if err != nil || strings.TrimSpace(actual) != expected {
				return fmt.Errorf("saved tmux server is unavailable or was replaced; inspect the retained work and submit a new job")
			}
		}
		return nil
	}
}

// recordLoopPane records the pane a job uses and its identity when the pane
// changes. It runs on every poll, so a recorded pane that has since closed
// must not fail it.
func recordLoopPane(ctx context.Context, ex tmux.Executor, options prLoopOptions, pane string) error {
	if p := options.jobProgress; p == nil || p.Pane == pane {
		return nil
	}
	return refreshLoopPane(ctx, ex, options, pane, "")
}

// forgetLoopReadyPane clears the recorded Ready agent before a managed agent
// starts. A stop before refreshLoopPane records a new Ready pane, or while
// another agent runs, then leaves no record, and a resume asks for
// confirmation instead of missing that agent.
func forgetLoopReadyPane(options prLoopOptions) error {
	p := options.jobProgress
	if p == nil || p.ReadyPane == "" {
		return nil
	}
	p.ReadyPane, p.ReadyIdentity = "", ""
	return options.saveJobProgress()
}

// refreshLoopPane reads the pane's identity even when the pane ID is
// unchanged: a managed agent launched in a new tmux server can get the same
// pane ID, such as %0, as the closed pane before it (#89). A Ready agent's
// pane is also recorded as the job's Ready agent.
func refreshLoopPane(ctx context.Context, ex tmux.Executor, options prLoopOptions, pane string, phase prPhase) error {
	p := options.jobProgress
	if p == nil {
		return nil
	}
	identity, err := readLoopPaneIdentity(ctx, ex, pane)
	if err != nil {
		return err
	}
	ready := phase == prReady
	if p.Pane == pane && p.Identity == identity && (!ready || p.ReadyPane == pane && p.ReadyIdentity == identity) {
		return nil
	}
	p.Pane, p.Identity = pane, identity
	if ready {
		p.ReadyPane, p.ReadyIdentity = pane, identity
	}
	return options.saveJobProgress()
}

func readLoopPaneIdentity(ctx context.Context, ex tmux.Executor, pane string) (string, error) {
	result, err := ex.ExecContext(ctx, "display-message", "-p", "-t", pane, loopPaneIdentity)
	if err != nil {
		return "", err
	}
	identity := strings.TrimSpace(result)
	if len(strings.Split(identity, "\t")) != 3 {
		return "", fmt.Errorf("could not identify job pane %s", pane)
	}
	return identity, nil
}

func newLoopJobsCommand() *cobra.Command {
	group := loopCommand("jobs", "List and manage server jobs")
	group.PersistentPreRunE = func(*cobra.Command, []string) error { return nil }
	list := loopCommand("list", "List saved jobs")
	list.Args = cobra.NoArgs
	list.RunE = func(cmd *cobra.Command, _ []string) error {
		dir, err := loopStateDir()
		if err != nil {
			return err
		}
		return listLoopJobs(cmd.Context(), cmd.OutOrStdout(), dir)
	}
	group.AddCommand(list)
	for _, action := range []string{"show", "logs", "pane", "stop", "resume", "release"} {
		action := action
		var confirmed, retry, follow bool
		sub := loopCommand(action+" ID", map[string]string{
			"show": "Show a job's repository, stage and progress", "logs": "Print runner output",
			"pane": "Locate the last recorded pane", "stop": "Stop a queued or running job",
			"resume": "Run the current item of a stopped or interrupted job again (requires --confirmed --retry unless the job stopped in the Ready phase and the Ready agent it launched is gone)", "release": "Release the queue after checking retained work",
		}[action])
		sub.Args = cobra.ExactArgs(1)
		switch action {
		case "logs":
			sub.Flags().BoolVar(&follow, "follow", false, "Wait for further runner output")
		case "resume", "release":
			sub.Flags().BoolVar(&confirmed, "confirmed", false, "Confirm that retained agent work has been inspected and is safe to leave")
		}
		if action == "resume" {
			sub.Flags().BoolVar(&retry, "retry", false, "Allow dispatch of the current item after verifying that it is safe to retry")
		}
		sub.RunE = func(cmd *cobra.Command, args []string) error {
			dir, err := loopStateDir()
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			return runLoopJobAction(ctx, cmd.OutOrStdout(), dir, loopRequest{Action: action, ID: args[0], Confirm: confirmed, Retry: retry}, follow)
		}
		group.AddCommand(sub)
	}
	return group
}

func listLoopJobs(ctx context.Context, out io.Writer, dir string) error {
	result, err := loopCall(ctx, dir, loopRequest{Action: "list"})
	if err != nil {
		return err
	}
	table := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "ID\tTYPE\tSTATE\tITEM\tPHASE\tPANE")
	for _, j := range result.Jobs {
		item := ""
		if p := j.Progress; p.Item != 0 {
			total := len(j.Numbers)
			if p.Dependencies != nil {
				total += len(p.Dependencies.Extra)
			}
			item = fmt.Sprintf("#%d (%d/%d)", p.Item, p.Index+1, total)
			if j.Kind == "issue-loop" && p.PR != 0 {
				item += fmt.Sprintf(" -> PR #%d", p.PR)
			}
		}
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\t%s\n", j.ID, j.Kind, j.State, item, j.Progress.Phase, j.Progress.Pane)
	}
	return table.Flush()
}

func findLoopJob(ctx context.Context, dir, id string) (loopView, error) {
	result, err := loopCall(ctx, dir, loopRequest{Action: "list"})
	if err != nil {
		return loopView{}, err
	}
	for _, job := range result.Jobs {
		if job.ID == id {
			return job, nil
		}
	}
	return loopView{}, fmt.Errorf("unknown job %q", id)
}

func runLoopJobAction(ctx context.Context, out io.Writer, dir string, req loopRequest, follow bool) error {
	if !validLoopID(req.ID) {
		return fmt.Errorf("invalid job ID %q", req.ID)
	}
	switch req.Action {
	case "stop", "resume", "release":
		if req.Retry && !req.Confirm {
			return errors.New("--retry requires --confirmed")
		}
		if _, err := loopCall(ctx, dir, req); err != nil {
			return err
		}
		_, err := fmt.Fprintln(out, req.ID)
		return err
	}
	job, err := findLoopJob(ctx, dir, req.ID)
	if err != nil {
		return err
	}
	p := job.Progress
	switch req.Action {
	case "show":
		_, err := fmt.Fprintf(out, "%s %s %s\nRepository: %s\nCheckout: %s\nItems: %v\nCurrent item: %d\nPR: %d\nPhase: %s\nLast pane: %s\n%s\n",
			job.ID, job.Kind, job.State, job.Repo, job.Dir, job.Numbers, p.Item, p.PR, p.Phase, p.Pane, job.Detail)
		return err
	case "pane":
		socket, _, ok := strings.Cut(p.Identity, "\t")
		if !ok || p.Pane == "" {
			return errors.New("no pane has been recorded for this job")
		}
		output, err := tmux.NewExecutor().ExecContext(ctx, "-S", socket, "display-message", "-p", "-t", p.Pane,
			loopPaneIdentity+"\n#{session_name}:#{window_index}.#{pane_index} #{pane_id}")
		if err != nil {
			return err
		}
		identity, location, _ := strings.Cut(strings.TrimRight(output, "\n"), "\n")
		if identity != p.Identity || location == "" {
			return errors.New("the recorded pane is no longer owned by this job")
		}
		_, err = fmt.Fprintf(out, "%s (socket %s)\n", location, socket)
		return err
	case "logs":
		return streamLoopLog(ctx, out, dir, job, follow)
	default:
		return fmt.Errorf("unknown job action %q", req.Action)
	}
}

func streamLoopLog(ctx context.Context, out io.Writer, dir string, job loopView, follow bool) error {
	var log *os.File
	defer func() {
		if log != nil {
			log.Close()
		}
	}()
	for {
		if log == nil {
			file, err := os.Open(loopJobPath(dir, job.ID, ".log"))
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			log = file
		}
		if log != nil {
			if _, err := io.Copy(out, log); err != nil {
				return err
			}
		}
		if !follow || (job.State != jobQueued && job.State != jobRunning && job.State != jobStopping) {
			return nil
		}
		if err := waitPRPoll(ctx, 250*time.Millisecond); err != nil {
			return err
		}
		var err error
		job, err = findLoopJob(ctx, dir, job.ID)
		if err != nil {
			return err
		}
	}
}

func newLoopMonitorCommand() *cobra.Command {
	command := loopCommand("monitor", "Open the terminal loop job manager")
	command.Args = cobra.NoArgs
	command.PersistentPreRunE = func(*cobra.Command, []string) error { return nil }
	command.RunE = func(cmd *cobra.Command, _ []string) error {
		dir, err := loopStateDir()
		if err != nil {
			return err
		}
		out := cmd.OutOrStdout()
		ctx := cmd.Context()
		if err := listLoopJobs(ctx, out, dir); err != nil {
			return err
		}
		input := bufio.NewScanner(cmd.InOrStdin())
		for {
			fmt.Fprint(out, "\n[r] refresh  [show|logs|pane|stop ID]  [resume ID confirmed (retry)|release ID confirmed]  [q] quit\n> ")
			if !input.Scan() {
				return input.Err()
			}
			fields := strings.Fields(input.Text())
			switch {
			case len(fields) == 0 || fields[0] == "r":
				err = listLoopJobs(ctx, out, dir)
			case fields[0] == "q":
				return nil
			case len(fields) == 2 || (len(fields) == 3 && fields[2] == "confirmed"):
				// A confirmed resume is a retry; see jobs resume --confirmed --retry.
				confirmed := len(fields) == 3
				err = runLoopJobAction(ctx, out, dir, loopRequest{Action: fields[0], ID: fields[1], Confirm: confirmed, Retry: confirmed && fields[0] == "resume"}, false)
			default:
				err = errors.New("enter an action and its job ID")
			}
			if err != nil {
				fmt.Fprintln(out, err)
			}
		}
	}
	return command
}
