package cmd

import (
	"fmt"
	"io"
	"time"
)

// One wait, scoped to the original agent. Never print the pane contents.
type agentWait struct {
	label                      string
	started, reported, changed time.Time
	reason, output             string
	captured                   bool
	pid                        int
}

func (a *managedPRAgents) newAgentWait(pane string) agentWait {
	w := a.handoff
	if w.started.IsZero() {
		w.started = time.Now()
	}
	w.pid = a.panePIDs[pane]
	return w
}

func (w *agentWait) report(out io.Writer, pane, reason string) {
	now := time.Now()
	if out == nil || w.reason == reason && now.Sub(w.reported) < time.Minute {
		return
	}
	w.reason, w.reported = reason, now
	activity := "last activity unknown"
	if !w.changed.IsZero() && !w.changed.After(now) {
		activity = fmt.Sprintf("last observed output %s ago", now.Sub(w.changed).Truncate(time.Second))
	}
	fmt.Fprintf(out, "%sWaiting %s for agent in pane %s to finish (%s, %s).\n", w.label, now.Sub(w.started).Truncate(time.Second), pane, reason, activity)
}

func (w *agentWait) observe(out io.Writer, pane string, state paneState, screen string) {
	if state.InMode {
		w.captured = false
		w.changed = time.Time{}
		w.report(out, pane, "activity unknown in tmux mode, inspect pane")
		return
	}
	activity, output := inspectPRPaneScreen(screen)
	if w.captured && output != w.output {
		w.changed = time.Now()
	}
	w.captured, w.output = true, output
	if state.HasLastOutputTime {
		w.changed = state.LastOutputTime
	}
	reason := "waiting for input prompt, agent activity unknown"
	switch activity {
	case prPaneNeedsInput:
		reason = "needs human input, respond in this pane"
	case prPaneWorking:
		reason = "working, waiting for input prompt"
	}
	w.report(out, pane, reason)
}
