package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/llmore/tmux-ai/internal/agentsession"
	"github.com/spf13/cobra"
)

const loopRunOption = "@tmux_ai_run_socket"

func loopRunCommand(run *agentsession.RunCommand, extra []string) (string, error) {
	self, err := agentSessionRecorder()
	if err != nil {
		return "", err
	}
	helper := " loop-run-agent"
	switch filepath.Base(run.Executable) {
	case "codex":
		if run.AppServer {
			helper += " --codex-app-server"
		} else {
			helper += " --codex"
		}
	case "agy":
		helper += " --agy"
	default:
		if len(extra) == 0 {
			extra, err = agentsession.RunSessionArgs(filepath.Base(run.Executable))
			if err != nil {
				return "", err
			}
		}
	}
	if run.StreamPi {
		helper += " --pi-stream"
		extra = append([]string{"--mode", "json"}, extra...)
	}
	command := "exec " + shellQuote(self) + helper + " -- " + shellQuote(os.TempDir())
	// Put managed session flags before the prompt, including for legacy
	// commands that implicitly take the prompt as their last argument.
	argv := slices.Clone(run.Argv)
	index := slices.Index(argv, agentsession.PromptPlaceholder)
	if index < 0 {
		index = len(argv)
	}
	for _, arg := range slices.Insert(argv, index, extra...) {
		command += " " + shellQuote(arg)
	}
	return command, nil
}

func init() {
	var agy, piStream, codex, appServer bool
	command := &cobra.Command{
		Use:         "loop-run-agent",
		Annotations: map[string]string{noLLMAnnotation: "true"},
		Hidden:      true,
		Args:        cobra.MinimumNArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGHUP, syscall.SIGTERM)
			defer cancel()
			dir, err := os.MkdirTemp(args[0], "tmux-ai-run-")
			if err != nil {
				return err
			}
			defer os.Remove(dir)
			path := filepath.Join(dir, "run")
			listener, err := net.Listen("unix", path)
			if err != nil {
				return err
			}
			defer listener.Close()
			if out, err := exec.CommandContext(ctx, "tmux", "set-option", "-p", "-t", os.Getenv("TMUX_PANE"), loopRunOption, path).CombinedOutput(); err != nil {
				return fmt.Errorf("register run pane: %w: %s", err, out)
			}
			return serveLoopRuns(ctx, listener, args[1:], agy, piStream, codex, appServer)
		},
	}
	command.Flags().BoolVar(&appServer, "codex-app-server", false, "Stream Codex App Server turns over stdio")
	command.Flags().BoolVar(&codex, "codex", false, "Resume Codex using its thread ID")
	command.Flags().BoolVar(&piStream, "pi-stream", false, "Render Pi and OMP JSON events")
	command.Flags().BoolVar(&agy, "agy", false, "Resume AGY using the previous print result")
	rootCmd.AddCommand(command)
}

type loopRunRequest struct {
	PID      int
	Prompt   string
	TaskFile string
	Stop     bool
	Cancel   bool
}

type loopRunStatus struct {
	Busy    bool
	Failure string
}

