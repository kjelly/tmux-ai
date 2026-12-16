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

// Only plain argv commands opt into one-shot execution. Shell programs keep
// their existing interactive semantics.
func loopRunArgs(program string) ([]string, error) {
	args := strings.Fields(program)
	if len(args) < 2 {
		return nil, nil
	}
	name := filepath.Base(args[0])
	if !(name == "opencode" && args[1] == "run" || name == "pi" && (slices.Contains(args[1:], "-p") || slices.Contains(args[1:], "--print"))) {
		return nil, nil
	}
	if strings.ContainsAny(program, "'\"\\;|&<>()`$*?[]{}#~\n") {
		return nil, fmt.Errorf("use plain arguments for %s non-interactive mode", name)
	}
	for _, arg := range args[1:] {
		key, _, _ := strings.Cut(arg, "=")
		switch key {
		case "--session", "--session-id", "--session-dir", "--no-session", "--continue", "-c", "--resume", "-r", "--fork", "--", "--worktree", "-w":
			return nil, fmt.Errorf("%s: the loop manages the session and checkout; omit %s", name, key)
		case "-s":
			if name == "opencode" {
				return nil, fmt.Errorf("the loop manages OpenCode sessions; omit -s")
			}
		}
	}
	return args, nil
}

const loopRunOption = "@tmux_ai_run_socket"

func loopRunCommand(args, extra []string) (string, error) {
	self, err := agentSessionRecorder()
	if err != nil {
		return "", err
	}
	if len(extra) == 0 {
		extra, err = agentsession.RunSessionArgs(filepath.Base(args[0]))
		if err != nil {
			return "", err
		}
	}
	command := "exec " + shellQuote(self) + " loop-run-agent -- " + shellQuote(os.TempDir())
	for _, arg := range append(args, extra...) {
		command += " " + shellQuote(arg)
	}
	return command, nil
}

func init() {
	rootCmd.AddCommand(&cobra.Command{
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
			return serveLoopRuns(ctx, listener, args[1:])
		},
	})
}

type loopRunRequest struct {
	PID    int
	Prompt string
	Stop   bool
	Cancel bool
}

type loopRunStatus struct {
	Busy    bool
	Failure string
}

// Keep the pane PID stable for Draft receipts and --observe. Only the helper
// owns the socket and the child. No terminal output is interpreted as control.
func serveLoopRuns(ctx context.Context, listener net.Listener, args []string) error {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(ctx, func() { listener.Close() })
	defer stop()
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
			command := exec.CommandContext(ctx, args[0], append(args[1:], req.Prompt)...)
			command.Stdout, command.Stderr = os.Stdout, os.Stderr
			setPRReviewCommandCancellation(command)
			done = make(chan error, 1)
			status.Busy = true
			reply = status
			go func(result chan error) {
				err := command.Run()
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
	if a.options.PhaseTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, a.options.PhaseTimeout)
		defer cancel()
	}
	for {
		busy, err := state.runRequest(ctx, loopRunRequest{})
		if err != nil {
			return fmt.Errorf("wait for run agent in pane %s: %w", pane, err)
		}
		if !busy {
			return nil
		}
		if err := waitPRPoll(ctx, min(a.options.PollInterval, 250*time.Millisecond)); err != nil {
			return err
		}
	}
}

// Cancel only helpers this runner launched, using the socket and PID pinned
// at startup. Never kill a pane that may have been replaced in the meantime.
func (a *managedPRAgents) cancelTimedOutRuns(ctx context.Context, cause error) {
	if cause == nil || ctx.Err() == nil && !errors.Is(cause, context.DeadlineExceeded) {
		return
	}
	for pane, state := range a.runPanes {
		if _, err := state.runRequest(context.WithoutCancel(ctx), loopRunRequest{Cancel: true}); err != nil {
			fmt.Fprintf(a.out, "Could not confirm cancellation of agent in pane %s: %v\n", pane, err)
		}
	}
}
