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
// Ready phase without confirmation (#89). The Ready agent does not change the
// code, so the runner closes the one the job launched and runs the item again
// from the GitHub state, which launches a new one. A Draft agent may hold
// work that is not pushed, so the other phases still need a person, and so
// does progress without a recorded Ready agent: progress saved before this
// record existed, or a stop while a Ready agent was starting, cannot show that
// no Ready agent runs.
func (s *loopServer) resumeReady(job *loopJob) error {
	p, err := s.progress(job)
	if err != nil {
		return err
	}
	if job.Spec.Options.ReadyAgent == "" || p.Phase != string(prReady) || p.ReadyPane == "" {
		return errors.New(loopResumeConfirmation)
	}
	executor := s.executor
	if executor == nil {
		executor = tmux.NewExecutor()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := closeLoopReadyPane(ctx, executor, p); err != nil {
		return fmt.Errorf("%w; %s", err, loopResumeConfirmation)
	}
	p.ReadyPane, p.ReadyIdentity = "", ""
	return saveLoopJSON(loopJobPath(s.dir, job.ID, ".progress.json"), p)
}

// closeLoopReadyPane closes the Ready agent pane the job launched while the
// pane still runs that agent. A pane closed since, or one whose ID now names
// another process, is not the job's and is left alone.
func closeLoopReadyPane(ctx context.Context, ex tmux.Executor, p loopProgress) error {
	socket, _, _ := strings.Cut(p.ReadyIdentity, "\t")
	if _, err := os.Stat(socket); errors.Is(err, os.ErrNotExist) {
		return nil // its tmux server exited
	}
	panes, err := ex.ExecContext(ctx, "-S", socket, "list-panes", "-a", "-F", "#{pane_id}\t"+loopPaneIdentity)
	if err != nil {
		return fmt.Errorf("check the Ready agent pane %s the job launched: %w", p.ReadyPane, err)
	}
	for _, line := range strings.Split(panes, "\n") {
		if line != p.ReadyPane+"\t"+p.ReadyIdentity {
			continue
		}
		if _, err := ex.ExecContext(ctx, "-S", socket, "kill-pane", "-t", p.ReadyPane); err != nil {
			return fmt.Errorf("close the Ready agent pane %s the job launched: %w", p.ReadyPane, err)
		}
		return nil
	}
	return nil
}