// Keep the pane PID stable for Draft receipts and --observe. Only the helper
// owns the socket and the child. No terminal output is interpreted as control.
func serveLoopRuns(ctx context.Context, listener net.Listener, args []string, agy, piStream, codex, appServer bool) error {
	promptIndex := slices.Index(args, agentsession.PromptPlaceholder)
	if promptIndex < 0 {
		promptIndex = len(args)
		args = append(args, agentsession.PromptPlaceholder)
	}
	if agy && promptIndex < 2 {
		return fmt.Errorf("invalid AGY print command")
	}
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(ctx, func() { listener.Close() })
	defer stop()
	// loopRunCommand puts the managed Pi/OMP session flags immediately
	// before the prompt, even with a wrapper or an explicit output mode.
	piSession := promptIndex >= 2 && args[promptIndex-2] == "--session-id"
	var taskFile, sessionDir string
	if piSession && promptIndex >= 4 && args[promptIndex-4] == "--session-dir" {
		sessionDir = args[promptIndex-3]
	}

	// Only one turn runs at a time. Receiving from done synchronizes the
	// conversation ID before the next command is built.
	var conversation string
	var done chan error
	defer func() {
		cancel()
		if done != nil {
			<-done
		}
	}()
	var status loopRunStatus
	fmt.Println("Waiting for a loop task.")
	for {
		conn, err := listener.Accept()
		if err != nil {
			return err
		}
		conn.SetDeadline(time.Now().Add(3 * time.Second))
		var req loopRunRequest
		if err := json.NewDecoder(conn).Decode(&req); err != nil {
			conn.Close()
			continue
		}
		select {
		case err := <-done:
			done = nil
			status = loopRunStatus{}
			if err != nil {
				status.Failure = err.Error()
			}
		default:
		}
		reply := status
		quit := false
		switch {
		case req.PID != os.Getpid():
			reply.Failure = "run pane process changed"
		case req.Cancel:
			// Stop accepting work before acknowledging cancellation.
			listener.Close()
			cancel()
			if done != nil {
				<-done
				done = nil
			}
			reply = loopRunStatus{}
			quit = true
		case req.Stop && !status.Busy:
			reply = loopRunStatus{}
			quit = true
		case req.Prompt != "" && status.Busy:
			reply.Failure = "agent already running"
		case req.Prompt != "" && status.Failure == "":
			// Reuse the launch ID for the first task. A new task must not
			// inherit obsolete handoff paths from a compacted conversation.
			if piSession && req.TaskFile != "" {
				if taskFile != "" && req.TaskFile != taskFile {
					id, err := agentsession.NextPiSession(sessionDir)
					if err != nil {
						reply.Failure = fmt.Sprintf("prepare task session: %v", err)
						break
					}
					args[promptIndex-1] = id
				}
				taskFile = req.TaskFile
			}
			// A resumed conversation may remember several obsolete task paths.
			// Bind the published path to this child only, even across compaction.
			if req.TaskFile != "" {
				req.Prompt += ` Before reporting results or a missing task directory, re-read this task with cat "$TMUX_AI_TASK_FILE" in this turn's shell (if unset, use the file named above). Use its handoff paths, never paths from earlier turns or summaries.`
			}
			argv := slices.Clone(args)
			argv[promptIndex] = req.Prompt
			if appServer {
				argv = slices.Delete(argv, promptIndex, promptIndex+1)
				argv = append(argv, "--listen", "stdio://")
			} else if codex {
				// Keep exec options before resume, which accepts fewer flags.
				argv = slices.Delete(argv, promptIndex, promptIndex+1)
				if !slices.Contains(argv, "--json") {
					argv = append(argv, "--json")
				}
				if conversation != "" {
					argv = append(argv, "resume", conversation)
				}
				argv = append(argv, "-")
			} else if agy {
				// AGY consumes the very next argument after -p as its prompt.
				flags := []string{"--output-format", "stream-json"}
				if conversation != "" {
					flags = append(flags, "--conversation", conversation)
				}
				argv = slices.Insert(argv, promptIndex-1, flags...)
			}
			turnCtx, cancelTurn := context.WithCancel(ctx)
			command := exec.CommandContext(turnCtx, argv[0], argv[1:]...)
			if req.TaskFile != "" {
				command.Env = append(command.Environ(), "TMUX_AI_TASK_FILE="+req.TaskFile)
			}
			command.Stderr = os.Stderr
			setPRReviewCommandCancellation(command)
			done = make(chan error, 1)
			status.Busy = true
			reply = status
			go func(result chan error) {
				defer cancelTurn()
				var err error
				if appServer {
					conversation, err = runCodexApp(cancelTurn, command, conversation, req.Prompt, os.Stdout)
				} else if codex {
					command.Stdin = strings.NewReader(req.Prompt)
					conversation, err = runCodexTurn(command, conversation, os.Stdout)
				} else if agy {
					conversation, err = runAGYTurn(command, conversation, os.Stdout)
				} else if piStream {
					err = runPiTurn(command, os.Stdout)
				} else {
					command.Stdout = os.Stdout
					err = command.Run()
				}
				if err != nil {
					fmt.Println("Loop task failed:", err)
				} else {
					fmt.Println("Loop task exited successfully.")
				}
				result <- err
			}(done)
		}
		_ = json.NewEncoder(conn).Encode(reply)
		conn.Close()
		if quit {
			return nil
		}
	}
}

