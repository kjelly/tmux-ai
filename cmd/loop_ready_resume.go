package cmd

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/llmore/tmux-ai/internal/tmux"
)

// loopReadyTask records a delivered built-in Ready task in the job's progress.
// A job resumed in observe mode reads the retained agent's reports from it.
type loopReadyTask struct {
	PR                  int
	Dir, Pane, Identity string
}

// recordLoopReadyTask saves a Ready task before Enter and forgets the previous
// one when a Draft task replaces it.
func recordLoopReadyTask(ctx context.Context, ex tmux.Executor, options prLoopOptions, task *genericPRTask, pane string) error {
	p := options.jobProgress
	if p == nil || (task.phase != prReady && p.Ready == nil) {
		return nil
	}
	previous := p.Ready
	p.Ready = nil
	if task.phase == prReady {
		identity, err := readLoopPaneIdentity(ctx, ex, pane)
		if err != nil {
			p.Ready = previous
			return err
		}
		p.Ready = &loopReadyTask{PR: task.number, Dir: task.dir, Pane: pane, Identity: identity}
	}
	if err := options.saveJobProgress(); err != nil {
		p.Ready = previous
		return err
	}
	return nil
}

// resumeLoopReadyTask restores the Ready task of a job resumed in observe
// mode, so the runner acts on the blocker, repair and manual merge reports of
// the retained agent. phase is the PR's current phase. It returns nil when the
// job delivered no Ready task for this PR.
//
// The task is restored for its reports only. The runner cannot tell from
// outside which process in a pane is the agent that received the task: the
// pane, its foreground process group and a launcher all outlive an agent that
// exited or was replaced. So the runner never takes the pane back: it does not
// wait for a prompt there and does not close it. The user confirmed the
// retained agent when resuming the job, and GitHub decides the outcome.
//
// What the runner can know is that the agent is gone. While the PR is still
// Ready, a task that was never received, a pane that is gone or was replaced,
// and a pane without a foreground agent are errors: nothing would advance the
// PR. Once the PR is queued or merged the agent may have exited, and only a
// missing task directory is an error.
func resumeLoopReadyTask(ctx context.Context, ex tmux.Executor, options prLoopOptions, number int, phase prPhase, gate *draftReadyGate, out io.Writer) (*genericPRTask, error) {
	p := options.jobProgress
	if p == nil || gate == nil {
		return nil, nil
	}
	const retry = "use jobs resume --confirmed --retry to dispatch a new Ready task"
	saved := p.Ready
	if saved == nil || saved.PR != number {
		if phase == prReady {
			fmt.Fprintf(out, "PR #%d: this job recorded no Ready task, so only GitHub is watched. If no agent is working on it, stop the job, then %s.\n", number, retry)
		}
		return nil, nil
	}
	if !validDraftTempDir(saved.Dir, "tmux-ai-pr-task-") {
		if phase != prReady {
			return nil, fmt.Errorf("PR #%d is %s, but the saved Ready task directory %q is gone, so its reports cannot be checked; inspect pane %s and the PR, then use jobs resume --confirmed --retry to accept the GitHub state", number, phase, saved.Dir, saved.Pane)
		}
		return nil, fmt.Errorf("PR #%d saved Ready task directory %q is gone, so its reports cannot be read; inspect pane %s, then %s", number, saved.Dir, saved.Pane, retry)
	}
	if phase == prReady {
		if received, err := os.Lstat(filepath.Join(saved.Dir, "received")); err != nil || !received.IsDir() {
			return nil, fmt.Errorf("PR #%d saved Ready task has no receipt from pane %s; inspect the pane, then resume again once it confirms the task, or %s", number, saved.Pane, retry)
		}
		identity, err := readLoopPaneIdentity(ctx, ex, saved.Pane)
		if err != nil {
			return nil, fmt.Errorf("PR #%d Ready pane %s is unavailable: %w; inspect it, then %s", number, saved.Pane, err, retry)
		}
		if identity != saved.Identity {
			return nil, fmt.Errorf("PR #%d Ready pane %s was replaced since the task was sent; inspect it, then %s", number, saved.Pane, retry)
		}
		if _, err := prForegroundAgentPane(ctx, ex, saved.Pane); err != nil {
			return nil, fmt.Errorf("PR #%d Ready pane %s has no agent: %w; inspect it, then %s", number, saved.Pane, err, retry)
		}
	}
	fmt.Fprintf(out, "PR #%d: reading the reports of the Ready task sent to pane %s. The runner leaves that pane alone; close it once the PR is done.\n", number, saved.Pane)
	return &genericPRTask{dir: saved.Dir, pane: saved.Pane, number: number, phase: prReady, url: gate.url,
		recordFinding: gate.recordFinding, reportsOnly: true}, nil
}
