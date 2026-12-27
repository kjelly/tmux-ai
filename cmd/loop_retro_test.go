package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoopRetroIntervals(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	start := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	at := func(m int) time.Time { return start.Add(time.Duration(m) * time.Minute) }
	first := failureRound("a/b", 1, start, reviewNeedsFix)
	first.Round, first.Head, first.Base, first.Severity, first.Scope = 1, "a", "b", reviewMajor, reviewInScope
	second := first
	second.Round, second.Head, second.Time = 2, "c", at(35).Format(time.RFC3339)
	second.Dispatch = &draftDispatch{Started: at(5).Format(time.RFC3339), Issue: &issueDispatch{Number: 7}}
	second.Timing = &reviewTiming{ObservedFrom: at(8).Format(time.RFC3339), Resumed: true, CIWaitMS: 60000, ReviewStarted: at(20).Format(time.RFC3339), ReviewMS: 720000}
	last := failureRound("a/b", 1, at(60), reviewPassed)
	last.Round, last.Head, last.Base = 3, "c", "d"
	saveFailureLedger(t, "a", first, second, last)
	saveFailureLedger(t, "b", failureRound("a/b", 2, at(5), reviewPassed))
	s := readRetroTest(t, historyWindow{start, at(60), ""})
	if s.Rounds != 4 || s.Outcomes["passed"] != 2 || len(s.Cases) != 2 || *s.Cases[0].Interval != 2100 || *s.Cases[1].Interval != 1500 || s.Cases[1].Version != "base" || s.Cases[1].Review != nil {
		t.Fatalf("%+v", s)
	}
	if g := s.Transitions[0]; g.Name != "rejected" || g.Versions["head"] != 1 || g.Samples != 1 || *g.Total != 2100 || *g.Median != 2100 || g.TimeRank != 1 {
		t.Fatal(g)
	}
	if g := s.Classes[0]; g.Name != "major/in_scope" || *g.Median != 1800 || *g.Total != 3600 {
		t.Fatal(g)
	}
	for name, want := range map[string]float64{"to_dispatch": 300, "after_dispatch": 1800, "unobserved": 480, "ci_wait": 60, "review": 720} {
		d := s.Stages[name]
		if d.Samples != 1 || d.Unknown != 1 || *d.Total != want {
			t.Fatal(name, d)
		}
	}
	// A later result beyond the window still terminates the selected pair.
	s = readRetroTest(t, historyWindow{at(35), at(40), ""})
	if s.Rounds != 1 || *s.Cases[0].Interval != 1500 {
		t.Fatal(s)
	}
}

func readRetroTest(t *testing.T, w historyWindow) retroReport {
	t.Helper()
	h, err := readReviewHistory()
	if err != nil {
		t.Fatal(err)
	}
	return summarizeRetro(h, w)
}

func TestLoopRetroOffline(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_STATE_HOME", root)
	t.Setenv("PATH", t.TempDir())
	run := func(args ...string) string {
		c := newLoopEntryCommand()
		var b bytes.Buffer
		c.SetOut(&b)
		c.SetErr(&b)
		c.SetArgs(append([]string{"retro"}, args...))
		if err := c.Execute(); err != nil || strings.Contains(b.String(), "SECRET") || strings.Contains(b.String(), root) {
			t.Fatal(err, b.String())
		}
		return b.String()
	}
	run()
	if files, err := os.ReadDir(root); err != nil || len(files) != 0 {
		t.Fatal(files, err)
	}
	start := time.Now().UTC().Add(-3 * time.Hour)
	r := failureRound("a/b", 9, start, reviewNeedsFix)
	r.Round, r.Escalated, r.Severity, r.Scope = 12, true, "SECRET", "SECRET"
	other := failureRound("a/c", 9, start.Add(time.Minute), reviewPassed)
	saveFailureLedger(t, "SECRET", r, other)
	old := failureRound("", 9, start, reviewNeedsFix)
	old.ReviewerRejected = false
	changed := old
	changed.Reason = findingsChangedReason(9)
	saveFailureLedger(t, "legacy", old, changed)
	for i, outcome := range []reviewOutcome{reviewAborted, reviewAborted, reviewRevisionChanged} {
		end := failureRound("a/b", 9, start.Add([]time.Duration{time.Minute, 3 * time.Minute, time.Hour}[i]), outcome)
		saveFailureLedger(t, string(rune('a'+i)), failureRound("a/b", 9, start, reviewNeedsFix), end)
	}
	saveFailureLedger(t, "broken")
	dir, _ := draftReadyRoot()
	if err := os.WriteFile(filepath.Join(dir, "broken", reviewRoundsFile), []byte("{SECRET"), 0600); err != nil {
		t.Fatal(err)
	}
	data := run("--json")
	if data != run("--json") {
		t.Fatal("unstable report")
	}
	var s retroReport
	if err := json.Unmarshal([]byte(data), &s); err != nil {
		t.Fatal(err)
	}
	if s.Invalid != 1 || s.Escalated != 1 || s.Trimmed != 1 || s.UnknownRepo != 2 || s.Outcomes["needs_fix"] != 1 || s.Outcomes["findings_changed"] != 1 || s.Outcomes["rejected"] != 4 || s.Cases[0].Next != "unknown" || s.Cases[0].Interval != nil {
		t.Fatal(data)
	}
	if g := s.Transitions[0]; g.Name != "aborted" || g.Count != 2 || g.TimeRank != 2 || *g.Median != 120 || *g.Total != 240 || s.Transitions[1].TimeRank != 1 {
		t.Fatal(data)
	}
	if got := run("--repo", "A/B", "--since", "1d"); !strings.Contains(got, "rounds=7 unknown_repo_rounds=2") || !strings.Contains(got, "aborted 2 2 0 240 120 2") || strings.Contains(got, "findings_changed") {
		t.Fatal(got)
	}
}

