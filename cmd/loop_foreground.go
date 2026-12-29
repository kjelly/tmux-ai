package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Each admitted item has one writer and its own atomic event history. A
// handoff changes the PR and stage, never the identity of the item.
const foregroundLimit = 1024
const foregroundStageLimit = 128

type foregroundStage struct {
	Name string
	At   time.Time
	MS   *int64
}

type foregroundItem struct {
	Returns               []readyReturn `json:",omitempty"`
	Run, Token, Namespace string
	Repo, Checkout        string
	Issue, PR             int
	Started, Updated      time.Time
	State, Reason         string
	Stages                []foregroundStage
	dir                   string
}

func (a *loopAdmission) startHistory(run string, number int, issue bool) *foregroundItem {
	if a == nil || a.jobID != "" || a.token == "" {
		return nil
	}
	dir := filepath.Join(filepath.Dir(filepath.Dir(a.dir)), "foreground")
	if os.MkdirAll(dir, 0700) != nil {
		return nil
	}
	wd, _ := os.Getwd()
	f := &foregroundItem{
		Run: run, Token: a.token, Namespace: filepath.Base(a.dir),
		Repo: a.historyRepo, Checkout: wd, Started: a.record.Started,
		State: taskRunning, dir: dir,
	}
	if issue {
		f.Issue = number
	} else {
		f.PR = number
	}
	f.save(f.Started)
	trimForeground(dir, foregroundLimit)
	return f
}

func (f *foregroundItem) filename() string {
	return fmt.Sprintf("%019d-%s.json", f.Started.UnixNano(), f.Token)
}

func (f *foregroundItem) save(at time.Time) {
	f.Updated = at
	// History is observational. A failed write must not change the workflow.
	_ = saveLoopJSON(filepath.Join(f.dir, f.filename()), f)
}

// ReadDir sorts by start time then token. Concurrent trimmers remove the
// same oldest files. A later update to a cropped item trims again on exit.
func trimForeground(dir string, limit int) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	entries = slices.DeleteFunc(entries, func(e os.DirEntry) bool { return !strings.HasSuffix(e.Name(), ".json") || !e.Type().IsRegular() })
	for _, e := range entries[:max(0, len(entries)-limit)] {
		_ = os.Remove(filepath.Join(dir, e.Name()))
	}
}

func (f *foregroundItem) link(pr int) {
	if f != nil && f.PR != pr {
		f.PR = pr
		f.save(time.Now())
	}
}

func (f *foregroundItem) transition(stage string, at time.Time) {
	if f == nil {
		return
	}
	if n := len(f.Stages); n > 0 {
		prev := &f.Stages[n-1]
		if prev.MS == nil && !at.Before(prev.At) {
			ms := at.Sub(prev.At).Milliseconds()
			prev.MS = &ms
		}
	}
	if stage != "" {
		name, _, _ := strings.Cut(stage, " ")
		if stage == "CI wait" {
			name = "ci_wait"
		}
		if !slices.Contains(statsStages, name) {
			name = "unknown"
		}
		f.Stages = append(f.Stages, foregroundStage{Name: name, At: at})
		if len(f.Stages) > foregroundStageLimit {
			f.Stages = f.Stages[1:]
		}
	}
	f.save(at)
}

func (f *foregroundItem) finish(state, reason string) {
	f.finishAt(state, reason, time.Now())
}

func (f *foregroundItem) finishAt(state, reason string, at time.Time) {
	if f == nil || f.State != taskRunning {
		return
	}
	f.State, f.Reason = state, reason
	f.transition("", at)
	trimForeground(f.dir, foregroundLimit)
}

func (f *foregroundItem) stop(err error) {
	if f == nil || f.State != taskRunning {
		return
	}
	var blocker *prAgentBlocker
	var human personStop
	switch {
	case isWrongTarget(err):
		f.finish(jobFailed, inputError)
	case errors.Is(err, context.Canceled), errors.Is(err, errLoopStopped):
		f.finish(taskCancelled, "cancelled")
	case errors.As(err, &blocker), errors.As(err, new(*issueAgentBlocker)):
		f.finish(taskBlocked, "agent_blocked")
	case errors.As(err, &human), errors.As(err, new(*personPause)):
		f.finish(taskBlocked, "human")
	case errors.Is(err, errTaskAgentExited):
		f.finish(jobFailed, "agent_exit")
	case err != nil:
		f.finish(jobFailed, "failed")
	default:
		f.finish("unknown", "unknown")
	}
}

func (h *loopHistory) readForeground(server string) {
	dir := filepath.Join(server, "foreground")
	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		h.invalid++
	}
	for _, e := range entries {
		if !e.Type().IsRegular() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		var f foregroundItem
		path := filepath.Join(dir, e.Name())
		err := readLoopJSON(path, &f)
		if err == nil && f.State == taskRunning {
			held := false
			if validLoopID(f.Namespace) && validLoopID(f.Token) {
				held, _ = taskLockHeld(filepath.Join(server, "admission", f.Namespace, "lease-"+f.Token+".lock"))
			}
			if !held {
				// The writer may have published a terminal result just before unlocking.
				f = foregroundItem{}
				err = readLoopJSON(path, &f)
				if f.State == taskRunning {
					f.State, f.Reason = "unknown", "interrupted"
				}
			}
		}
		if os.IsNotExist(err) {
			continue
		}
		if err != nil || !validLoopID(f.Token) || f.filename() != e.Name() || f.Updated.IsZero() || f.Issue <= 0 && f.PR <= 0 {
			h.invalid++
			continue
		}
		switch f.State {
		case taskRunning, taskDone, taskBlocked, taskCancelled, jobFailed, "unknown":
		default:
			f.State = "unknown"
		}
		h.foreground = append(h.foreground, f)
	}
}

func (f foregroundItem) matches(w historyWindow) bool {
	return w.includes(f.Updated) && (w.repo == "" || w.repo == f.Repo)
}
