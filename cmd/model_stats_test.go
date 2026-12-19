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

func TestModelStats(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root, err := draftReadyRoot()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	d := &draftDispatch{Model: "writer", Issue: &issueDispatch{Model: "author"}}
	pass := reviewRound{Outcome: reviewPassed, Dispatch: d, ReviewerModel: "critic"}
	reject := reviewRound{Outcome: reviewNeedsFix, ReviewerRejected: true, Severity: reviewBlocker, Escalated: true, Dispatch: d, ReviewerModel: "critic", Time: now.Add(-48 * time.Hour).Format(time.RFC3339)}
	write := func(dir string, rounds ...reviewRound) {
		t.Helper()
		g := draftReadyGate{dir: filepath.Join(root, dir), number: 1}
		for _, r := range rounds {
			if err := g.recordReviewRound(r, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	write("repo1", reviewRound{Outcome: reviewAborted, Dispatch: d}, reject, pass)
	write("repo2", reviewRound{Outcome: reviewRevisionChanged, Dispatch: d}, reviewRound{Outcome: reviewFindingsChanged, Dispatch: d}, pass)
	write("legacy", reviewRound{Outcome: reviewPassed}, pass)
	write("changed", reviewRound{Outcome: reviewPassed, Dispatch: &draftDispatch{Model: "another"}})
	write("broken", pass)
	if err := os.WriteFile(filepath.Join(root, "broken", reviewRoundsFile), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	var warnings bytes.Buffer
	rows, err := readModelStats(root, time.Time{}, &warnings)
	want := modelStats{Issue: "author", Draft: "writer", Reviewer: "critic", PRs: 3, First: 2, FirstPassed: 1, Passed: 3, Rejected: 1, Blockers: 1, Escalated: 1}
	if err != nil || len(rows) != 2 || rows[1] != want || rows[0].Reviewer != "unknown" || !strings.Contains(warnings.String(), "broken") {
		t.Fatalf("rows=%+v warnings=%s err=%v", rows, warnings.String(), err)
	}
	for _, args := range [][]string{{"--since", "1d", "--json"}, {"--since", "24h"}, {"--since", "0d"}} {
		c := newStatsCommand()
		c.SetArgs(args)
		var out bytes.Buffer
		c.SetOut(&out)
		c.SetErr(&warnings)
		err := c.Execute()
		if args[1] == "0d" {
			if err == nil {
				t.Fatal("accepted zero duration")
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if len(args) == 3 {
			var got []modelStats
			if err := json.Unmarshal(out.Bytes(), &got); err != nil || len(got) != 2 || got[1].First != 1 || got[1].FirstPassed != 1 || got[1].Rejected != 0 {
				t.Fatalf("filtered stats %s: %v", out.String(), err)
			}
		} else if !strings.Contains(out.String(), "1/1 (100.0%)") {
			t.Fatal(out.String())
		}
	}
}
