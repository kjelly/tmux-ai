package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func runLoopFailures(t *testing.T, args ...string) string {
	t.Helper()
	c := newLoopEntryCommand()
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&out)
	c.SetArgs(append([]string{"failures"}, args...))
	if err := c.Execute(); err != nil {
		t.Fatal(err, &out)
	}
	if strings.Contains(out.String(), "SECRET") {
		t.Fatal("private data in report")
	}
	return out.String()
}

func TestLoopFailuresEmpty(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_STATE_HOME", root)
	t.Setenv("PATH", t.TempDir())
	data := runLoopFailures(t, "--json")
	var report struct{ Failures []any }
	if err := json.Unmarshal([]byte(data), &report); err != nil || report.Failures == nil || len(report.Failures) != 0 {
		t.Fatal(data, err)
	}
	if files, err := os.ReadDir(root); err != nil || len(files) != 0 {
		t.Fatal(files, err)
	}
	saveFailureLedger(t, "normal", failureRound("owner/repo", 13, time.Now().Add(-time.Hour), reviewPassed))
	if got := runLoopFailures(t, "--json"); got != data {
		t.Fatal(got)
	}
}

func saveFailureLedger(t *testing.T, name string, rows ...reviewRound) {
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

func failureRound(repo string, pr int, at time.Time, outcome reviewOutcome) reviewRound {
	r := reviewRound{PR: pr, Time: at.Format(time.RFC3339), Outcome: outcome, Reason: "SECRET", Missing: "SECRET", ReviewerRejected: outcome == reviewNeedsFix}
	if repo != "" {
		r.PRURL = fmt.Sprintf("https://github.com/%s/pull/%d", repo, pr)
	}
	return r
}

func TestLoopFailuresOfflineEntries(t *testing.T) {
	dir := taskTestState(t)
	t.Setenv("PATH", t.TempDir())
	saveTaskJob(t, dir, "0000000000000001", jobDone, "issue-loop", []int{1}, &loopProgress{Item: 1, PR: 11, Pane: "SECRET", Results: map[int]loopItemResult{1: {PR: 11, Reason: "merged"}}})
	saveTaskJob(t, dir, "0000000000000002", jobFailed, "pr-loop", []int{12, 13, 14}, &loopProgress{Item: 13, Index: 1, Phase: "SECRET", Results: map[int]loopItemResult{12: {Paused: true, Reason: "SECRET"}}})
	start := time.Now().UTC().Add(-2 * time.Hour)
	round := func(pr, min int, outcome reviewOutcome) reviewRound {
		r := failureRound("owner/repo", pr, start.Add(time.Duration(min)*time.Minute), outcome)
		if pr == 11 {
			r.Dispatch = &draftDispatch{Issue: &issueDispatch{Number: 1}}
		}
		return r
	}
	saveFailureLedger(t, "normal", round(13, 0, reviewPassed))

	saveFailureLedger(t, "issue", round(11, 0, reviewNeedsFix), round(11, 10, reviewNeedsFix), round(11, 40, reviewPassed))
	saveFailureLedger(t, "direct", round(12, 0, reviewAborted), round(12, 60, reviewPassed))
	var report failureReport
	data := runLoopFailures(t, "--since", "1d", "--repo", "Owner/Repo", "--json")
	if err := json.Unmarshal([]byte(data), &report); err != nil || len(report.Failures) != 4 {
		t.Fatal(err, data)
	}
	first := report.Failures[0]
	if first.Category != "rejected" || first.Events != 2 || first.Affected != 1 || first.Repeats != 1 || first.Samples != 2 || first.Seconds != 2400 || first.IntervalRank != 2 || report.Failures[1].IntervalRank != 1 || report.Failures[1].Seconds != 3600 {
		t.Fatal(data)
	}
	out := runLoopFailures(t)
	for _, line := range []string{"rejected false 2 1 1 2400 2 0 2 github.com/owner/repo/pull/11", "aborted false 1 1 0 3600 1 0 1 github.com/owner/repo/pull/12", "failed false 1 1 0 0 0 0 - 0000000000000002/13", "human false 1 1 0 0 0 0 - 0000000000000002/12", "downtime"} {
		if !strings.Contains(out, line) {
			t.Errorf("missing %q in %s", line, out)
		}
	}
}

func TestLoopFailuresLegacyAndIntervals(t *testing.T) {
	taskTestState(t)
	now := time.Now().UTC().Add(-time.Minute)
	old := failureRound("", 9, now, reviewNeedsFix)
	old.ReviewerRejected = false
	old.Repeated = true
	changed := old
	changed.Reason = findingsChangedReason(9)
	saveFailureLedger(t, "SECRET", old, changed)
	saveFailureLedger(t, "a", failureRound("owner/repo", 9, now, reviewAborted), failureRound("owner/repo", 9, now.Add(-time.Minute), reviewRevisionChanged))
	saveFailureLedger(t, "b", failureRound("else/repo", 9, now, reviewAborted))
	saveFailureLedger(t, "outside", failureRound("owner/repo", 9, now.Add(-31*24*time.Hour), reviewNeedsFix))
	out := runLoopFailures(t)
	for _, line := range []string{"needs_fix true 1 1 0", "findings_changed true 1 1 0", "revision_changed false 1 1 0 0 0 1", "aborted false 2 2 0 0 0 2"} {
		if !strings.Contains(out, line) {
			t.Errorf("missing %q in %s", line, out)
		}
	}
	scoped := runLoopFailures(t, "--repo", "owner/repo")
	if strings.Contains(scoped, "true") || strings.Contains(scoped, "else/repo") || strings.Contains(scoped, "rejected") || !strings.Contains(scoped, "aborted false 1 1 0 0 0 1") {
		t.Fatal(scoped)
	}
}
