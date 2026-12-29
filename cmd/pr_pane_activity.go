package cmd

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"time"
)

// Local observations never enter prPaneEvidence (the model request).
type paneTestProcess struct {
	agentPID, agentStart, pid, start string
}

type paneTestSample struct {
	ticks           uint64
	sampled, active time.Time
}

// Follow only the pane's foreground agent and its descendants. Linux lists
// children per thread. Bound traversal so a large build cannot monopolize a poll.
func paneTestTicks(ctx context.Context, proc fs.FS, state paneState) map[paneTestProcess]uint64 {
	if state.PID <= 0 {
		return nil
	}
	ticks := make(map[paneTestProcess]uint64)
	budget := 256
	var visit func(string, string, string, string)
	visit = func(pid, parent, agentPID, agentStart string) {
		if budget <= 0 || ctx.Err() != nil {
			return
		}
		budget--
		data, err := fs.ReadFile(proc, pid+"/stat")
		if err != nil {
			return
		}
		// comm can contain spaces and parentheses. Fields after it start at 3.
		stat := string(data)
		end := strings.LastIndexByte(stat, ')')
		if !strings.HasPrefix(stat, pid+" (") || end < len(pid)+2 {
			return
		}
		name := stat[len(pid)+2 : end]
		f := strings.Fields(stat[end+1:])
		if len(f) < 20 || f[0] == "Z" || parent != "" && f[1] != parent {
			return
		}
		if agentStart == "" {
			if name == state.Command && f[2] == f[5] && f[5] != "0" {
				agentPID, agentStart = pid, f[19]
			} else if parent != "" {
				return
			}
		} else if strings.HasSuffix(name, ".test") || name == "pytest" {
			user, e1 := strconv.ParseUint(f[11], 10, 64)
			system, e2 := strconv.ParseUint(f[12], 10, 64)
			if e1 == nil && e2 == nil {
				ticks[paneTestProcess{agentPID, agentStart, pid, f[19]}] = user + system
			}
			return
		}
		threads, _ := fs.ReadDir(proc, pid+"/task")
		for _, thread := range threads {
			if budget <= 0 || ctx.Err() != nil {
				return
			}
			budget--
			children, err := fs.ReadFile(proc, pid+"/task/"+thread.Name()+"/children")
			if err != nil {
				continue
			}
			for child := range strings.FieldsSeq(string(children)) {
				visit(child, pid, agentPID, agentStart)
			}
		}
	}
	visit(strconv.Itoa(state.PID), "", "", "")
	return ticks
}

func (w *prPaneWatch) observeTests(ctx context.Context, state paneState, screen string, now time.Time) {
	proc := w.proc
	if proc == nil {
		proc = os.DirFS("/proc")
	}
	current := paneTestTicks(ctx, proc, state)
	next := make(map[paneTestProcess]paneTestSample, len(current))
	var latest time.Time
	for id, cpu := range current {
		prev, ok := w.tests[id]
		sample := paneTestSample{ticks: cpu, sampled: now}
		if ok && now.After(prev.sampled) && now.Sub(prev.sampled) <= time.Minute {
			sample.active = prev.active
			if cpu > prev.ticks {
				sample.active = now
			}
		}
		next[id] = sample
		if sample.active.After(latest) {
			latest = sample.active
		}
	}
	w.tests = next
	if now.Sub(w.lastProgress) < w.diagnoseAfter || ctx.Err() != nil {
		return
	}
	recent := !latest.IsZero() && now.Sub(latest) <= time.Minute
	message := ""
	switch {
	case recent:
		message = "background test process CPU activity observed via /proc"
	case len(current) > 0:
		message = "test process visible via /proc, no recent CPU activity verified"
	case claudeHasBackgroundTasks(strings.Split(strings.TrimRight(screen, " \t\r\n"), "\n")):
		message = "pane reports background tasks (unverified)"
	}
	if message == w.lastEvidence {
		return
	}
	if message == "" {
		fmt.Fprintf(w.out, "%s pane %s: no current background activity evidence.\n", w.label(w.phase), w.pane)
	} else {
		detail := message
		if recent {
			detail += " at " + latest.Format(time.RFC3339)
		}
		fmt.Fprintf(w.out, "%s pane %s: %s.\n", w.label(w.phase), w.pane, detail)
	}
	w.lastEvidence = message
}
