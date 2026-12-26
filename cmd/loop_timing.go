package cmd

import (
	"context"
	"fmt"
	"io"
	"time"
)

// One observer per item, driven synchronously by the runner's existing polls.
// Its clock and output never participate in deadlines or handoff decisions.
type loopTiming struct {
	out                io.Writer
	item               string
	now                func() time.Time
	start, since, last time.Time
	stage              string
}

type timingKey struct{}

func withLoopTiming(ctx context.Context, out io.Writer, dryRun bool) context.Context {
	if dryRun {
		return ctx
	}
	return context.WithValue(ctx, timingKey{}, &loopTiming{out: out, now: time.Now})
}

func (t *loopTiming) beginIssue(number int) {
	if t == nil {
		return
	}
	t.item = fmt.Sprintf("Issue #%d", number)
	t.start = t.now()
	t.enter("issue")
}

func (t *loopTiming) beginPR(number int) {
	if t == nil {
		return
	}
	t.item = fmt.Sprintf("PR #%d", number)
	if t.start.IsZero() {
		t.start = t.now()
	}
}

func timingFor(ctx context.Context) *loopTiming {
	t, _ := ctx.Value(timingKey{}).(*loopTiming)
	return t
}

func elapsed(start, end time.Time) string {
	if start.IsZero() || end.Before(start) {
		return "unknown"
	}
	return end.Sub(start).Truncate(time.Second).String()
}

func (t *loopTiming) report(event string, at time.Time) {
	fmt.Fprintf(t.out, "%s timing: %s %s elapsed=%s total=%s\n", t.item, event, t.stage, elapsed(t.since, at), elapsed(t.start, at))
	t.last = at
}

func (t *loopTiming) poll() {
	if t == nil || t.stage == "" {
		return
	}
	if at := t.now(); at.Sub(t.last) >= time.Minute {
		t.report("current", at)
	}
}

func (t *loopTiming) enter(stage string) {
	if t == nil || stage == t.stage {
		return
	}
	at := t.now()
	if t.stage != "" {
		t.report("finished", at)
	}
	t.stage, t.since = stage, at
	if stage != "" {
		t.report("current", at)
	}
}

// Receipt timestamps identify dispatch, not the start of a CI wait or
// reviewer. Never add earlier rounds to wall time, even after takeover.
func (t *loopTiming) resume(d *draftDispatch) {
	if t == nil {
		return
	}
	at := t.now()
	t.start, t.since = time.Time{}, time.Time{}
	if d != nil {
		t.start, _ = time.Parse(time.RFC3339, d.Started)
		if t.start.After(at) {
			t.start = time.Time{}
		}
		if d.Issue != nil {
			issue, _ := time.Parse(time.RFC3339, d.Issue.Started)
			if issue.After(t.start) {
				issue = time.Time{}
			}
			t.start = issue
		}
	}
	t.stage = "draft (resumed)"
	t.report("current", at)
}

func (r reviewRound) reportTiming(out io.Writer) {
	fmt.Fprintf(out, "PR #%d timing: round=%d HEAD=%s base=%s review=%s outcome=%s\n", r.PR, r.Round, r.Head, r.Base, r.reviewElapsed, r.Outcome)
}
