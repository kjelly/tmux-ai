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
	if err := prepareLoopDir(dir); err != nil {
		return nil, err
	}
	lock, err := lockLoopFile(filepath.Join(dir, "runner.lock"), syscall.LOCK_SH)
	if err != nil {
		return nil, err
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
	if options.Repo == "" {
		repo, err := queryIssueLoopRepository(ctx, options.Repo)
		if err != nil {
			return fmt.Errorf("resolve background job repository: %w", err)
		}
		options.Repo = repo.selector()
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
			spec.DraftIdentity, err = readLoopPaneIdentity(ctx, ex, draft)
			if err != nil {
				return err
			}
			spec.ReadyIdentity, err = readLoopPaneIdentity(ctx, ex, ready)
			if err != nil {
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
	if progress.Index < 0 || progress.Index >= len(job.Spec.Numbers) {
		return errors.New("invalid saved loop position")
	}
	options.jobProgress = &progress
	options.jobStartIndex = progress.Index
	options.saveJobProgress = func() error { return saveLoopJSON(path, progress) }
	options.legacyPaneDiagnostics = job.Spec.LegacyDiagnostics
	model, ollamaHost = job.Spec.Model, job.Spec.Host
	// verifyTargets checks the saved tmux server and the submitted pane that
	// phase uses: the Draft pane for Draft, the Ready pane for Ready, and both
	// for any other phase. A pane that the next action does not use may be gone.
	serverVerified := false
	verifiedPanes := map[string]bool{}
	verifyTargets := func(ctx context.Context, phase prPhase) error {
		if !serverVerified {
			expected := job.Spec.Server
			if progress.Identity != "" {
				if index := strings.LastIndexByte(progress.Identity, '\t'); index >= 0 {
					expected = progress.Identity[:index]
				}
			}
			if expected != "" {
				actual, err := tmux.NewExecutor().ExecContext(ctx, "display-message", "-p", tmuxServerFormat)
				if err != nil || strings.TrimSpace(actual) != expected {
					return fmt.Errorf("saved tmux server is unavailable or was replaced; inspect the retained work and submit a new job")
				}
			}
			serverVerified = true
		}
		for _, target := range []struct {
			phase          prPhase
			pane, identity string
		}{
			{prDraft, options.DraftPane, job.Spec.DraftIdentity}, {prReady, options.ReadyPane, job.Spec.ReadyIdentity},
		} {
			if target.identity == "" || verifiedPanes[target.pane] || (phase == prDraft || phase == prReady) && phase != target.phase {
				continue
			}
			actual, err := readLoopPaneIdentity(ctx, tmux.NewExecutor(), target.pane)
			if err != nil {
				return err
			}
			if actual != target.identity {
				return fmt.Errorf("submitted pane %s was replaced; submit a new job with the intended targets", target.pane)
			}
			verifiedPanes[target.pane] = true
		}
		return nil
	}
	// The server resolved both panes when the job was submitted, so the runner
	// can use one of them without the other.
	options.jobPinnedPanes = job.Spec.DraftIdentity != "" && job.Spec.ReadyIdentity != ""
	// A queued or merged PR needs no pane, so a confirmed retry accepts the
	// merge even after the pane or tmux server went away. The runner checks
	// the targets before it uses a pane or starts an agent.
	options.verifyJobTargets = verifyTargets
	if progress.Item != 0 && job.Resume != "" {
		// --observe restores only Draft tasks. Once the item reached Ready, a
		// Ready agent may still be working or may have left reports that the
		// runner would not read, so the user checks it and retries. Taking
		// over a delivered Ready task is follow-up issue #89.
		switch prPhase(progress.Phase) {
		case prReady, prQueued, prMerged:
			if job.Resume == "observe" {
				return fmt.Errorf("item %d reached the %s phase before the job stopped, and an observe resume restores only Draft tasks; check the Ready agent, then use jobs resume --confirmed --retry to continue from the GitHub state", progress.Item, progress.Phase)
			}
		}
		options.Observe = job.Resume == "observe"
		options.jobObserving = options.Observe
	}
	return executeLoop(ctx, out, options, job.Spec.Numbers[progress.Index:], job.Spec.Kind == "issue-loop", job.Spec.IssueAgent)
}

func recordLoopPane(ctx context.Context, ex tmux.Executor, options prLoopOptions, pane string) error {
	p := options.jobProgress
	if p == nil || p.Pane == pane {
		return nil
	}
	identity, err := readLoopPaneIdentity(ctx, ex, pane)
	if err != nil {
		return err
	}
	p.Pane, p.Identity = pane, identity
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
			"resume": "Resume a stopped or interrupted job", "release": "Release the queue after checking retained work",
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
			item = fmt.Sprintf("#%d (%d/%d)", p.Item, p.Index+1, len(j.Numbers))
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
			fmt.Fprint(out, "\n[r] refresh  [show|logs|pane|stop ID]  [resume|release ID confirmed]  [q] quit\n> ")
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
				err = runLoopJobAction(ctx, out, dir, loopRequest{Action: fields[0], ID: fields[1], Confirm: len(fields) == 3}, false)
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
