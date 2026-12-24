package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/llmore/tmux-ai/internal/agentsession"
	"github.com/llmore/tmux-ai/internal/tmux"
	"github.com/spf13/cobra"
)

// agentSessionArchiveTimeout bounds stopping an agent and archiving its
// sessions, so a stalled agent CLI cannot hold the runner.
var agentSessionArchiveTimeout = 2 * time.Minute

// agentSessionExitTimeout bounds the wait for an agent to exit after the
// runner types its exit command.
var agentSessionExitTimeout = 30 * time.Second

// agentSessionPaneOption marks a pane with the launch that owns it, so a
// retry only closes the pane it was given.
const agentSessionPaneOption = "@tmux-ai-launch"

// agentSessionRecorder locates the tmux-ai executable that launched agents
// run to record session events. Tests point it at a built binary.
var agentSessionRecorder = os.Executable

// prepareAgentSession records a launch and returns the options that bind the
// agent to it. Agents without an adapter are recorded with the reason.
func prepareAgentSession(ctx context.Context, program, workdir string, owned bool, task string) (*agentsession.Record, []string, error) {
	return prepareLaunchSession(ctx, program, workdir, owned, task, nil)
}

func prepareLaunchSession(ctx context.Context, program, workdir string, owned bool, task string, run *agentsession.RunCommand) (*agentsession.Record, []string, error) {
	if workdir == "" {
		var err error
		if workdir, err = os.Getwd(); err != nil {
			return nil, nil, err
		}
	}
	rec, err := agentsession.Create(program, workdir, task)
	if err != nil {
		return nil, nil, err
	}
	rec.OwnedCheckout = owned
	var adapter agentsession.Adapter
	var executable, reason string
	if run != nil {
		executable = run.Executable
		adapter = agentsession.Lookup(filepath.Base(executable))
		if adapter == nil {
			reason = fmt.Sprintf("no session adapter for %q", filepath.Base(executable))
		}
	} else {
		adapter, executable, reason = agentsession.Detect(program)
	}
	if adapter == nil {
		rec.Unsupported = reason
		return rec, nil, rec.Save()
	}
	self, err := agentSessionRecorder()
	if err != nil {
		return nil, nil, fmt.Errorf("locate tmux-ai for the session recorder: %w", err)
	}
	recorder := []string{self, "agent-sessions", "record", rec.BindingPath()}
	args, err := agentsession.Prepare(ctx, rec, adapter, executable, recorder)
	if err != nil {
		return nil, nil, err
	}
	return rec, args, nil
}

func (a *managedPRAgents) bindAgentSession(ctx context.Context, rec *agentsession.Record, session, pane string) error {
	rec.TmuxSession, rec.Pane = session, pane
	// The socket and start time name the tmux server instance, so a retry can
	// tell a closed pane from one it cannot see, and a pane ID that a later
	// server reused from the launch's own pane.
	// Without it no retry could prove the pane closed, so the launch fails.
	server, err := paneServer(ctx, a.executor, pane)
	if err != nil {
		return fmt.Errorf("identify the tmux server of pane %s: %w", pane, err)
	}
	rec.TmuxSocket, rec.TmuxStarted = server.socket, server.started
	if err := rec.Save(); err != nil {
		return fmt.Errorf("save session record for pane %s: %w", pane, err)
	}
	if _, err := a.executor.ExecContext(ctx, "set-option", "-p", "-t", pane, agentSessionPaneOption, rec.ID); err != nil {
		return fmt.Errorf("mark pane %s with its launch: %w", pane, err)
	}
	if a.launches == nil {
		a.launches = make(map[string]*agentsession.Record)
	}
	a.launches[pane] = rec
	return nil
}

// adoptAgentSession reattaches the launch record of a pane that a restarted
// runner resumes, so that the pane is archived when its task finishes.
func (a *managedPRAgents) adoptAgentSession(ctx context.Context, pane string) {
	id, err := a.executor.ExecContext(ctx, "display-message", "-p", "-t", pane, "#{"+agentSessionPaneOption+"}")
	if err != nil || strings.TrimSpace(id) == "" {
		return
	}
	rec, err := agentsession.Load(strings.TrimSpace(id))
	if err != nil || rec.Pane != pane {
		return
	}
	rec.RunnerPID = os.Getpid()
	if a.sessionName != "" {
		rec.TmuxSession = a.sessionName
	}
	if err := rec.Save(); err != nil {
		fmt.Fprintf(a.out, "Could not update launch record %s: %v\n", rec.ID, err)
	}
	if a.launches == nil {
		a.launches = make(map[string]*agentsession.Record)
	}
	a.launches[pane] = rec
}

