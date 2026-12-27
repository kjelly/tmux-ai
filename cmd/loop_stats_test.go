package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func runLoopStats(t *testing.T, args ...string) string {
	t.Helper()
	c := newLoopEntryCommand()
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&out)
	c.SetArgs(append([]string{"stats", "--since", "30d"}, args...))
	if err := c.Execute(); err != nil {
		t.Fatalf("%v %s", err, &out)
	}
	if strings.Contains(out.String(), "SECRET") {
		t.Fatal("leaked private data")
	}
	return out.String()
}

func TestLoopStatsBackground(t *testing.T) {
	dir := taskTestState(t)
	holdTaskServer(t, dir)
	t.Setenv("PATH", t.TempDir())
	saveTaskJob(t, dir, "0000000000000001", jobFailed, "issue-loop", []int{1, 2, 3}, &loopProgress{Index: 2, Item: 3, Pane: "SECRET", Results: map[int]loopItemResult{1: {PR: 11, Reason: "merged"}, 2: {PR: 12, Reason: "complete"}}})
	saveTaskJob(t, dir, "0000000000000002", jobRunning, "pr-loop", []int{20}, &loopProgress{Item: 20, Phase: "SECRET"})
	if err := os.WriteFile(filepath.Join(dir, "0000000000000001.log"), []byte("[1/3] Issue #1\n[1/3] Issue #1\nIssue #1 timing: finished issue elapsed=2m0s total=2m0s\nSECRET"), 0600); err != nil {
		t.Fatal(err)
	}
	var report loopStats
	data := runLoopStats(t, "--repo", "owner/repo", "--json")
	if err := json.Unmarshal([]byte(data), &report); err != nil || report.Decided != 3 || *report.Completion != 2.0/3 || report.Retries != 1 || report.Tasks[taskRunning] != 1 || *report.Stages["issue"].Median != 120 {
		t.Fatal(err, data)
	}
	out := runLoopStats(t, "--repo", "owner/repo")
	for _, s := range []string{"done=2", "failed=1", "running=1", "2/3", "task_retries=1", "issue 1 120 120 0"} {
		if !strings.Contains(out, s) {
			t.Errorf("missing %s in %s", s, out)
		}
	}
}

