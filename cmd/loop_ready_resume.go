package cmd

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/llmore/tmux-ai/internal/tmux"
)

// loopReadyTask records a delivered built-in Ready task in the job's progress.
// A job resumed in observe mode reads the retained agent's reports from it.
type loopReadyTask struct {
	PR                  int
	Dir, Pane, Identity string
	Session, Checkout   string
	Isolated            bool
	CheckoutSequence    int
}

// recordLoopReadyTask saves a Ready task before Enter and forgets the previous
// one when a Draft task replaces it.
func recordLoopReadyTask(ctx context.Context, ex tmux.Executor, options prLoopOptions, task *genericPRTask, pane string, managed *managedPRAgents) error {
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
		if managed != nil {
			p.Ready.Session, p.Ready.Checkout = managed.session, managed.checkout
			p.Ready.Isolated, p.Ready.CheckoutSequence = managed.ownedCheckout, managed.checkoutSequence
		}
	}
	if err := options.saveJobProgress(); err != nil {
		p.Ready = previous
		return err
	}
	return nil
}

// resumeLoopReadyTask restores the Ready task of a job resumed in observe
// mode, so the runner acts on the blocker, repair and manual merge reports of
// the retained agent. It returns nil when the job delivered no Ready task for
// this PR. A recorded task that can no longer be read or whose pane changed is
// an error: its reports would otherwise be ignored without notice.
func resumeLoopReadyTask(ctx context.Context, ex tmux.Executor, options prLoopOptions, number int, gate *draftReadyGate, managed *managedPRAgents, out io.Writer) (*genericPRTask, error) {
	p := options.jobProgress
	if p == nil || gate == nil {
		return nil, nil
	}
	const retry = "use jobs resume --confirmed --retry to dispatch a new Ready task"
	saved := p.Ready
	if saved == nil || saved.PR != number {
		fmt.Fprintf(out, "PR #%d: this job recorded no Ready task, so only GitHub is watched. If no agent is working on it, stop the job, then %s.\n", number, retry)
		return nil, nil
	}
	if !validDraftTempDir(saved.Dir, "tmux-ai-pr-task-") {
		return nil, fmt.Errorf("PR #%d saved Ready task directory %q is gone, so its reports cannot be read; inspect pane %s, then %s", number, saved.Dir, saved.Pane, retry)
	}
	if received, err := os.Lstat(filepath.Join(saved.Dir, "received")); err != nil || !received.IsDir() {
		return nil, fmt.Errorf("PR #%d saved Ready task has no receipt from pane %s; inspect the pane, then resume again once it confirms the task, or %s", number, saved.Pane, retry)
	}
	identity, err := readLoopPaneIdentity(ctx, ex, saved.Pane)
	if err != nil {
		return nil, fmt.Errorf("PR #%d could not verify Ready pane %s: %w; inspect it, then %s", number, saved.Pane, err, retry)
	}
	if identity != saved.Identity {
		return nil, fmt.Errorf("PR #%d Ready pane %s no longer runs the recorded agent; inspect it, then %s", number, saved.Pane, retry)
	}
	if managed != nil {
		if !strings.HasPrefix(saved.Session, "$") || !filepath.IsAbs(saved.Checkout) || saved.Isolated != managed.options.IsolatedCheckout {
			return nil, fmt.Errorf("PR #%d saved Ready task does not match the managed checkout options; inspect pane %s, then %s", number, saved.Pane, retry)
		}
		managed.adoptCheckout(saved.Checkout, saved.Isolated, number, saved.CheckoutSequence)
		managed.session, managed.activePane = saved.Session, saved.Pane
		managed.panes = map[prPhase]string{prReady: saved.Pane}
		if managed.options.ArchiveSessions {
			managed.adoptAgentSession(ctx, saved.Pane)
		}
	}
	fmt.Fprintf(out, "PR #%d: resumed Ready task from pane %s.\n", number, saved.Pane)
	return &genericPRTask{dir: saved.Dir, pane: saved.Pane, number: number, phase: prReady, url: gate.url, recordFinding: gate.recordFinding}, nil
}