// archiveAgentSession archives the sessions of a finished pane and reports
// the result. It returns false when the pane must be kept for a retry.
func (a *managedPRAgents) archiveAgentSession(ctx context.Context, pane string) bool {
	rec := a.launches[pane]
	if rec == nil {
		a.keepUnrecordedPane(pane)
		fmt.Fprintf(a.out, "Session archive skipped for pane %s: no launch record; kept the pane and its checkout.\n", pane)
		return false
	}
	if agentsession.Lookup(rec.Agent) == nil {
		// Archiving is an extra for supported agents. Without an adapter the
		// pane closes as it did before session archiving existed.
		reason := rec.Unsupported
		if reason == "" {
			reason = fmt.Sprintf("no session adapter for %q", rec.Agent)
		}
		fmt.Fprintf(a.out, "Session archive skipped for %s: %s; closing the pane.\n", rec.Label(), reason)
		return true
	}
	if err := archiveLaunch(ctx, a.executor, rec, pane); err != nil {
		a.pendingArchives = append(a.pendingArchives, rec.ID)
		fmt.Fprintf(a.out, "Session archive failed for %s: %v\n", rec.Label(), err)
		fmt.Fprintf(a.out, "  Kept pane %s and checkout %s. The task result is unaffected.\n", pane, rec.WorkDir)
		fmt.Fprintf(a.out, "  Retry: tmux-ai agent-sessions archive %s\n", rec.ID)
		return false
	}
	reportArchivedSessions(a.out, rec)
	return true
}

// keepUnrecordedPane keeps the checkout of a pane that has no launch record.
// Only this runner knows the pane, so the runner keeps the checkout.
func (a *managedPRAgents) keepUnrecordedPane(pane string) {
	a.unrecordedPanes = append(a.unrecordedPanes, pane)
}

// adoptCheckout takes over the checkout of a task that an earlier runner
// started. This runner cannot know every pane the earlier one kept, so it
// never removes an adopted checkout.
func (a *managedPRAgents) adoptCheckout(checkout string, owned bool, pr, sequence int) {
	a.checkout, a.ownedCheckout, a.checkedOutPR, a.checkoutSequence = checkout, owned, pr, sequence
	a.adoptedCheckout = owned
}

// checkoutPanesFormat lists each pane with its current directory.
const checkoutPanesFormat = "#{pane_id}\t#{pane_current_path}"

