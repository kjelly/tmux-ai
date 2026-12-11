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
	// process group at dispatch, with its start time, program image and role.
	// See loopForegroundRetained for how a resume compares it. A pane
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
		p.Ready.Foreground, _ = loopForegroundProcess(ctx, ex, pane, identity)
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
		if foreground, agentErr = loopForegroundProcess(ctx, ex, saved.Pane, identity); agentErr == nil && !loopForegroundRetained(saved.Foreground, foreground) {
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
// group of a pane, one per line and the group leader first: its PID, start
// time, program image and role (see loopGroupProcesses). It needs Linux procfs;
// without it a Ready task cannot be tied to its agent. Tests replace it.
var loopForegroundProcess = func(ctx context.Context, ex tmux.Executor, pane, identity string) (string, error) {
	pid, err := strconv.Atoi(identity[strings.LastIndexByte(identity, '\t')+1:])
	if err != nil || pid <= 0 {
		return "", fmt.Errorf("invalid pane process ID in %q", identity)
	}
	terminal, err := ex.ExecContext(ctx, "display-message", "-p", "-t", pane, "#{pane_tty}")
	if err != nil {
		return "", err
	}
	group, err := paneForegroundGroup(ctx, pid)
	if err != nil {
		return "", err
	}
	return loopGroupProcesses(group, strings.TrimSpace(terminal))
}

// The role of a recorded process. The agent reads what is typed into the pane,
// so it has the pane's terminal as its standard input, and so does a launcher
// that started it. A helper the agent started for its own use, such as a tool
// server, talks to the agent instead: its standard input is something else.
// A process that shares the terminal's input cannot be told from the agent.
const (
	loopProcessAgent  = "agent"
	loopProcessHelper = "helper"
)

// loopGroupProcesses identifies the processes of one process group, its leader
// first. terminal is the path of the terminal the group runs in.
func loopGroupProcesses(group int, terminal string) (string, error) {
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
		pgrp, process, err := loopProcessIdentity(member)
		if err != nil || pgrp != group {
			continue
		}
		// Only a standard input known to be something else makes a helper.
		role := loopProcessAgent
		if input, err := os.Readlink(fmt.Sprintf("%s/%d/fd/0", draftProcRoot, member)); err == nil && terminal != "" && input != terminal {
			role = loopProcessHelper
		}
		members = append(members, process+" "+role)
	}
	slices.Sort(members)
	return strings.Join(append([]string{leader + " " + loopProcessAgent}, members...), "\n"), nil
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
// still are the agent that received it.
//
// Every process recorded as the agent must still run the same program. That is
// the group leader and every process that had the terminal as its standard
// input: a launcher, and the agent it started. If one of them exited, the
// agent is gone, even when its launcher stays in the foreground. If one execs
// another program it keeps its PID and start time, so the image is compared.
//
// A recorded helper may have exited: an agent's helpers come and go while it
// works. One that is still alive must not have changed its program either.
func loopForegroundRetained(saved, current string) bool {
	if saved == "" {
		return false
	}
	// PID and start time name a process; the program image follows them.
	running := make(map[string]string)
	for _, process := range strings.Split(current, "\n") {
		if fields := strings.Fields(process); len(fields) == 4 {
			running[fields[0]+" "+fields[1]] = fields[2]
		}
	}
	for _, process := range strings.Split(saved, "\n") {
		fields := strings.Fields(process)
		if len(fields) != 4 {
			return false
		}
		image, alive := running[fields[0]+" "+fields[1]]
		if alive && image != fields[2] || !alive && fields[3] != loopProcessHelper {
			return false
		}
	}
	return true
}
