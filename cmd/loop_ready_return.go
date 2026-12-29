package cmd

import (
	"fmt"
	"io"
	"strings"
	"time"
)

// A Ready return is a runner observation, never a review round. Keep only
// bounded classification and revision evidence, never the agent's finding.
type readyReturn struct {
	At     time.Time `json:"time"`
	PR     int       `json:"pr"`
	Issue  int       `json:"issue,omitempty"`
	Repo   string    `json:"repo,omitempty"`
	Source string    `json:"source"`
	Head   string    `json:"head_sha,omitempty"`
	Base   string    `json:"base_sha,omitempty"`
	readyReturnDetails
}

type readyReturnDetails struct {
	Reason   string   `json:"reason"`
	LiveHead string   `json:"live_head_sha,omitempty"`
	LiveBase string   `json:"live_base_sha,omitempty"`
	Ready    *float64 `json:"to_ready_seconds"`
	Merged   *float64 `json:"to_merged_seconds"`
}

// The first Draft poll can revoke the approval before the stability
// threshold is reached. Keep its pin through subsequent polls.
func (t *loopTiming) observeDraftReturn(a *draftReadyApproval, rev genericPRRevision) {
	if t == nil {
		return
	}
	e := &t.pendingReturn
	if a != nil && !a.AwaitingReadyVerification {
		e.Head, e.Base = a.Head, a.Base
	}
	e.LiveBase = rev.base
	e.LiveHead = rev.head
	if e.Head != "" && rev.head != "" && e.Head != rev.head {
		e.Source, e.Reason = "revision", "head_changed"
	}
}

func (t *loopTiming) confirmReturn(task *genericPRTask) {
	if t == nil {
		return
	}
	e := &t.pendingReturn
	if e.Head != "" && e.Head != task.repair.Head {
		return
	}
	e.Head = task.repair.Head
	e.Source, e.Reason = "ready_agent", "repair"
	if task.baseRefreshOnly || (strings.HasPrefix(task.repair.Reason, "base_changed:") && e.Base != "" && e.LiveBase != "" && e.Base != e.LiveBase) {
		e.Reason = "base_changed"
	}
}

// Only pair endpoints from this invocation. A stopped runner leaves
// unknown times even if a different attempt later merges the same PR.
func (t *loopTiming) recordPhase(o prLoopOptions, phase, previous prPhase, at time.Time) {
	if t == nil {
		return
	}
	var events *[]readyReturn
	var issue int
	if f := t.history; f != nil {
		events, issue = &f.Returns, f.Issue
	} else if p := o.jobProgress; p != nil {
		events = &p.Returns
		issue = t.issueNumber
	} else {
		return
	}
	switch phase {
	case prDraft:
		if previous != prReady && previous != prQueued {
			return
		}
		e := t.pendingReturn
		e.At, e.PR, e.Issue = at, o.Number, issue
		if e.Source == "" {
			e.Source, e.Reason = "runner", "unknown"
		}
		*events = append(*events, e)
		t.returnCount++
	case prReady, prMerged:
		for i := len(*events) - t.returnCount; i < len(*events); i++ {
			e := &(*events)[i]
			if at.Before(e.At) {
				continue
			}
			seconds := at.Sub(e.At).Seconds()
			if phase == prReady && e.Ready == nil {
				e.Ready = &seconds
			}
			if phase == prMerged && (e.Ready == nil || seconds >= *e.Ready) {
				e.Merged = &seconds
			}
		}
	default:
		return
	}
	t.pendingReturn = readyReturn{}
	// Foreground history is saved atomically with the stage or terminal result.
	if t.returnCount > 0 && t.history == nil && o.saveJobProgress != nil {
		_ = o.saveJobProgress()
	}
}

func (h loopHistory) readyReturns(w historyWindow) []readyReturn {
	rows := []readyReturn{}
	add := func(repo string, events []readyReturn) {
		if !failureRepoPattern.MatchString(repo) {
			repo = ""
		}
		if w.repo != "" && repo != w.repo {
			return
		}
		for _, e := range events {
			if e.PR <= 0 || e.At.IsZero() || (!w.through.IsZero() && !w.includes(e.At)) {
				continue
			}
			e.Repo = repo
			e.LiveHead = timelineVersion(e.LiveHead)
			e.Head, e.Base, e.LiveBase = timelineVersion(e.Head), timelineVersion(e.Base), timelineVersion(e.LiveBase)
			switch e.Source + "/" + e.Reason {
			case "revision/head_changed", "ready_agent/repair", "ready_agent/base_changed":
			default:
				e.Source, e.Reason = "runner", "unknown"
			}
			rows = append(rows, e)
		}
	}
	for _, f := range h.foreground {
		add(f.Repo, f.Returns)
	}
	for _, j := range h.jobs {
		add(j.repo, j.progress.Returns)
	}
	return rows
}

func (e readyReturnDetails) write(out io.Writer) {
	fmt.Fprintf(out, " reason=%s live_head=%s live_base=%s to_ready_seconds=%s to_merged_seconds=%s", e.Reason, orDash(e.LiveHead), orDash(e.LiveBase), statsValue(e.Ready), statsValue(e.Merged))
}

func writeReadyReturns(out io.Writer, rows []readyReturn) {
	fmt.Fprintf(out, "ready_returns=%d\n", len(rows))
	for _, e := range rows {
		fmt.Fprintf(out, "%s %s pr=%d source=%s head=%s base=%s", e.At.Format(time.RFC3339Nano), orDash(e.Repo), e.PR, e.Source, orDash(e.Head), orDash(e.Base))
		e.write(out)
		fmt.Fprintln(out)
	}
}
