package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/llmore/tmux-ai/internal/agentsession"
)

func runTimeline(t *testing.T, args ...string) string {
	t.Helper()
	c := newLoopEntryCommand()
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&out)
	c.SetArgs(append([]string{"timeline", "--pr", "196"}, args...))
	if err := c.Execute(); err != nil {
		t.Fatal(err, &out)
	}
	if strings.Contains(out.String(), "SECRET") {
		t.Fatal("private data in report")
	}
	return out.String()
}

func TestLoopTimelineEmpty(t *testing.T) {
	taskTestState(t)
	t.Setenv("PATH", t.TempDir())
	if out := runTimeline(t); !strings.Contains(out, "no_data") {
		t.Fatal(out)
	}
}

func timelineLedger(t *testing.T, name string, rows ...reviewRound) {
	t.Helper()
	root, err := draftReadyRoot()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := saveLoopJSON(filepath.Join(dir, reviewRoundsFile), rows); err != nil {
		t.Fatal(err)
	}
}

func TestLoopTimelineHandoff(t *testing.T) {
	dir := taskTestState(t)
	const id = "0000000000000001"
	saveTaskJob(t, dir, id, jobDone, "issue-loop", []int{7}, &loopProgress{Results: map[int]loopItemResult{7: {PR: 196, Reason: "merged"}}})
	a, err := agentsession.Create("SECRET", "/SECRET", "SECRET")
	if err != nil {
		t.Fatal(err)
	}
	a.JobID, a.Item, a.Phase = id, 7, "issue"
	a.StartedAt = time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)
	if err := a.Save(); err != nil {
		t.Fatal(err)
	}
	i := &issueDispatch{Number: 7, Head: "aaa", Started: "2026-01-01T09:01:00Z", SubmittedHead: "bbb"}
	first := reviewRound{PR: 196, PRURL: "https://github.com/owner/repo/pull/196", Round: 1, Head: "ccc", Base: "abc", Outcome: reviewNeedsFix, ReviewerRejected: true, Reason: "SECRET", Time: "2026-01-01T10:00:00Z", Timing: &reviewTiming{CIWaitMS: 12345}, Dispatch: &draftDispatch{Started: "2026-01-01T09:30:00Z", Head: "bbb", Base: "abc", Issue: i}}
	second := first
	second.Round, second.Time, second.Outcome, second.Head = 2, "2026-01-01T10:35:00Z", reviewPassed, "ddd"
	second.Dispatch = &draftDispatch{Started: "2026-01-01T10:05:00Z", Head: "ccc", Base: "abc", Issue: i}
	second.Timing = &reviewTiming{ReviewStarted: "2026-01-01T10:30:00Z"}
	timelineLedger(t, "SECRET", first, second)
	t.Setenv("PATH", t.TempDir())
	if out := runTimeline(t); strings.Contains(out, "Agent history") {
		t.Fatal(out)
	}
	damaged := filepath.Join(filepath.Dir(a.Dir()), "20260101T100000-00000000")
	if err := os.Mkdir(damaged, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(damaged, "record.json"), []byte("SECRET"), 0600); err != nil {
		t.Fatal(err)
	}
	out := runTimeline(t)
	for _, want := range []string{"Agent history unavailable or incomplete.", "issue_launch", "draft_found", "interval_seconds=300", "interval_seconds=1800", "ci_wait_ms=12345", "result=merged", "head=ddd base=abc", "result=needs_fix"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s in %s", want, out)
		}
	}
	var r timelineReport
	data := runTimeline(t, "--json")
	if err := json.Unmarshal([]byte(data), &r); err != nil {
		t.Fatal(err)
	}
	var events []string
	for _, e := range r.Events {
		events = append(events, e.Event)
	}
	if strings.Join(events, ",") != "issue_launch,issue_dispatch,draft_dispatch,review,draft_dispatch,review_started,review,draft_found,task" || *r.Events[4].Gap != 300 || *r.Events[6].Gap != 1800 || *r.Events[3].CI != 12345 {
		t.Fatal(data)
	}
}

