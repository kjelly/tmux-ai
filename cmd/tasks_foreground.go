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
		if kind == "pr" {
			t.PR = n
		}
	}
	lock := strings.TrimSuffix(path, ".json") + ".lock"
	held, err := taskLockHeld(lock)
	if err != nil {
		return nil, err
	}
	// Admission scans also briefly lock abandoned records.
	held = held && !errors.Is(probeLoopRunner(r.PID), os.ErrProcessDone)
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
		// The runner may have exited while tmux was answering.
		if stillHeld, err := taskLockHeld(lock); err != nil || !stillHeld {
			return nil, err
		}
	}
	for _, rec := range launches {
		if rec.JobID != "" || rec.RunnerPID != r.PID || rec.StartedAt.Before(r.Started) ||
			rec.Item <= 0 || (rec.Item != t.Number && rec.Item != t.PR) {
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
