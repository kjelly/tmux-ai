package cmd

import (
	"bytes"
	"context"
	"fmt"
	"os"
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
						first := timer.since
						if got := timer.finishReview(); got == nil || got.CIWaitMS != 180000 || got.ReviewMS != 240000 || got.Resumed {
							t.Fatalf("first review timing = %+v", got)
						}
						reviewRound{PR: 40, Round: 1, Head: "a", Base: "b", reviewElapsed: elapsed(first, at), Outcome: reviewNeedsFix}.reportTiming(&out)
						timer.enter("review HEAD=c base=d")
						advance(3)
						second := timer.since
						if got := timer.finishReview(); got == nil || got.CIWaitMS != 0 || got.ReviewMS != 180000 || got.Resumed {
							t.Fatalf("second review timing = %+v", got)
						}
						reviewRound{PR: 40, Round: 2, Head: "c", Base: "d", reviewElapsed: elapsed(second, at), Outcome: reviewPassed}.reportTiming(&out)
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
			total := "16m0s"
			if entry == "issue-loop" {
				total = "27m0s"
				if strings.Count(out.String(), "Issue #12 timing: finished issue elapsed=10m0s") != 1 || strings.Count(out.String(), "finished handoff elapsed=1m0s total=11m0s") != 1 {
					t.Fatal(out.String())
				}
			} else if strings.Contains(out.String(), "Issue") {
				t.Fatal(out.String())
			}
			for _, want := range []string{
				"finished draft elapsed=2m0s",
				"finished CI wait elapsed=3m0s",
				"finished draft elapsed=1m0s",
				"finished candidate elapsed=1m0s",
				"finished review HEAD=a base=b elapsed=4m0s",
				"round=1 HEAD=a base=b review=4m0s outcome=needs_fix",
				"finished review HEAD=c base=d elapsed=3m0s",
				"round=2 HEAD=c base=d review=3m0s outcome=passed",
				"current ready elapsed=0s",
				"finished ready elapsed=2m0s total=" + total,
			} {
				if strings.Count(out.String(), want) != 1 {
					t.Fatalf("expected one %q in %s", want, out.String())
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
	at = at.Add(10 * time.Minute)
	timer.poll()
	if !strings.Contains(out.String(), "elapsed=unknown total=1h10m0s") {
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

func TestLoopTimingLongWait(t *testing.T) {
	for _, stage := range []string{"issue", "draft"} {
		t.Run(stage, func(t *testing.T) {
			var log bytes.Buffer
			at := time.Unix(1000, 0)
			timer := timingFor(withLoopTiming(t.Context(), &foregroundOutput{out: &log}, false))
			timer.now = func() time.Time { return at }
			if stage == "issue" {
				timer.beginIssue(12)
			} else {
				timer.beginPR(40)
				timer.enter(stage)
			}
			for range 39 {
				at = at.Add(time.Minute)
				timer.poll()
			}
			if strings.ContainsAny(log.String(), "\r\x1b") || strings.Count(log.String(), "\n") != 4 {
				t.Fatalf("expected start and three summaries, got %d lines", strings.Count(log.String(), "\n"))
			}
			for _, elapsed := range []string{"0s", "10m0s", "20m0s", "30m0s"} {
				if !strings.Contains(log.String(), "current "+stage+" elapsed="+elapsed+" total="+elapsed+"\n") {
					t.Fatal(log.String())
				}
			}
		})
	}
}

func TestLoopTimingTerminal(t *testing.T) {
	const erase = "\r\x1b[2K"
	for _, stage := range []string{"issue", "draft"} {
		t.Run(stage, func(t *testing.T) {
			var screen bytes.Buffer
			width := 80
			out := &foregroundOutput{out: &loopOutput{out: &screen}, terminal: &screen, width: func() int { return width }}
			ctx := withLoopTiming(t.Context(), out, false)
			timer := timingFor(ctx)
			at := time.Unix(1000, 0)
			timer.now = func() time.Time { return at }
			if stage == "issue" {
				timer.beginIssue(12)
			} else {
				timer.beginPR(40)
				timer.enter(stage)
			}
			screen.Reset()
			for minute := 1; minute <= 39; minute++ {
				at = at.Add(time.Minute)
				timer.poll()
				want := fmt.Sprintf("%s %dm0s | %s | total=%dm0s", stage, minute, timer.item, minute)
				if minute > 1 {
					want = erase + want
				}
				if screen.String() != want {
					t.Fatalf("poll %d: %q", minute, screen.String())
				}
				screen.Reset()
				if minute == 20 {
					for _, msg := range []string{"retrying in 1s", "Warning: check", "pane output\nsecond line"} {
						fmt.Fprintln(out, msg)
						got := screen.String()
						if !strings.HasPrefix(got, erase) || !strings.HasSuffix(got, "\n"+strings.TrimPrefix(want, erase)) || strings.Count(got, strings.ReplaceAll(msg, "\n", "\n  ")) != 1 {
							t.Fatalf("event: %q", got)
						}
						screen.Reset()
					}
				}
			}
			width = 14
			timer.poll()
			if screen.String() != erase+stage+" 39m0s |" {
				t.Fatalf("narrow display: %q", screen.String())
			}
			screen.Reset()
			fmt.Fprint(out, "\a")
			if screen.String() != erase+"\a"+stage+" 39m0s |" {
				t.Fatalf("bell: %q", screen.String())
			}
			screen.Reset()
			fmt.Fprint(out, "part")
			timer.poll()
			fmt.Fprintln(out, "ial")
			if screen.String() != erase+"partial\n"+stage+" 39m0s |" {
				t.Fatalf("split event: %q", screen.String())
			}
			screen.Reset()
			timer.enter("")
			if !strings.HasPrefix(screen.String(), erase) || !strings.HasSuffix(screen.String(), "\n") || strings.Count(screen.String(), "finished "+stage) != 1 {
				t.Fatalf("finish: %q", screen.String())
			}
		})
	}
}

func TestForegroundOutputTerminal(t *testing.T) {
	terminal, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Skip(err)
	}
	defer terminal.Close()
	for _, tc := range []struct {
		term, noColor string
		want          bool
	}{{"tmux-256color", "", true}, {"tmux-256color", "1", true}, {"dumb", "", false}, {"", "", false}} {
		t.Setenv("TERM", tc.term)
		t.Setenv("NO_COLOR", tc.noColor)
		if got := newForegroundOutput(newLoopOutput(terminal)).terminal != nil; got != tc.want {
			t.Errorf("TERM=%q NO_COLOR=%q: got %v", tc.term, tc.noColor, got)
		}
	}
}

func TestLoopTimingTerminalExit(t *testing.T) {
	for _, failure := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(failure.Error(), func(t *testing.T) {
			var screen bytes.Buffer
			out := &foregroundOutput{out: &screen, terminal: &screen, width: func() int { return 80 }}
			ctx := withLoopTiming(t.Context(), out, false)
			timingFor(ctx).beginPR(40)
			query := func(context.Context, string, int) (prPhase, error) { return prDraft, nil }
			wait := func(context.Context, time.Duration) error { return failure }
			err := runPRLoop(ctx, prLoopOptions{Number: 40, Observe: true, StablePolls: 1}, query, nil, nil, nil, nil, nil, wait, time.Now, out)
			fmt.Fprintln(out, "prompt")
			if err != failure || !strings.HasSuffix(screen.String(), "\r\x1b[2Kprompt\n") {
				t.Fatalf("exit: %v, %q", err, screen.String())
			}
		})
	}
}

func TestReviewTimingInvalidClock(t *testing.T) {
	at := time.Unix(1000, 0)
	timer := &loopTiming{out: &bytes.Buffer{}, now: func() time.Time { return at }}
	timer.beginPR(40)
	timer.enter("review")
	at = at.Add(-time.Second)
	if got := timer.finishReview(); got != nil {
		t.Fatalf("backwards clock recorded %+v", got)
	}
}
