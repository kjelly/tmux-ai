package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"regexp"
	"runtime"
	"strings"
	"time"
)

type lockWait struct {
	waiter            paneProcess
	deviceInode, mode string
}

type lockHolder struct{ pid, start string }

type lockObservation struct {
	since               time.Time
	candidate, reported lockHolder
	task                relatedTask
	tests               map[paneProcess]paneTestSample
	active              bool
}

// Linux groups blocked requests under a holder. The row number is valid
// only within this read. FLOCK covers the entire file.
var flockRow = regexp.MustCompile(`^([0-9]+):\s+(->\s+)?FLOCK\s+ADVISORY\s+(READ|WRITE)\s+([1-9][0-9]*)\s+([0-9a-fA-F]+:[0-9a-fA-F]+:[0-9]+)\s+0\s+EOF$`)

const maxLockBytes = 256 << 10

type lockSample struct {
	waits   map[lockWait]lockHolder
	blocked map[string]bool
}

func sampleLocks(ctx context.Context, proc fs.FS, tree paneProcesses) *lockSample {
	file, err := proc.Open("locks")
	if err != nil {
		return nil
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxLockBytes+1))
	if err != nil || len(data) > maxLockBytes || len(data) > 0 && data[len(data)-1] != '\n' {
		return nil
	}
	sample := &lockSample{waits: make(map[lockWait]lockHolder), blocked: make(map[string]bool)}
	var group, holderPID, holderMode, fileID string
	for line := range strings.Lines(string(data)) {
		if ctx.Err() != nil {
			return nil
		}
		row := flockRow.FindStringSubmatch(strings.TrimSpace(line))
		if row == nil {
			if strings.Contains(line, "FLOCK") {
				return nil
			}
			group = ""
			continue
		}
		number, arrow, mode, pid, object := row[1], row[2], row[3], row[4], row[5]
		if arrow == "" {
			group, holderPID, holderMode, fileID = number, pid, mode, object
			continue
		}
		sample.blocked[pid] = true
		waiter, ok := tree.children[pid]
		if !ok {
			continue
		}
		if group != number || fileID != object || holderPID == pid || holderMode == "READ" && mode == "READ" {
			return nil
		}
		_, fields := readPaneProcess(proc, holderPID)
		_, child := readPaneProcess(proc, waiter.pid)
		if fields == nil || child == nil || child[19] != waiter.start {
			return nil
		}
		sample.waits[lockWait{waiter, object, mode}] = lockHolder{holderPID, fields[19]}
	}
	return sample
}

func (w *prPaneWatch) observeLocks(ctx context.Context, proc fs.FS, tree paneProcesses, now time.Time) {
	if runtime.GOOS != "linux" || w.diagnoseAfter <= 0 || ctx.Err() != nil {
		return
	}
	var current map[lockWait]lockHolder
	var sample *lockSample
	if tree.agentPID != "" {
		sample = sampleLocks(ctx, proc, tree)
		if sample != nil {
			current = sample.waits
		}
	}
	if ctx.Err() != nil {
		return
	}
	if w.locks == nil {
		w.locks = make(map[lockWait]lockObservation)
	}
	idle := now.Sub(w.lastProgress) >= w.diagnoseAfter
	for key, prev := range w.locks {
		id := key.waiter
		if tree.agentPID != "" && (tree.agentPID != id.agentPID || tree.agentStart != id.agentStart) {
			delete(w.locks, key)
			continue
		}
		if _, ok := current[key]; ok {
			continue
		}
		// An incomplete sample breaks confirmation but cannot end a reported wait.
		child, found := tree.children[id.pid]
		if sample != nil && !found && !sample.blocked[id.pid] {
			// A process can finish between polls. A failed tree walk alone
			// cannot distinguish that from a process we could not inspect.
			_, err := fs.Stat(proc, id.pid+"/stat")
			if errors.Is(err, fs.ErrNotExist) {
				child = id
			}
		}
		if sample == nil || child.pid == "" {
			if prev.reported.pid == "" {
				delete(w.locks, key)
			} else {
				prev.candidate = lockHolder{}
				prev.tests = nil
				w.locks[key] = prev
			}
			continue
		}
		if prev.reported.pid != "" && child == id {
			// The kernel lists locks in chunks. A lock released during the
			// read can hide another row, so read again before ending a wait.
			again := sampleLocks(ctx, proc, tree)
			waiting := false
			if again != nil {
				_, waiting = again.waits[key]
			}
			if again == nil || waiting {
				prev.candidate = lockHolder{}
				prev.tests = nil
				w.locks[key] = prev
				continue
			}
			fmt.Fprintf(w.out, "%s pane %s: FLOCK wait ended for waiter PID %s (observed for %s).\n", w.label(w.phase), w.pane, id.pid, now.Sub(prev.since).Round(time.Second))
		}
		delete(w.locks, key)
	}
	if len(current) == 0 {
		return
	}
	// All confirmed waits share one lookup deadline per poll.
	lookup, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	for key, holder := range current {
		obs, ok := w.locks[key]
		if !ok {
			obs.since = now
		}
		if obs.candidate != holder {
			obs.tests = nil
		}
		if idle && obs.candidate == holder {
			task, tests := resolveLockTask(lookup, w.executor, proc, key, holder)
			if ctx.Err() != nil {
				return
			}
			if task != obs.task {
				obs.tests = nil
			}
			samples, latest := sampleTestCPU(obs.tests, tests, now)
			active := !latest.IsZero() && now.Sub(latest) <= time.Minute
			if obs.reported != holder || task != obs.task || active != obs.active {
				fmt.Fprintf(w.out, "%s pane %s: FLOCK %s waiter PID %s, holder PID %s, first observed %s (%s ago).\n", w.label(w.phase), w.pane, key.mode, key.waiter.pid, holder.pid, obs.since.Format(time.RFC3339), now.Sub(obs.since).Round(time.Second))
				fmt.Fprintf(w.out, "Related task: %s.\n", orDefault(task.label, "unknown"))
				if active {
					fmt.Fprintf(w.out, "Background test CPU activity observed at %s UTC.\n", latest.UTC().Format(time.TimeOnly))
				}
				obs.reported = holder
			}
			obs.task, obs.tests, obs.active = task, samples, active
		}
		obs.candidate = holder
		w.locks[key] = obs
	}
}