// A failed submission may already have reached the helper. Never fall back
// to pasting a second copy or automatically retry it.
func (s paneState) runRequest(ctx context.Context, req loopRunRequest) (bool, error) {
	if !s.HasPID || s.Dead {
		return false, errors.New("run pane is no longer live")
	}
	req.PID = s.PID
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", s.runSocket)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	conn.SetDeadline(deadline)
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return false, err
	}
	var status loopRunStatus
	if err := json.NewDecoder(conn).Decode(&status); err != nil {
		return false, err
	}
	if status.Failure != "" {
		return false, fmt.Errorf("non-interactive agent: %s", status.Failure)
	}
	return status.Busy, nil
}

// Wait on the originally launched helper even if the pane was respawned.
// A verdict can be written before the process reports a failure.
func (a *managedPRAgents) waitRunExit(ctx context.Context, pane string) error {
	state, ok := a.runPanes[pane]
	if !ok {
		return nil
	}
	return a.waitRunStatus(ctx, pane, state.PID, state.runRequest)
}

func (a *managedPRAgents) waitRunStatus(ctx context.Context, pane string, pid int, request func(context.Context, loopRunRequest) (bool, error)) error {
	w := a.newAgentWait(pane)
	if a.options.PhaseTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, a.options.PhaseTimeout)
		defer cancel()
	}
	for {
		busy, err := request(ctx, loopRunRequest{})
		if err != nil {
			if ctx.Err() == nil {
				w.report(a.out, pane, "successful exit unconfirmed, inspect pane")
			}
			return fmt.Errorf("wait for run agent in pane %s: %w", pane, err)
		}
		if !busy {
			return nil
		}
		// Only the pinned helper determines completion. Sample tmux for
		// diagnostics at summary time, never on every helper poll.
		if a.out != nil && time.Since(w.reported) >= time.Minute {
			reason := "non-interactive task still running, waiting for exit"
			if !w.reported.IsZero() {
				probe, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
				current := readPaneStateContext(probe, a.executor, pane)
				cancel()
				w.changed = time.Time{}
				switch {
				case !current.HasPID || current.Dead:
					reason += ", pane status unknown"
				case current.PID != pid:
					reason += ", pane replaced, inspect original agent"
				case current.HasLastOutputTime:
					w.changed = current.LastOutputTime
				}
			}
			w.report(a.out, pane, reason)
		}
		if err := waitPRPoll(ctx, min(a.options.PollInterval, 250*time.Millisecond)); err != nil {
			return err
		}
	}
}

// Cancel only helpers this runner launched, using the socket and PID pinned
// at startup. Never kill a pane that may have been replaced in the meantime.
func (a *managedPRAgents) cancelTimedOutRuns(ctx context.Context, cause error) {
	// During a graceful stop an expired phase still ends the wait. Leave
	// the agent and its lease available for inspection unless forced.
	if ctx.Err() == nil && stopRequested(ctx) {
		return
	}
	if cause == nil || ctx.Err() == nil && !errors.Is(cause, context.DeadlineExceeded) {
		return
	}
	for pane, state := range a.runPanes {
		if _, err := state.runRequest(context.WithoutCancel(ctx), loopRunRequest{Cancel: true}); err != nil {
			fmt.Fprintf(a.out, "Could not confirm cancellation of agent in pane %s: %v\n", pane, err)
		}
	}
}
