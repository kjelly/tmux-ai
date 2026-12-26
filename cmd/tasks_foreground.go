package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/llmore/tmux-ai/internal/agentsession"
	"github.com/llmore/tmux-ai/internal/tmux"
)

func (report *taskReport) addForegroundTasks(ctx context.Context, ex tmux.Executor, dir string, launches []*agentsession.Record) {
	root := filepath.Join(dir, "admission")
	repos, err := os.ReadDir(root)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		report.Warnings = append(report.Warnings, err.Error())
	}
	for _, repo := range repos {
		if !repo.IsDir() {
			continue
		}
		path := filepath.Join(root, repo.Name())
		entries, err := os.ReadDir(path)
		if err != nil {
			report.Warnings = append(report.Warnings, err.Error())
			continue
		}
		for _, entry := range entries {
			name := entry.Name()
			if !strings.HasPrefix(name, "lease-") || !strings.HasSuffix(name, ".json") {
				continue
			}
			task, err := foregroundTask(ctx, ex, filepath.Join(path, name), launches)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				report.Warnings = append(report.Warnings, fmt.Sprintf("%s: %v", name, err))
			}
			if task != nil {
				report.Tasks = append(report.Tasks, *task)
			}
		}
	}
}

// The first claim names the item admitted by the runner. Binding its PR
// appends a claim without replacing the lease or the task ID.
func foregroundTask(ctx context.Context, ex tmux.Executor, path string, launches []*agentsession.Record) (*taskView, error) {
	var r admissionRecord
	if err := readLoopJSON(path, &r); err != nil {
		return nil, err
	}
	if r.JobID != "" {
		return nil, nil
	}
	if filepath.Base(path) != "lease-"+r.Token+".json" || r.Token == "" || len(r.Claims) == 0 || r.PID <= 0 {
		return nil, errors.New("invalid admission record")
	}
	t := taskView{
		ID: "fg/" + r.Token, Source: "foreground", RunnerPID: r.PID,
		Repo:  "admission:" + filepath.Base(filepath.Dir(path)),
		State: taskRunning, Basis: "admission lock", Reason: "runner holds the write slot",
	}
	for i, claim := range r.Claims {
		kind, num, _ := strings.Cut(claim, "#")
		n, err := strconv.Atoi(num)
		if err != nil || n <= 0 || (kind != "pr" && kind != "issue") {
			return nil, fmt.Errorf("invalid claim %q", claim)
		}
		if i == 0 {
			t.Kind, t.Number = kind, n
		}
		// A tracking issue claims its next sub-issue after the last one's PR.
		if kind == "pr" {
			t.PR = n
		} else if t.Kind == "issue" {
			t.PR = 0
		}
	}
	lock := strings.TrimSuffix(path, ".json") + ".lock"
	// Leave the lock of an exited runner alone: a resuming runner that finds
	// it locked would take the item for claimed.
	held := !errors.Is(probeLoopRunner(r.PID), os.ErrProcessDone)
	if held {
		var err error
		if held, err = taskLockHeld(lock); err != nil {
			return nil, err
		}
	}
	if !held {
		if !r.Dispatched {
			return nil, nil
		}
		t.State, t.Reason = taskBlocked, "runner interrupted; dispatched work may remain"
	}
	// A lease accumulates panes across phases. Prefer the most recently
	// recorded live or unobservable pane over a previous phase's closed one.
	var selected admissionPane
	for i := len(r.Panes) - 1; i >= 0; i-- {
		selected = r.Panes[i]
		observeTaskPane(ctx, ex, &t, loopProgress{Pane: selected.ID, Identity: selected.Identity})
		if t.Pane.Status == taskPaneLive || t.Pane.Status == taskPaneUnknown {
			break
		}
	}
	if !held && t.Pane != nil && t.Pane.Status != taskPaneLive && t.Pane.Status != taskPaneUnknown {
		return nil, nil
	}
	if held {
		// The runner may have exited while tmux was answering. A lease is never
		// held again, so reading it once more settles what it left behind.
		if stillHeld, err := taskLockHeld(lock); err != nil {
			return nil, err
		} else if !stillHeld {
			return foregroundTask(ctx, ex, path, launches)
		}
	}
	// The pane alone ties a launch to the lease. A launch can predate the lease
	// of a runner that took it over, and can name a sub-issue of the item.
	for _, rec := range launches {
		if rec.JobID != "" {
			continue
		}
		for _, pane := range r.Panes {
			if matchesTaskLaunch(rec, pane.ID, pane.Identity) {
				t.Attempts = append(t.Attempts, taskAttemptOf(rec))
				if pane == selected && t.Pane.Status == taskPaneLive {
					t.Agent, t.Phase = rec.Agent, rec.Phase
				}
				break
			}
		}
	}
	sortTaskAttempts(&t)
	return &t, nil
}
