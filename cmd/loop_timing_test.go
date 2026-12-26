package cmd

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoopTiming(t *testing.T) {
	for _, entry := range []string{"issue-loop", "pr-loop"} {
		t.Run(entry, func(t *testing.T) {
			var out bytes.Buffer
			ctx := withLoopTiming(t.Context(), &out, false)
			timer := timingFor(ctx)
			at := time.Unix(1000, 0)
			timer.now = func() time.Time { return at }
			advance := func(minutes int) { at = at.Add(time.Duration(minutes) * time.Minute) }
			if entry == "issue-loop" {
				timer.beginIssue(12)
				advance(10)
				t.Setenv("DRAFT_WAIT_HANG", "0")
				loop, ex, _ := newDraftWaitFixture(t, draftWaitGH)
				pr, err := loop.waitForDraftPR(ctx, 12, &managedPRAgents{executor: ex}, "%1", filepath.Join(t.TempDir(), "blocker"))
				if err != nil || pr.Number != 40 {
					t.Fatalf("handoff = %+v, %v", pr, err)
				}
				advance(1)
			}
			timer.beginPR(40)
			phases := []prPhase{prDraft, prDraft, prReady, prMerged}
			query := func(context.Context, string, int) (prPhase, error) {
				p := phases[0]
				phases = phases[1:]
				return p, nil
			}
			check := func(ctx context.Context, phase prPhase) (string, error) {
				if phase == prDraft {
					if len(phases) == 3 {
						advance(2)
						timingFor(ctx).enter("CI wait")
					} else {
						advance(2)
						timingFor(ctx).enter("draft")
						advance(1)
						timer.enter("candidate")
						advance(1)
						timer.enter("review HEAD=a base=b")
						advance(4)
						timer.enter("ready")
					}
				}
				return "", nil
			}
			wait := func(context.Context, time.Duration) error { advance(1); return nil }
			send := func(context.Context, prPhase, string) error { return nil }
			o := prLoopOptions{Number: 40, StablePolls: 1, MaxActions: 2}
			if err := runPRLoop(ctx, o, query, send, nil, check, nil, nil, wait, timer.now, &out); err != nil {
				t.Fatal(err)
			}
			total := "13m0s"
			if entry == "issue-loop" {
				total = "24m0s"
				if !strings.Contains(out.String(), "Issue #12 timing: finished issue elapsed=10m0s") {
					t.Fatal(out.String())
				}
			} else if strings.Contains(out.String(), "Issue") {
				t.Fatal(out.String())
			}
			for _, want := range []string{"finished draft elapsed=2m0s", "finished CI wait elapsed=3m0s", "finished candidate elapsed=1m0s", "finished review HEAD=a base=b elapsed=4m0s", "current ready elapsed=1m0s", "finished ready elapsed=2m0s total=" + total} {
				if !strings.Contains(out.String(), want) {
					t.Fatalf("missing %q in %s", want, out.String())
				}
			}
		})
	}
}

func TestLoopTimingResume(t *testing.T) {
	var out bytes.Buffer
	at := time.Unix(3600, 0)
	timer := &loopTiming{out: &out, now: func() time.Time { return at }}
	timer.beginPR(40)
	dispatch := &draftDispatch{Started: time.Unix(2400, 0).UTC().Format(time.RFC3339), Issue: &issueDispatch{Started: time.Unix(0, 0).UTC().Format(time.RFC3339)}}
	timer.resume(dispatch)
	timer.resume(dispatch)
	at = at.Add(time.Minute)
	timer.poll()
	if !strings.Contains(out.String(), "elapsed=unknown total=1h1m0s") {
		t.Fatal(out.String())
	}
	for _, d := range []*draftDispatch{nil, {Started: "bad"}, {Started: at.Add(time.Hour).Format(time.RFC3339)}, {Started: dispatch.Started, Issue: &issueDispatch{Started: at.Format(time.RFC3339)}}} {
		out.Reset()
		timer.resume(d)
		if !strings.Contains(out.String(), "elapsed=unknown total=unknown") {
			t.Fatal(out.String())
		}
	}
}