func TestLoopTimelineDirect(t *testing.T) {
	dir := taskTestState(t)
	saveTaskJob(t, dir, "0000000000000002", jobDone, "pr-loop", []int{196}, &loopProgress{Results: map[int]loopItemResult{196: {Reason: "complete"}}})
	row := reviewRound{PR: 196, PRURL: "https://github.com/owner/repo/pull/196", Round: 5, Time: "2026-01-01T10:00:00Z", Outcome: reviewAborted, Dispatch: &draftDispatch{Started: "2026-01-01T09:05:00Z"}}
	next := row
	next.Round, next.Time, next.Outcome = 6, "2026-01-01T11:00:00Z", reviewPassed
	next.Timing = &reviewTiming{Resumed: true, ObservedFrom: "2026-01-01T10:55:00Z"}
	old := row
	old.Round, old.Time, old.Dispatch, old.Outcome = 8, "", nil, reviewRevisionChanged
	timelineLedger(t, "direct", row, next, old)
	t.Setenv("PATH", t.TempDir())
	out := runTimeline(t)
	if strings.Count(out, "draft_dispatch") != 1 || strings.Contains(out, "issue") || strings.Contains(out, "merged") || strings.Contains(out, "interval_seconds=3600") {
		t.Fatal(out)
	}
	for _, want := range []string{"unobserved=true", "trimmed", "Unknown times", "revision_changed", "missing dispatch", "result=passed"} {
		if !strings.Contains(out, want) {
			t.Fatal(out)
		}
	}
	other := row
	other.PRURL, other.Head = "https://github.com/other/repo/pull/196", "badbad"
	timelineLedger(t, "other", other)
	other.PRURL = ""
	timelineLedger(t, "legacy", other)
	c := newLoopEntryCommand()
	c.SetArgs([]string{"timeline", "--pr", "196"})
	c.SetErr(&bytes.Buffer{})
	c.SetOut(&bytes.Buffer{})
	if err := c.Execute(); err == nil || !strings.Contains(err.Error(), "--repo") {
		t.Fatal(err)
	}
	data := runTimeline(t, "--repo", "Owner/Repo", "--json")
	if strings.Contains(data, "badbad") || !strings.Contains(data, "unknown repository") || !strings.Contains(data, "passed") {
		t.Fatal(data)
	}
}

func timelineQuery(t *testing.T, args ...string) (string, error) {
	t.Helper()
	c := newLoopEntryCommand()
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&out)
	c.SetArgs(append([]string{"timeline"}, args...))
	err := c.Execute()
	if strings.Contains(out.String(), "SECRET") {
		t.Fatal("private data in report")
	}
	return out.String(), err
}