// panesInCheckout returns the tmux panes whose current directory is inside
// dir. It does not depend on any saved state, so it also covers a pane that
// an earlier runner kept without a launch record and could not record. When
// tmux cannot answer it returns an error, so that the checkout is kept.
func panesInCheckout(ctx context.Context, ex tmux.Executor, dir string) ([]string, error) {
	if ex == nil {
		return nil, errors.New("cannot list tmux panes")
	}
	out, err := ex.ExecContext(ctx, "list-panes", "-a", "-F", checkoutPanesFormat)
	if err != nil {
		// Without a tmux server there is no pane to work in the checkout.
		// Any other failure, such as a socket tmux may not open, could hide one.
		if isTmuxServerAbsent(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("cannot list tmux panes: %w", err)
	}
	dirs := []string{filepath.Clean(dir)}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil && resolved != dirs[0] {
		dirs = append(dirs, resolved)
	}
	var panes []string
	for _, line := range strings.Split(strings.TrimRight(out, "\r\n"), "\n") {
		if line == "" {
			continue
		}
		pane, path, ok := strings.Cut(strings.TrimSuffix(line, "\r"), "\t")
		if !ok || pane == "" {
			return nil, fmt.Errorf("unexpected tmux pane list %q", line)
		}
		for _, d := range dirs {
			if path == d || strings.HasPrefix(path, d+string(filepath.Separator)) {
				panes = append(panes, pane)
				break
			}
		}
	}
	return panes, nil
}

func isTmuxServerAbsent(err error) bool {
	text := err.Error()
	return strings.Contains(text, "no server running on") ||
		strings.Contains(text, "error connecting to") && (strings.Contains(text, "No such file or directory") || strings.Contains(text, "Connection refused"))
}

// paneServer identifies the tmux server instance of a pane.
func paneServer(ctx context.Context, ex tmux.Executor, pane string) (tmuxServer, error) {
	out, err := ex.ExecContext(ctx, "display-message", "-p", "-t", pane, tmuxServerFormat)
	if err != nil {
		return tmuxServer{}, err
	}
	socket, started, _ := strings.Cut(strings.TrimSpace(out), "\t")
	if socket == "" || started == "" {
		// tmux answers for a closed pane with empty fields.
		return tmuxServer{}, fmt.Errorf("tmux did not report the server of pane %s", pane)
	}
	return tmuxServer{socket: socket, started: started}, nil
}

func reportArchivedSessions(out io.Writer, rec *agentsession.Record) {
	titled := false
	for _, s := range rec.Sessions {
		if s.Archive == nil {
			continue
		}
		if !titled {
			fmt.Fprintf(out, "Archived %s\n", rec.Label())
			titled = true
		}
		fmt.Fprintf(out, "  Session: %s (%s)\n  Location: %s\n", s.ID, s.Archive.Kind, s.Archive.Location)
	}
	fmt.Fprintf(out, "  View: tmux-ai agent-sessions show %s --last-turn\n", rec.ID)
	if len(rec.Sessions) > 1 {
		fmt.Fprintf(out, "  Resume: tmux-ai agent-sessions resume %s --session SESSION_ID\n", rec.ID)
	} else {
		fmt.Fprintf(out, "  Resume: tmux-ai agent-sessions resume %s\n", rec.ID)
	}
}

// archiveLaunch ends the agent in pane, when there is one, then archives the
// sessions bound to its launch. Failures are saved in the record.
func archiveLaunch(ctx context.Context, ex tmux.Executor, rec *agentsession.Record, pane string) error {
	ctx, cancel := context.WithTimeout(ctx, agentSessionArchiveTimeout)
	defer cancel()
	adapter := agentsession.Lookup(rec.Agent)
	if adapter == nil {
		reason := rec.Unsupported
		if reason == "" {
			reason = fmt.Sprintf("no session adapter for %q", rec.Agent)
		}
		err := errors.New(reason)
		return errors.Join(err, rec.Fail(err))
	}
	if rec.Status == agentsession.StatusArchived {
		return nil
	}
	if pane != "" {
		if err := stopManagedAgent(ctx, ex, pane, recordServer(rec), adapter.ExitCommand(), rec); err != nil {
			return errors.Join(err, rec.Fail(err))
		}
	}
	if err := agentsession.ArchiveAll(ctx, rec); err != nil {
		if ctx.Err() != nil {
			err = fmt.Errorf("%w (timed out after %s)", err, agentSessionArchiveTimeout)
		}
		return errors.Join(err, rec.Fail(err))
	}
	return nil
}

func (a *managedPRAgents) markCodexDispatch(pane string) error {
	rec := a.launches[pane]
	if !a.options.ArchiveSessions || rec == nil || rec.Agent != "codex" {
		return nil
	}
	rec.DispatchedAt = time.Now().UTC()
	return rec.Save()
}

var archivePromptStable = time.Second

// waitArchivePrompt retries redraws before typing anything. After the first
// keystroke the caller only verifies exit and never replays the command.
func waitArchivePrompt(ctx context.Context, ex tmux.Executor, pane string, state paneState, rec *agentsession.Record) (bool, error) {
	var since time.Time
	var previous string
	for {
		if state.Known && agentPaneStopped(state) {
			return true, nil
		}
		reason := "not at its input prompt"
		ready := false
		if state.Known && !state.InMode && state.Command != "" && state.runSocket == "" {
			screen, err := ex.CaptureScreenCleanContext(ctx, pane)
			if err != nil {
				reason = err.Error()
			} else if managedPRStartupReady(screen) {
				ready = true
				if rec != nil && rec.Agent == "codex" {
					ready, err = agentsession.CodexTurnComplete(rec)
					reason = "waiting for Codex main turn completion notification"
					if err != nil {
						reason = err.Error()
					}
				}
				if ready {
					reason = "waiting for a stable input prompt"
					if since.IsZero() || previous != screen {
						since = time.Now()
						previous = screen
					} else if time.Since(since) >= archivePromptStable {
						return false, nil
					}
				}
			}
		}
		if !ready {
			since = time.Time{}
		}
		if err := waitPRPoll(ctx, 200*time.Millisecond); err != nil {
			return false, fmt.Errorf("agent in pane %s: %s: %w", pane, reason, err)
		}
		state = readPaneStateContext(ctx, ex, pane)
	}
}

// stopManagedAgent ends an idle agent so that it stops writing its session.
// The pane stays open because managed panes remain on exit. It returns only
// on positive evidence that the agent is gone: tmux shows the pane dead or
// back at a shell, or shows that the pane or its server no longer exists.
// server names the pane's tmux server; its zero value accepts the server
// tmux reaches.
func stopManagedAgent(ctx context.Context, ex tmux.Executor, pane string, server tmuxServer, exit string, rec *agentsession.Record) error {
	state := readPaneStateContext(ctx, ex, pane)
	if state.Known && agentPaneStopped(state) {
		return nil
	}
	if !state.Known || state.Command == "" {
		gone, err := paneGone(ctx, ex, pane, server)
		if err != nil {
			return fmt.Errorf("cannot read pane %s: %w", pane, err)
		}
		if gone {
			return nil
		}
		return fmt.Errorf("cannot read the state of pane %s", pane)
	}
	if state.runSocket != "" {
		busy, err := state.runRequest(ctx, loopRunRequest{Stop: true})
		if err != nil {
			return err
		}
		if busy {
			return fmt.Errorf("run agent in pane %s is still working", pane)
		}
	} else {
		stopped, err := waitArchivePrompt(ctx, ex, pane, state, rec)
		if err != nil || stopped {
			return err
		}
		if _, err := ex.ExecContext(ctx, "send-keys", "-t", pane, "-l", exit); err != nil {
			return fmt.Errorf("type %s in pane %s: %w", exit, pane, err)
		}
		// Slash-command menus need a moment to match the typed command.
		if err := waitPRPoll(ctx, 500*time.Millisecond); err != nil {
			return err
		}
		if _, err := ex.ExecContext(ctx, "send-keys", "-t", pane, "Enter"); err != nil {
			return fmt.Errorf("submit %s in pane %s: %w", exit, pane, err)
		}
	}
	wait, cancel := context.WithTimeout(ctx, agentSessionExitTimeout)
	defer cancel()
	var unknown error
	for {
		state := readPaneStateContext(wait, ex, pane)
		if wait.Err() == nil {
			if state.Known && agentPaneStopped(state) {
				return nil
			}
			if !state.Known || state.Command == "" {
				// The pane may have closed, or tmux may have failed to answer:
				// only a pane list that lacks the pane shows that it closed.
				gone, err := paneGone(wait, ex, pane, server)
				if err == nil && gone {
					return nil
				}
				if err == nil {
					err = fmt.Errorf("tmux lists pane %s but cannot read its state", pane)
				}
				unknown = err
			}
		}
		if err := waitPRPoll(wait, 250*time.Millisecond); err != nil {
			if unknown != nil {
				return fmt.Errorf("the agent in pane %s did not show that it exited after %s within %s: %w", pane, exit, agentSessionExitTimeout, unknown)
			}
			return fmt.Errorf("the agent in pane %s did not exit after %s within %s", pane, exit, agentSessionExitTimeout)
		}
	}
}

// paneGone reports whether the pane's tmux server no longer lists the pane.
// A state query cannot tell: tmux answers it for a closed pane with empty
// fields, and a failed query proves nothing.
func paneGone(ctx context.Context, ex tmux.Executor, pane string, server tmuxServer) (bool, error) {
	panes, gone, err := tmuxPanes(ctx, ex, server)
	if err != nil {
		return false, err
	}
	_, open := panes[pane]
	return gone || !open, nil
}

// agentPaneStopped reports positive evidence that the pane's agent exited:
// the pane is dead, or its foreground process is a shell again.
func agentPaneStopped(state paneState) bool {
	return state.Dead || isShellCommand(state.Command)
}

// launchesNeedingCheckout returns the saved launches in checkout that are
// not archived: their panes may still be open and need it. A record that
// cannot be read may be one of them, so it is an error.
func launchesNeedingCheckout(checkout string) ([]string, error) {
	records, err := agentsession.ListAll()
	if err != nil {
		return nil, err
	}
	var pending []string
	for _, rec := range records {
		// A launch without a session adapter never archives; its pane closes
		// without archiving, and panesInCheckout still finds one left open.
		if rec.Status != agentsession.StatusArchived && rec.Unsupported == "" && samePathOf(rec.WorkDir, checkout) {
			pending = append(pending, rec.ID)
		}
	}
	return pending, nil
}

// samePathOf reports whether two paths name the same directory, resolving
// symbolic links while both exist.
func samePathOf(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	return errA == nil && errB == nil && ra == rb
}

func init() {
	command := &cobra.Command{
		Use:   "agent-sessions",
		Short: "List, archive and resume native sessions of agents launched by pr-loop and issue-loop",
		Long: `List, archive and resume the native sessions of coding agents launched by pr-loop and issue-loop.

The index under ${XDG_STATE_HOME:-~/.local/state}/tmux-ai/agent-sessions keeps
identifiers and locations only. Conversations stay in the agent's native
storage, or in a native export next to the index.`,
		Args:        cobra.NoArgs,
		Annotations: map[string]string{noLLMAnnotation: "true"},
		RunE: func(cmd *cobra.Command, _ []string) error {
			return listAgentSessions(cmd.OutOrStdout())
		},
	}
	command.AddCommand(&cobra.Command{
		Use:         "list",
		Short:       "List launch records, newest first",
		Args:        cobra.NoArgs,
		Annotations: map[string]string{noLLMAnnotation: "true"},
		RunE: func(cmd *cobra.Command, _ []string) error {
			return listAgentSessions(cmd.OutOrStdout())
		},
	})
	var lastTurn bool
	show := &cobra.Command{
		Use:         "show LAUNCH",
		Short:       "Show a launch's sessions, archive locations and resume commands",
		Args:        cobra.ExactArgs(1),
		Annotations: map[string]string{noLLMAnnotation: "true"},
		RunE: func(cmd *cobra.Command, args []string) error {
			return showAgentSession(cmd.OutOrStdout(), args[0], lastTurn)
		},
	}
	show.Flags().BoolVar(&lastTurn, "last-turn", false, "Also print the last prompt and reply of each archived session")
	command.AddCommand(show)
	var paneClosed bool
	archive := &cobra.Command{
		Use:   "archive LAUNCH",
		Short: "Retry the archive of a launch, then close its kept pane",
		Long: `Retry the archive of a launch whose archive failed. Sessions archived by an
earlier attempt are reused. After a successful archive the kept pane is closed
when it still belongs to the launch. A kept managed checkout is never removed
here; the command prints how to remove it with agent-sessions checkouts.`,
		Args:        cobra.ExactArgs(1),
		Annotations: map[string]string{noLLMAnnotation: "true"},
		RunE: func(cmd *cobra.Command, args []string) error {
			return retryAgentSessionArchive(cmd.Context(), tmux.NewExecutor(), cmd.OutOrStdout(), args[0], paneClosed)
		},
	}
	archive.Flags().BoolVar(&paneClosed, "pane-closed", false, "Confirm that the agent's pane is closed, for a launch that did not record its pane")
	command.AddCommand(archive)
	command.AddCommand(newCheckoutsCommand())
	var resumeDir, resumeSession string
	resume := &cobra.Command{
		Use:         "resume LAUNCH",
		Short:       "Reopen an archived session with the agent that made it",
		Args:        cobra.ExactArgs(1),
		Annotations: map[string]string{noLLMAnnotation: "true"},
		RunE: func(cmd *cobra.Command, args []string) error {
			return resumeAgentSession(cmd.Context(), args[0], resumeSession, resumeDir)
		},
	}
	resume.Flags().StringVar(&resumeDir, "cd", "", "Directory to resume in (default: the original directory while it exists, else the current directory)")
	resume.Flags().StringVar(&resumeSession, "session", "", "Native session ID when the launch has more than one")
	command.AddCommand(resume)
	command.AddCommand(&cobra.Command{
		Use:    "record BINDING-FILE [PAYLOAD]",
		Short:  "Record a session hook or notifier payload (used by launched agents)",
		Args:   cobra.RangeArgs(1, 2),
		Hidden: true,
		Annotations: map[string]string{
			noLLMAnnotation: "true",
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			var payload []byte
			if len(args) == 2 {
				payload = []byte(args[1])
			} else {
				var err error
				payload, err = io.ReadAll(io.LimitReader(cmd.InOrStdin(), 1<<20+1))
				if err != nil {
					return err
				}
			}
			return agentsession.RecordEvent(args[0], payload)
		},
	})
	rootCmd.AddCommand(command)
}

func runnerAlive(rec *agentsession.Record) bool {
	if rec.RunnerPID <= 0 {
		return false
	}
	// An unverifiable PID counts as alive so its checkout is never removed.
	return !errors.Is(probeLoopRunner(rec.RunnerPID), os.ErrProcessDone)
}

func agentSessionState(rec *agentsession.Record) string {
	if rec.Status == agentsession.StatusRunning && !runnerAlive(rec) {
		return "interrupted"
	}
	return string(rec.Status)
}

func listAgentSessions(out io.Writer) error {
	records, err := agentsession.List()
	if err != nil {
		return err
	}
	if len(records) == 0 {
		fmt.Fprintln(out, "No agent session records.")
		return nil
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "LAUNCH\tAGENT\tSTATUS\tSESSIONS\tTASK")
	for _, rec := range records {
		agent := rec.Agent
		if agent == "" {
			agent = "-"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s\n", rec.ID, agent, agentSessionState(rec), len(rec.Sessions), rec.Task)
	}
	return w.Flush()
}

func showAgentSession(out io.Writer, id string, lastTurn bool) error {
	rec, err := agentsession.Load(id)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Launch:   %s\nTask:     %s\nStatus:   %s\n", rec.ID, rec.Task, agentSessionState(rec))
	agent := rec.Agent
	if rec.AgentVersion != "" {
		agent += " (" + rec.AgentVersion + ")"
	}
	if rec.Agent == "" {
		agent = "unsupported: " + rec.Unsupported
	}
	fmt.Fprintf(out, "Agent:    %s\nCommand:  %s\nWorkdir:  %s\n", agent, rec.Program, rec.WorkDir)
	if rec.Pane != "" {
		fmt.Fprintf(out, "Pane:     %s in %s\n", rec.Pane, rec.TmuxSession)
	}
	fmt.Fprintf(out, "Started:  %s\n", rec.StartedAt.Local().Format(time.RFC3339))
	if rec.Error != "" {
		fmt.Fprintf(out, "Error:    %s\n", rec.Error)
		fmt.Fprintf(out, "Retry:    tmux-ai agent-sessions archive %s\n", rec.ID)
	}
	adapter := agentsession.Lookup(rec.Agent)
	cwd, _ := os.Getwd()
	dir := agentsession.ResumeDir(rec, cwd)
	for _, s := range rec.Sessions {
		fmt.Fprintf(out, "\nSession %s\n", s.ID)
		if s.Archive == nil {
			fmt.Fprintf(out, "  Not archived yet: %s\n", s.Source)
			continue
		}
		fmt.Fprintf(out, "  %s: %s\n", s.Archive.Kind, s.Archive.Location)
		if adapter != nil {
			fmt.Fprintf(out, "  Resume from %s:\n", dir)
			for _, argv := range adapter.Resume(rec, s, dir) {
				fmt.Fprintf(out, "    %s\n", shellJoin(argv))
			}
		}
		if lastTurn {
			turn, err := agentsession.LastTurn(rec.Agent, s.Archive.Location)
			if err != nil {
				fmt.Fprintf(out, "  Last turn unavailable: %v\n", err)
				continue
			}
			fmt.Fprintf(out, "  Last prompt:\n%s\n  Last reply:\n%s\n", indentText(turn.User), indentText(turn.Assistant))
		}
	}
	return nil
}

func indentText(text string) string {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	for i, line := range lines {
		lines[i] = "    " + line
	}
	return strings.Join(lines, "\n")
}

func shellJoin(argv []string) string {
	parts := make([]string, len(argv))
	for i, arg := range argv {
		if arg != "" && strings.Trim(arg, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_./:=@%+,") == "" {
			parts[i] = arg
		} else {
			parts[i] = shellQuote(arg)
		}
	}
	return strings.Join(parts, " ")
}

// launchPane returns the recorded pane while it is still open, or "" once
// tmux shows that the pane or its server instance is gone. When tmux cannot
// tell, or the open pane is no longer marked with the launch, it returns an
// error: archiving then could copy a session its agent is still writing.
func launchPane(ctx context.Context, ex tmux.Executor, rec *agentsession.Record) (string, error) {
	if rec.Pane == "" {
		return "", nil
	}
	if rec.TmuxSocket == "" || rec.TmuxStarted == "" {
		return "", fmt.Errorf("launch %s does not record the tmux server of pane %s, so a closed pane cannot be told from one on another server; close the pane, then retry", rec.ID, rec.Pane)
	}
	panes, gone, err := tmuxPanes(ctx, ex, recordServer(rec))
	if err != nil {
		return "", fmt.Errorf("cannot check whether pane %s of launch %s is still open: %w", rec.Pane, rec.ID, err)
	}
	owner, open := panes[rec.Pane]
	switch {
	case gone || !open:
		return "", nil
	case owner == rec.ID:
		return rec.Pane, nil
	case owner == "":
		return "", fmt.Errorf("pane %s of launch %s is still open but no longer marked with the launch, so its agent may still be running; close the pane, then retry", rec.Pane, rec.ID)
	default:
		return "", fmt.Errorf("pane %s of launch %s is still open but marked with launch %s, so its agent may still be running; close the pane, then retry", rec.Pane, rec.ID, owner)
	}
}

// tmuxServer names one tmux server instance. A server started again on the
// same socket can reuse pane IDs, so the start time tells instances apart.
type tmuxServer struct {
	socket, started string
}

func recordServer(rec *agentsession.Record) tmuxServer {
	return tmuxServer{socket: rec.TmuxSocket, started: rec.TmuxStarted}
}

// tmuxServerFormat names the server instance of a pane.
const tmuxServerFormat = "#{socket_path}\t#{start_time}"

// launchPanesFormat lists each pane with its server instance and owning launch.
const launchPanesFormat = tmuxServerFormat + "\t#{pane_id}\t#{" + agentSessionPaneOption + "}"

// tmuxPanes lists the panes of a tmux server instance, each with the launch
// that owns it, or reports that the instance has exited. It returns an error
// when tmux cannot tell, or when it reaches another server. Empty fields of
// server accept the server that tmux reaches.
func tmuxPanes(ctx context.Context, ex tmux.Executor, server tmuxServer) (map[string]string, bool, error) {
	out, err := ex.ExecContext(ctx, "list-panes", "-a", "-F", launchPanesFormat)
	if err != nil {
		if tmuxServerGone(server.socket) {
			return nil, true, nil
		}
		return nil, false, err
	}
	panes := map[string]string{}
	var current tmuxServer
	// A pane without the option ends its line with a tab, so trim only newlines.
	for _, line := range strings.Split(strings.TrimRight(out, "\r\n"), "\n") {
		fields := strings.Split(strings.TrimSuffix(line, "\r"), "\t")
		if len(fields) != 4 {
			return nil, false, fmt.Errorf("unexpected tmux pane list %q", line)
		}
		current = tmuxServer{socket: fields[0], started: fields[1]}
		panes[fields[2]] = fields[3]
	}
	if server.socket != "" && current.socket != server.socket {
		if tmuxServerGone(server.socket) {
			return nil, true, nil
		}
		return nil, false, fmt.Errorf("the pane is on tmux server %s, not %s; run the retry from that server", server.socket, current.socket)
	}
	if server.started != "" && current.started != server.started {
		// The pane's server exited; a new one now serves the same socket.
		return nil, true, nil
	}
	return panes, false, nil
}

// tmuxServerGone reports whether the tmux server at socket has exited: its
// socket is removed, or nothing listens on it anymore.
func tmuxServerGone(socket string) bool {
	if socket == "" {
		return false
	}
	if _, err := os.Stat(socket); errors.Is(err, os.ErrNotExist) {
		return true
	}
	err := dialTmuxSocket(socket)
	return err != nil && errors.Is(err, syscall.ECONNREFUSED)
}

// dialTmuxSocket connects to a tmux server socket. Tests replace it so that
// they run where Unix sockets cannot be created.
var dialTmuxSocket = func(socket string) error {
	conn, err := net.DialTimeout("unix", socket, time.Second)
	if err == nil {
		conn.Close()
	}
	return err
}

// retryAgentSessionArchive retries the archive of a launch. paneClosed is
// the user's word that the launch's pane is closed, for a launch that never
// recorded its pane.
func retryAgentSessionArchive(ctx context.Context, ex tmux.Executor, out io.Writer, id string, paneClosed bool) error {
	rec, err := agentsession.Load(id)
	if err != nil {
		return err
	}
	if rec.Status == agentsession.StatusRunning && runnerAlive(rec) {
		return fmt.Errorf("launch %s is still managed by runner PID %d; it archives the session when the task finishes", rec.ID, rec.RunnerPID)
	}
	// A launch can fail after tmux started its agent but before the record
	// saved the pane. Its agent may still run, so only the user can say that
	// it stopped.
	if rec.Pane == "" && rec.Status != agentsession.StatusArchived && !paneClosed {
		return fmt.Errorf("launch %s did not record its tmux pane, so its agent may still be running; close the agent's pane, then run tmux-ai agent-sessions archive %s --pane-closed", rec.ID, rec.ID)
	}
	pane, err := launchPane(ctx, ex, rec)
	if err != nil {
		return fmt.Errorf("archive %s: %w", rec.Label(), err)
	}
	reused := rec.Status == agentsession.StatusArchived
	if err := archiveLaunch(ctx, ex, rec, pane); err != nil {
		if pane != "" {
			fmt.Fprintf(out, "Kept pane %s.\n", pane)
		}
		return fmt.Errorf("archive %s: %w", rec.Label(), err)
	}
	if reused {
		fmt.Fprintf(out, "Launch %s was already archived; reusing the archive.\n", rec.ID)
	}
	reportArchivedSessions(out, rec)
	if pane != "" {
		if err := killPRPane(ctx, ex, pane); err != nil {
			return fmt.Errorf("close pane %s: %w", pane, err)
		}
		fmt.Fprintf(out, "Closed pane %s.\n", pane)
	}
	reportKeptCheckout(out, rec)
	return nil
}

// reportKeptCheckout tells how to remove a dedicated checkout that a runner
// kept for this launch. A retry runs after the runner, which cannot be sure
// what still uses the checkout, so it never removes one.
func reportKeptCheckout(out io.Writer, rec *agentsession.Record) {
	if !rec.OwnedCheckout {
		return
	}
	if _, err := os.Stat(rec.WorkDir); err != nil {
		return
	}
	fmt.Fprintf(out, "Kept managed checkout %s: archive retries do not remove checkouts.\n", rec.WorkDir)
	fmt.Fprintf(out, "  %s\n", manualCleanupHint(rec.WorkDir))
}

func resumeAgentSession(ctx context.Context, id, sessionID, dir string) error {
	rec, err := agentsession.Load(id)
	if err != nil {
		return err
	}
	adapter := agentsession.Lookup(rec.Agent)
	if adapter == nil {
		return fmt.Errorf("launch %s has no session adapter: %s", rec.ID, rec.Unsupported)
	}
	var target *agentsession.Session
	for i := range rec.Sessions {
		s := &rec.Sessions[i]
		if s.Archive == nil || sessionID != "" && s.ID != sessionID {
			continue
		}
		if target != nil {
			return fmt.Errorf("launch %s has several archived sessions; choose one with --session", rec.ID)
		}
		target = s
	}
	if target == nil {
		if sessionID != "" {
			return fmt.Errorf("launch %s has no archived session %s", rec.ID, sessionID)
		}
		return fmt.Errorf("launch %s has no archived session; run tmux-ai agent-sessions archive %s first", rec.ID, rec.ID)
	}
	if dir == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return err
		}
		dir = agentsession.ResumeDir(rec, cwd)
	}
	for _, argv := range adapter.Resume(rec, *target, dir) {
		command := exec.CommandContext(ctx, argv[0], argv[1:]...)
		command.Dir = dir
		command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
		if err := command.Run(); err != nil {
			return fmt.Errorf("%s: %w", shellJoin(argv), err)
		}
	}
	return nil
}
