package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/llmore/tmux-ai/internal/tmux"
)

const loopResumeConfirmation = "check the job log and the retained panes and agent work, then use jobs resume ID --confirmed --retry to run the current item again from the GitHub state"

// resumeReady lets a job that launches its own Ready agent resume in the
// Ready phase without confirmation once the Ready agent it launched is gone
// (#89): the runner then runs the item again from the GitHub state, and no PR
// gets two Ready agents. The server does not close the agent itself, since
// closing a pane can also end its session or tmux server. A Draft agent may
// hold work that is not pushed, so the other phases still need a person, and
// so does progress without a recorded Ready agent: progress saved before this
// record existed, or a stop while a Ready agent was starting, cannot show that
// no Ready agent runs.
func (s *loopServer) resumeReady(job *loopJob) error {
	p, err := s.progress(job)
	if err != nil {
		return err
	}
	executor := s.executor
	if executor == nil {
		executor = tmux.NewExecutor()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return checkReadyResume(ctx, executor, job, p)
}

// checkReadyResume is shared by the read-only task projection and the server.
// The server always checks again when the user actually requests a resume.
func checkReadyResume(ctx context.Context, executor tmux.Executor, job *loopJob, p loopProgress) error {
	if job.Spec.Options.ReadyAgent == "" || p.Phase != string(prReady) || p.ReadyPane == "" {
		return errors.New(loopResumeConfirmation)
	}
	if err := checkLoopReadyAgentGone(ctx, executor, p); err != nil {
		return fmt.Errorf("%w; %s", err, loopResumeConfirmation)
	}
	return nil
}

// checkLoopReadyAgentGone reports whether the Ready agent pane the job
// launched may still run that agent. The agent is gone when its tmux server
// exited, its pane closed, or the pane ID now names another process.
func checkLoopReadyAgentGone(ctx context.Context, ex tmux.Executor, p loopProgress) error {
	socket, rest, _ := strings.Cut(p.ReadyIdentity, "\t")
	started, pid, _ := strings.Cut(rest, "\t")
	if socket == "" || started == "" || pid == "" {
		return errors.New("incomplete Ready pane identity")
	}
	if _, err := os.Stat(socket); errors.Is(err, os.ErrNotExist) {
		return nil // its tmux server exited
	}
	panes, err := ex.ExecContext(ctx, "-S", socket, "list-panes", "-a", "-F", "#{pane_id}\t"+loopPaneIdentity)
	if err != nil {
		return fmt.Errorf("check the Ready agent pane %s the job launched: %w", p.ReadyPane, err)
	}
	for _, line := range strings.Split(panes, "\n") {
		if line == p.ReadyPane+"\t"+p.ReadyIdentity {
			return fmt.Errorf("the Ready agent the job launched is still open in pane %s; close that pane to resume without confirmation", p.ReadyPane)
		}
	}
	return nil
}