func TestLoopTimelineBeforeReview(t *testing.T) {
	dir := taskTestState(t)
	t.Setenv("PATH", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	now := time.Now().UTC()
	f := foregroundItem{Token: "0000000000000001", Repo: "github.com/owner/repo", Issue: 416, PR: 196, Started: now, State: taskCancelled, dir: filepath.Join(dir, "foreground")}
	if err := os.Mkdir(f.dir, 0700); err != nil {
		t.Fatal(err)
	}
	f.save(now.Add(time.Minute))
	g, _ := newDraftReadyGate("https://github.com/owner/repo/pull/196", 196)
	if err := os.MkdirAll(g.dir, 0700); err != nil {
		t.Fatal(err)
	}
	task := filepath.Join(os.TempDir(), "tmux-ai-pr-task-123")
	if err := os.Mkdir(task, 0700); err != nil {
		t.Fatal(err)
	}
	d := &draftDispatch{Started: now.Format(time.RFC3339), Head: "abc", Issue: &issueDispatch{Number: 416, Started: now.Add(-time.Minute).Format(time.RFC3339)}}
	if err := saveLoopJSON(filepath.Join(g.dir, "active-draft.json"), draftTaskReceipt{Dir: task, Dispatch: d, Submitted: now, Pane: "SECRET"}); err != nil {
		t.Fatal(err)
	}
	if out := runTimeline(t); !strings.Contains(out, "draft_pending") || strings.Contains(out, "draft_received") {
		t.Fatal(out)
	}
	if err := os.Mkdir(filepath.Join(task, "received"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"--issue", "416"}, {"--pr", "196"}} {
		for _, suffix := range []string{"", "--json"} {
			query := append([]string{}, args...)
			if suffix != "" {
				query = append(query, suffix)
			}
			out, err := timelineQuery(t, query...)
			if err != nil || strings.Count(out, "draft_dispatch") != 1 || strings.Count(out, "issue_dispatch") != 1 || !strings.Contains(out, "draft_received") {
				t.Fatal(err, out)
			}
		}
	}
	checkTimelineFormats(t, []string{"--pr", "196"}, []string{"handoff_status", "pending", "completed", "validation_status", "unknown"}, []string{"duration_seconds", "exit_code"})
	// The first review can be saved while the active handoff still exists.
	d.Skills = readDispatchSkills(task)
	row := reviewRound{PR: 196, PRURL: "https://github.com/owner/repo/pull/196", Round: 1, Outcome: reviewNeedsFix, Time: now.Add(2 * time.Minute).Format(time.RFC3339), Dispatch: d}
	timelineLedger(t, "overlap", row)
	out := runTimeline(t, "--json")
	if strings.Count(out, `"handoff_status":"completed"`) != 2 || strings.Count(out, "draft_dispatch") != 1 || strings.Count(out, "issue_dispatch") != 1 || !strings.Contains(out, "draft_received") {
		t.Fatal(out)
	}
}

func checkTimelineFormats(t *testing.T, args, want, absent []string) {
	t.Helper()
	for _, asJSON := range []bool{false, true} {
		if asJSON {
			args = append(args, "--json")
		}
		out, err := timelineQuery(t, args...)
		if err != nil || asJSON && !json.Valid([]byte(out)) {
			t.Fatal(err, out)
		}
		for _, v := range want {
			if !strings.Contains(out, v) {
				t.Errorf("missing %q: %s", v, out)
			}
		}
		for _, v := range absent {
			if strings.Contains(out, v) {
				t.Errorf("unexpected %q: %s", v, out)
			}
		}
	}
}

func TestLoopTimelineIssueAttempts(t *testing.T) {
	dir := taskTestState(t)
	t.Setenv("PATH", t.TempDir())
	const first = "0000000000000001"
	const second = "0000000000000002"
	saveTaskJob(t, dir, first, jobFailed, "issue-loop", []int{416}, &loopProgress{Item: 416})
	saveTaskJob(t, dir, second, jobStopped, "issue-loop", []int{416}, &loopProgress{Item: 416})
	if err := os.WriteFile(loopJobPath(dir, second, ".log"), []byte("[1/1] Issue #416\nSECRET: non-interactive agent: signal: killed\n"), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"--issue", "416", "--repo", "owner/repo"}
	checkTimelineFormats(t, args, []string{first, second, "blocked", "cancelled", "agent_exit", "killed", "unobserved", "jobs logs"}, []string{"OOM", "operator", "merged", "draft_found", "external_takeover"})
	out, err := timelineQuery(t, "--issue", "416", "--json")
	var r timelineReport
	if err != nil || json.Unmarshal([]byte(out), &r) != nil || r.PR != 0 || len(r.Events) != 3 || r.Events[1].Attempt != second || r.Events[1].Event != "agent_exit" || r.Events[2].Result != "cancelled" {
		t.Fatal(err, out)
	}
}

func TestLoopTimelineExternalResult(t *testing.T) {
	dir := filepath.Join(taskTestState(t), "foreground")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	now := time.Now().UTC()
	f := foregroundItem{Repo: "github.com/owner/repo", Token: "0000000000000001", Issue: 416, PR: 196, Started: now, State: taskCancelled, dir: dir}
	f.save(now.Add(time.Minute))
	f.Issue, f.Token, f.Started, f.State = 0, "0000000000000002", now.Add(2*time.Minute), taskDone
	f.save(now.Add(3 * time.Minute))
	args := []string{"--issue", "416"}
	checkTimelineFormats(t, args, []string{"cancelled", "unobserved", "tmux-ai/issue-416"}, []string{"external_takeover", "merged"})
	f.Reason = "merged"
	f.save(now.Add(4 * time.Minute))
	checkTimelineFormats(t, args, []string{"cancelled", "external_takeover", "merged", "unobserved"}, nil)
	f.PR, f.Token = 197, "0000000000000003"
	f.save(now.Add(5 * time.Minute))
	checkTimelineFormats(t, []string{"--pr", "197"}, []string{"merged"}, []string{"issue", "external_takeover"})
}

func TestLoopTimelineIssueIdentity(t *testing.T) {
	taskTestState(t)
	t.Setenv("PATH", t.TempDir())
	args := []string{"--issue", "416"}
	checkTimelineFormats(t, args, []string{"no_data"}, nil)
	row := reviewRound{PR: 196, Round: 1, Time: "2026-01-01T10:00:00Z", Outcome: reviewPassed, Dispatch: &draftDispatch{Started: "2026-01-01T09:00:00Z", Issue: &issueDispatch{Number: 416, Started: "2026-01-01T08:00:00Z"}}}
	timelineLedger(t, "legacy", row)
	checkTimelineFormats(t, args, []string{"unknown repository", "no_data"}, []string{"review", "passed"})
	row.PRURL = "https://github.com/owner/repo/pull/196"
	timelineLedger(t, "one", row)
	checkTimelineFormats(t, args, []string{"issue_dispatch", "passed", "196"}, nil)
	row.PRURL = "https://github.com/other/repo/pull/196"
	row.Head = "badbad"
	timelineLedger(t, "two", row)
	for _, invalid := range [][]string{args, {}, {"--pr", "196", "--issue", "416"}, {"--pr", "0", "--issue", "416"}, {"--issue", "-1"}} {
		for _, jsonMode := range []bool{false, true} {
			if jsonMode {
				invalid = append(invalid, "--json")
			}
			if out, err := timelineQuery(t, invalid...); err == nil {
				t.Fatal(invalid, out)
			}
		}
	}
	args = append(args, "--repo", "Owner/Repo")
	checkTimelineFormats(t, args, []string{"passed"}, []string{"badbad"})
	row.PR, row.PRURL = 197, "https://github.com/owner/repo/pull/197"
	timelineLedger(t, "three", row)
	checkTimelineFormats(t, args, []string{"Multiple candidates", "196", "197", "unobserved"}, []string{"passed", "badbad", "merged"})
}

// Codex is marked before the paste, the receipt is stamped just before Enter.
func TestLoopTimelineSubmitDelay(t *testing.T) {
	dir := taskTestState(t)
	t.Setenv("PATH", t.TempDir())
	at := time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)
	launch := func(job, phase string, started time.Time) {
		t.Helper()
		a, err := agentsession.Create("codex", "/SECRET", "SECRET")
		if err != nil {
			t.Fatal(err)
		}
		a.JobID, a.Item, a.Phase, a.StartedAt, a.DispatchedAt = job, 416, phase, started, started.Add(30*time.Second)
		if err := a.Save(); err != nil {
			t.Fatal(err)
		}
	}
	const first = "0000000000000001"
	const second = "0000000000000002"
	saveTaskJob(t, dir, first, jobFailed, "issue-loop", []int{416}, &loopProgress{Item: 416})
	saveTaskJob(t, dir, second, jobDone, "issue-loop", []int{416}, &loopProgress{Results: map[int]loopItemResult{416: {PR: 196, Reason: "complete"}}})
	launch(first, "issue", at)
	launch(second, "issue", at.Add(time.Hour))
	launch(second, "draft", at.Add(2*time.Hour))
	stamp := func(d time.Duration) string { return at.Add(d + 33*time.Second).Format(time.RFC3339) }
	timelineLedger(t, "delay", reviewRound{PR: 196, PRURL: "https://github.com/owner/repo/pull/196", Round: 1, Time: stamp(3 * time.Hour), Outcome: reviewPassed,
		Dispatch: &draftDispatch{Started: stamp(2 * time.Hour), Issue: &issueDispatch{Number: 416, Started: stamp(time.Hour)}}})
	for _, args := range [][]string{{"--issue", "416"}, {"--pr", "196"}} {
		out, err := timelineQuery(t, args...)
		// The first attempt has no receipt, so its dispatch stays visible.
		if err != nil || strings.Count(out, "issue_dispatch") != 2 || strings.Count(out, "draft_dispatch") != 1 || strings.Count(out, "handoff_status=unknown validation_status=unknown") != 1 {
			t.Fatal(err, out)
		}
	}
}

func TestLoopTimelineSharedIssueAttempt(t *testing.T) {
	dir := taskTestState(t)
	t.Setenv("PATH", t.TempDir())
	const unlinked = "0000000000000001"
	saveTaskJob(t, dir, unlinked, jobFailed, "issue-loop", []int{416}, &loopProgress{Item: 416})
	saveTaskJob(t, dir, "0000000000000002", jobDone, "issue-loop", []int{416}, &loopProgress{Results: map[int]loopItemResult{416: {PR: 196, Reason: "complete"}}})
	args := []string{"--pr", "196"}
	checkTimelineFormats(t, args, []string{unlinked, "0000000000000002"}, nil)
	saveTaskJob(t, dir, "0000000000000003", jobDone, "issue-loop", []int{416}, &loopProgress{Results: map[int]loopItemResult{416: {PR: 197, Reason: "complete"}}})
	checkTimelineFormats(t, args, []string{"0000000000000002", "Multiple candidates"}, []string{unlinked, "0000000000000003"})
}
