package cmd

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/llmore/tmux-ai/internal/tmux"
)

// loopReadyTask records a delivered built-in Ready task in the job's progress.
// A job resumed in observe mode reads the retained agent's reports from it.
type loopReadyTask struct {
	PR                  int
	Dir, Pane, Identity string
	// Foreground identifies the agent: every process in the pane's foreground
	// process group at dispatch, with its start time and program image. See
	// loopForegroundRetained for how a resume compares it. A pane
	// started from a shell keeps its identity after the agent exits, and a
	// process that execs another program keeps its PID, group and start time.
	Foreground        string
	Session, Checkout string
	Isolated          bool
	CheckoutSequence  int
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
		// Without it a resume cannot tell that the agent is alive and says so.
		p.Ready.Foreground, _ = loopForegroundProcess(ctx, identity)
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
// the retained agent. phase is the PR's current phase. It returns nil when the
// job delivered no Ready task for this PR.
//
// While the PR is still Ready the agent is expected to be working, so a task
// without a receipt or whose pane changed is an error: its reports would
// otherwise be ignored without notice. Once the PR is queued or merged the
// agent may have exited; its reports are still read before the outcome is
// accepted, and only a missing task directory is an error.
func resumeLoopReadyTask(ctx context.Context, ex tmux.Executor, options prLoopOptions, number int, phase prPhase, gate *draftReadyGate, managed *managedPRAgents, out io.Writer) (*genericPRTask, error) {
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
	identity, identityErr := readLoopPaneIdentity(ctx, ex, saved.Pane)
	agentErr := identityErr
	if agentErr == nil && identity != saved.Identity {
		agentErr = errors.New("the pane was replaced")
	}
	if agentErr == nil {
		_, agentErr = prForegroundAgentPane(ctx, ex, saved.Pane)
	}
	if agentErr == nil {
		var foreground string
		if foreground, agentErr = loopForegroundProcess(ctx, identity); agentErr == nil && !loopForegroundRetained(saved.Foreground, foreground) {
			agentErr = errors.New("its foreground processes are not the recorded agent")
		}
	}
	live := agentErr == nil
	if phase == prReady {
		if received, err := os.Lstat(filepath.Join(saved.Dir, "received")); err != nil || !received.IsDir() {
			return nil, fmt.Errorf("PR #%d saved Ready task has no receipt from pane %s; inspect the pane, then resume again once it confirms the task, or %s", number, saved.Pane, retry)
		}
		if !live {
			return nil, fmt.Errorf("PR #%d Ready pane %s no longer runs the recorded agent: %w; inspect it, then %s", number, saved.Pane, agentErr, retry)
		}
	}
	task := &genericPRTask{dir: saved.Dir, number: number, phase: prReady, url: gate.url, recordFinding: gate.recordFinding}
	if !live {
		// The agent is gone, so there is no pane to wait for or close.
		fmt.Fprintf(out, "PR #%d: checking the reports of the saved Ready task; pane %s no longer runs its agent.\n", number, saved.Pane)
		return task, nil
	}
	task.pane = saved.Pane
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
	return task, nil
}

// loopForegroundProcess identifies every process in the foreground process
// group of the pane with the given identity, one per line and the leader first:
// its PID, start time and program image (see loopProcessIdentity). The agent is not always the
// group leader: a launcher such as "sh -c" can lead the group and keep running
// while its agent child exits or execs another program. It needs Linux procfs;
// without it a Ready task cannot be tied to its agent. Tests replace it.
var loopForegroundProcess = func(ctx context.Context, identity string) (string, error) {
	pid, err := strconv.Atoi(identity[strings.LastIndexByte(identity, '\t')+1:])
	if err != nil || pid <= 0 {
		return "", fmt.Errorf("invalid pane process ID in %q", identity)
	}
	group, err := paneForegroundGroup(ctx, pid)
	if err != nil {
		return "", err
	}
	return loopGroupProcesses(group)
}

// loopGroupProcesses identifies the processes of one process group, its leader
// first.
func loopGroupProcesses(group int) (string, error) {
	_, leader, err := loopProcessIdentity(group)
	if err != nil {
		return "", err
	}
	entries, err := os.ReadDir(draftProcRoot)
	if err != nil {
		return "", err
	}
	var members []string
	for _, entry := range entries {
		member, err := strconv.Atoi(entry.Name())
		if err != nil || member == group {
			continue
		}
		// A process can exit during the scan, and another user's process cannot
		// be read.
		if pgrp, process, err := loopProcessIdentity(member); err == nil && pgrp == group {
			members = append(members, process)
		}
	}
	slices.Sort(members)
	return strings.Join(append([]string{leader}, members...), "\n"), nil
}

// loopProcessIdentity returns the process group of pid and what stays fixed
// for one program run in that process: it changes when the process exits or
// execs another program.
func loopProcessIdentity(pid int) (int, string, error) {
	stat, err := os.ReadFile(fmt.Sprintf("%s/%d/stat", draftProcRoot, pid))
	if err != nil {
		return 0, "", fmt.Errorf("read process %d: %w", pid, err)
	}
	// comm may contain spaces; the fields after its closing parenthesis are
	// numbered from 3: process group (5) and start time (22).
	text := string(stat)
	fields := strings.Fields(text[strings.LastIndexByte(text, ')')+1:])
	if len(fields) < 20 {
		return 0, "", fmt.Errorf("process %d is unreadable", pid)
	}
	pgrp, err := strconv.Atoi(fields[2])
	if err != nil {
		return 0, "", fmt.Errorf("process %d is unreadable", pid)
	}
	image, err := procExecImage(pid)
	if err != nil {
		return 0, "", err
	}
	return pgrp, fmt.Sprintf("%d %s %x", pid, fields[19], sha256.Sum256([]byte(image))), nil
}

// loopForegroundRetained reports whether the processes recorded with the task
// still are the agent that received it. The leader of the group must still run
// the same program. So must every other recorded process that is still alive:
// an agent started by a launcher is one of them, and it keeps its PID and start
// time when it execs a replacement. A recorded process that has exited is not
// a replacement: an agent's helpers come and go while it works.
func loopForegroundRetained(saved, current string) bool {
	if saved == "" {
		return false
	}
	running := strings.Split(current, "\n")
	for index, process := range strings.Split(saved, "\n") {
		if slices.Contains(running, process) {
			continue
		}
		if index == 0 {
			return false
		}
		// PID and start time name the process; the rest is its program image.
		image := strings.LastIndexByte(process, ' ')
		if image < 0 || slices.ContainsFunc(running, func(other string) bool { return strings.HasPrefix(other, process[:image+1]) }) {
			return false
		}
	}
	return true
}