func TestLoopRetroIncompleteTiming(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	start := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	r := failureRound("a/b", 1, start, reviewNeedsFix)
	end := failureRound("a/b", 1, start.Add(time.Hour), reviewPassed)
	end.Dispatch = &draftDispatch{Started: "2026-12-10T09:00:00Z"}
	end.Timing = &reviewTiming{Resumed: true, ObservedFrom: "2026-12-10T09:59:00Z", ReviewStarted: "2026-12-10T10:30:00Z"}
	saveFailureLedger(t, "overlap", r, end)
	saveFailureLedger(t, "reversed", r, failureRound("a/b", 1, start.Add(-time.Minute), reviewPassed))
	saveFailureLedger(t, "terminal", r)
	saveFailureLedger(t, "partial", r, end)
	dir, _ := draftReadyRoot()
	path := filepath.Join(dir, "partial", reviewRoundsFile)
	if err := saveLoopJSON(path, []any{r, map[string]any{"pr": 1, "pr_url": r.PRURL, "outcome": "passed", "time": end.Time, "timing": map[string]any{"observed_from": r.Time, "review_started": end.Timing.ReviewStarted, "ci_wait_ms": 0}}}); err != nil {
		t.Fatal(err)
	}
	s := readRetroTest(t, historyWindow{start, start.Add(time.Hour), ""})
	if len(s.Cases) != 4 || s.Stages["review"].Unknown != 4 || s.Stages["ci_wait"].Samples != 1 || *s.Stages["ci_wait"].Total != 0 || s.Stages["to_dispatch"].Unknown != 4 || s.Cases[1].Resumed != nil || s.Cases[2].Interval != nil || s.Cases[3].Next != "unknown" {
		t.Fatal(s)
	}
}

func TestLoopRetroParallelTakeovers(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	start := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	for i, entry := range []string{"issue-loop", "pr-loop"} {
		at := start
		timer := loopTiming{out: &bytes.Buffer{}, now: func() time.Time { return at }}
		dispatch := &draftDispatch{Started: start.Add(time.Minute).Format(time.RFC3339)}
		if entry == "issue-loop" {
			timer.beginIssue(7)
			dispatch.Issue = &issueDispatch{Number: 7, Started: start.Format(time.RFC3339)}
		}
		timer.beginPR(i + 1)
		at = start.Add(2 * time.Minute)
		timer.resume(dispatch)
		timer.enter("CI wait")
		at = start.Add(10 * time.Minute)
		timer.resume(dispatch)
		timer.enter("CI wait")
		at = at.Add(time.Minute)
		timer.enter("review")
		at = at.Add(2 * time.Minute)
		end := failureRound("a/b", i+1, at, reviewPassed)
		end.Dispatch, end.Timing = dispatch, timer.finishReview()
		saveFailureLedger(t, entry, failureRound("a/b", i+1, start, reviewNeedsFix), end)
	}
	s := readRetroTest(t, historyWindow{start, start.Add(time.Hour), ""})
	if s.Resumed != 2 || s.Escalated != 0 || *s.Stages["unobserved"].Total != 1200 || *s.Stages["ci_wait"].Total != 120 || *s.Stages["review"].Total != 240 || *s.Transitions[0].Total != 1560 {
		t.Fatal(s)
	}
}

// An uninterrupted runner observes from the previous review's return, before
// that round is saved, so it has a measured zero gap rather than an unknown one.
func TestLoopRetroContinuousObservation(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	start := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	at := start.Add(-10 * time.Minute)
	timer := loopTiming{out: &bytes.Buffer{}, now: func() time.Time { return at }}
	timer.beginPR(1)
	timer.enter("review")
	at = start.Add(-3 * time.Minute)
	timer.finishReview()
	at = start.Add(5 * time.Minute)
	timer.enter("CI wait")
	at = at.Add(time.Minute)
	timer.enter("review")
	at = at.Add(2 * time.Minute)
	end := failureRound("a/b", 1, at, reviewPassed)
	end.Timing = timer.finishReview()
	saveFailureLedger(t, "a", failureRound("a/b", 1, start, reviewNeedsFix), end)
	s := readRetroTest(t, historyWindow{start, at, ""})
	for name, want := range map[string]float64{"unobserved": 0, "ci_wait": 60, "review": 120} {
		if d := s.Stages[name]; d.Samples != 1 || *d.Total != want {
			t.Fatal(name, d)
		}
	}
}