func TestLoopStatsHistory(t *testing.T) {
	dir := taskTestState(t)
	holdTaskServer(t, dir)
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	from, err := statsCutoff("30d", now)
	if err != nil || !from.Equal(now.AddDate(0, 0, -30)) {
		t.Fatal(from, err)
	}
	for i, id := range []string{"0000000000000010", "0000000000000011", "0000000000000012"} {
		saveTaskJob(t, dir, id, jobRunning, "pr-loop", []int{9}, &loopProgress{Item: 9})
		at := from.Add(time.Duration(i-1) * time.Second)
		path := loopJobPath(dir, id, ".progress.json")
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	root, err := draftReadyRoot()
	if err != nil {
		t.Fatal(err)
	}
	save := func(name string, rows any) {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		if err := saveLoopJSON(filepath.Join(path, reviewRoundsFile), rows); err != nil {
			t.Fatal(err)
		}
	}
	row := func(repo string, at time.Time, ms int) map[string]any {
		r := map[string]any{"time": at.Format(time.RFC3339Nano), "pr": 9, "outcome": "passed", "reason": "SECRET", "timing": map[string]int{"ci_wait_ms": ms}}
		if repo != "" {
			r["pr_url"] = "https://github.com/" + repo + "/pull/9"
		}
		return r
	}
	first := row("owner/repo", from, 10000)
	first["verdict_retries"] = 2
	last := row("owner/repo", now, 30000)
	missing := row("owner/repo", now, 0)
	missing["timing"] = map[string]int{"review_ms": 0}
	legacy := row("", now, 0)
	legacy["outcome"] = "needs_fix"
	legacy["reason"] = findingsChangedReason(9)
	save("a", []any{row("owner/repo", from.Add(-time.Nanosecond), 0), first, last, missing, row("owner/repo", now.Add(time.Nanosecond), 0), map[string]int{"pr": 9}})
	save("b", []any{row("else/repo", now, 1000)})
	save("c", []any{legacy})
	save("SECRET", "bad data")
	h, err := readLoopHistory()
	if err != nil || h.invalid != 2 || h.ledgers[2][0].Outcome != reviewFindingsChanged {
		t.Fatal(h.invalid, err)
	}
	w := historyWindow{from, now, ""}
	all := summarizeLoopHistory(h, w)
	if all.PRs != 2 || all.Rounds != 5 || all.UnknownRounds != 1 || all.Completion != nil || all.Tasks[taskRunning] != 2 {
		t.Fatalf("%+v", all)
	}
	w.repo = historyRepo("Owner/Repo")
	got := summarizeLoopHistory(h, w)
	ci := got.Stages["ci_wait"]
	review := got.Stages["review"]
	if got.Rounds != 3 || got.Retries != 0 || got.VerdictRetries != 2 || ci.Samples != 2 || ci.Unknown != 1 || *ci.Median != 20 || *ci.P90 != 30 || review.Samples != 1 || *review.Median != 0 || review.Unknown != 2 {
		t.Fatalf("%+v %+v %+v", got, ci, review)
	}
	var out bytes.Buffer
	if err := got.write(&out); err != nil || !strings.Contains(out.String(), "ci_wait 2 20 30 1") {
		t.Fatal(err, &out)
	}
}

func TestLoopStatsEmpty(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_STATE_HOME", root)
	out := runLoopStats(t, "--json")
	var report loopStats
	if err := json.Unmarshal([]byte(out), &report); err != nil || report.Completion != nil || !strings.Contains(out, "No matching") || !strings.Contains(out, "No confirmed") {
		t.Fatal(err, out)
	}
	if files, err := os.ReadDir(root); err != nil || len(files) > 0 {
		t.Fatal(files, err)
	}
}

func TestLoopStatsOfflineEntries(t *testing.T) {
	dir := taskTestState(t)
	t.Setenv("PATH", t.TempDir())
	for i, kind := range []string{"issue-loop", "pr-loop"} {
		id := []string{"0000000000000020", "0000000000000021"}[i]
		n := []int{1, 12}[i]
		pr := 11 + i
		saveTaskJob(t, dir, id, jobDone, kind, []int{n}, &loopProgress{Item: n, PR: pr, Results: map[int]loopItemResult{n: {PR: pr, Reason: "merged"}}})
		url := fmt.Sprintf("https://github.com/owner/repo/pull/%d", pr)
		gate, err := newDraftReadyGate(url, pr)
		if err != nil {
			t.Fatal(err)
		}
		r := reviewRound{PRURL: url, Outcome: reviewPassed, Reason: "SECRET", Timing: &reviewTiming{CIWaitMS: int64(10000 + i*20000), ReviewMS: 500}}
		if i == 0 {
			r.Dispatch = &draftDispatch{Issue: &issueDispatch{Number: n}}
		}
		if err := gate.recordReviewRound(r, io.Discard); err != nil {
			t.Fatal(err)
		}
		log := fmt.Sprintf("PR #%d timing: finished ready elapsed=3s total=10s\n", pr)
		if err := os.WriteFile(loopJobPath(dir, id, ".log"), []byte(log), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(loopJobPath(dir, "0000000000000022", ".job.json"), []byte("SECRET"), 0600); err != nil {
		t.Fatal(err)
	}
	data := runLoopStats(t, "--json")
	var s loopStats
	if err := json.Unmarshal([]byte(data), &s); err != nil || s.Invalid != 1 || s.Decided != 2 || s.Tasks[taskDone] != 2 || s.Rounds != 2 || s.PRs != 2 || s.Stages["ready"].Samples != 2 || *s.Stages["ci_wait"].Median != 20 {
		t.Fatal(err, data)
	}
	out := runLoopStats(t)
	for _, want := range []string{"done=2", "review_rounds=2", "ready 2 3 3 0", "ci_wait 2 20 30 0", "invalid_records=1"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s in %s", want, out)
		}
	}
}

func TestLoopStatsServerExited(t *testing.T) {
	dir := taskTestState(t)
	saveTaskJob(t, dir, "0000000000000030", jobRunning, "pr-loop", []int{5}, &loopProgress{Item: 5, Phase: "draft"})
	saveTaskJob(t, dir, "0000000000000031", jobStopping, "issue-loop", []int{6}, &loopProgress{Item: 6})
	saveTaskJob(t, dir, "0000000000000032", jobQueued, "pr-loop", []int{7}, nil)
	stats := func() loopStats {
		t.Helper()
		var s loopStats
		data := runLoopStats(t, "--json")
		if err := json.Unmarshal([]byte(data), &s); err != nil {
			t.Fatal(err, data)
		}
		return s
	}
	if s := stats(); s.Tasks[taskRunning] != 0 || s.Tasks[taskBlocked] != 2 || s.Tasks[taskQueued] != 1 || s.Completion != nil {
		t.Fatalf("server exited: %+v", s)
	}
	holdTaskServer(t, dir)
	if s := stats(); s.Tasks[taskRunning] != 2 || s.Tasks[taskQueued] != 1 {
		t.Fatalf("server running: %+v", s)
	}
}

// A tracking issue runs sub-issues that are not items of the job.
func TestLoopStatsTrackingStages(t *testing.T) {
	dir := taskTestState(t)
	id := "0000000000000040"
	saveTaskJob(t, dir, id, jobDone, "issue-loop", []int{1}, &loopProgress{Item: 1, Results: map[int]loopItemResult{1: {Reason: "tracking issue closed"}}})
	log := "[1/1] Issue #1\nIssue #2 timing: finished issue elapsed=1m0s total=1m0s\nPR #12 timing: finished draft elapsed=30s total=1m30s\n"
	if err := os.WriteFile(loopJobPath(dir, id, ".log"), []byte(log), 0600); err != nil {
		t.Fatal(err)
	}
	var s loopStats
	data := runLoopStats(t, "--json")
	if err := json.Unmarshal([]byte(data), &s); err != nil || s.Tasks[taskDone] != 1 || s.Retries != 0 || s.Stages["issue"].Samples != 1 || s.Stages["draft"].Samples != 1 {
		t.Fatal(err, data)
	}
}
