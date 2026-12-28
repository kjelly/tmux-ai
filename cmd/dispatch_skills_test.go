package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func reportSkills(t *testing.T, dir, body string) *dispatchSkills {
	t.Helper()
	if err := atomicReplaceFile(filepath.Join(dir, "skills.json"), []byte(body)); err != nil {
		t.Fatal(err)
	}
	return readDispatchSkills(dir)
}

func TestDispatchSkills(t *testing.T) {
	dir := t.TempDir()
	missing := readDispatchSkills(dir)
	if missing.Names != nil || !dispatchIDPattern.MatchString(missing.ID) {
		t.Fatal(missing)
	}
	for _, bad := range []string{
		`null`, `["valid",1]`, `{"name":"secret"}`, `["broken"`, `[""]`, `["../secret"]`,
		`["/home/user"]`, `["x\u001b[31m"]`, `["x\n"]`, `["$(id)"]`,
		`["` + strings.Repeat("a", 65) + `"]`, "[" + strings.Repeat(`"a",`, 12) + `"a"]`,
		strings.Repeat(" ", maxReportSize) + "[]",
	} {
		if got := reportSkills(t, dir, bad); got.Names != nil || got.ID != missing.ID {
			t.Fatalf("unexpected report: %+v", got)
		}
	}
	if got := reportSkills(t, dir, "[]"); got.Names == nil || len(got.Names) != 0 {
		t.Fatal(got)
	}
	link := t.TempDir()
	if err := os.Symlink(filepath.Join(dir, "skills.json"), filepath.Join(link, "skills.json")); err != nil {
		t.Fatal(err)
	}
	if readDispatchSkills(link).Names != nil {
		t.Fatal("followed symlink")
	}
	var row reviewRound
	if err := json.Unmarshal([]byte(`{"round":3,"reviewer_skills":{"dispatch_id":"\u001b","agent_reported_skills":42}}`), &row); err != nil || row.Round != 3 || row.ReviewerSkills.ID != "" || row.ReviewerSkills.Names != nil {
		t.Fatalf("bad optional field affected review: %+v %v", row, err)
	}
}

func TestTimelineDispatchSkills(t *testing.T) {
	taskTestState(t)
	dir := t.TempDir()
	issue := &issueDispatch{Number: 7, Head: "aaa", Skills: reportSkills(t, t.TempDir(), `["issue-tool"]`)}
	first := reviewRound{PR: 196, PRURL: "https://github.com/owner/repo/pull/196", Round: 1, Head: "bbb", Base: "ccc", Outcome: reviewRevisionChanged,
		Dispatch:       &draftDispatch{Issue: issue, Head: "aaa", Base: "ccc", Started: "2026-01-01T10:00:00Z", Skills: reportSkills(t, dir, `["draft-tool","draft-tool"]`)},
		ReviewerSkills: reportSkills(t, t.TempDir(), "[]")}
	resumed := first
	resumed.Round, resumed.Base, resumed.ReviewerSkills = 2, "ddd", nil
	retry := *first.Dispatch
	retry.Skills = reportSkills(t, t.TempDir(), `["retry"]`)
	last := resumed
	last.Round, last.Dispatch = 3, &retry
	timelineLedger(t, "reports", first, resumed, last)
	out := runTimeline(t)
	for _, token := range []string{"agent_reported_skills=[issue-tool]", "agent_reported_skills=[draft-tool]", "agent_reported_skills=[retry]", "agent_reported_skills=[]", "dispatch_id=" + readDispatchSkills(dir).ID} {
		if strings.Count(out, token) != 1 {
			t.Fatal(out)
		}
	}
	var r timelineReport
	if err := json.Unmarshal([]byte(runTimeline(t, "--json")), &r); err != nil {
		t.Fatal(err)
	}
	var reviews int
	for _, e := range r.Events {
		if e.Event != "review" {
			continue
		}
		reviews++
		if e.Round == 1 {
			if e.SkillStatus != "reported" || e.Skills == nil || len(*e.Skills) != 0 || e.Head != "bbb" || e.Base != "ccc" {
				t.Fatal(e)
			}
		} else if e.SkillStatus != "unknown" || e.Skills != nil || e.Base != "ddd" {
			t.Fatal(e)
		}
	}
	if reviews != 3 {
		t.Fatal(out)
	}
}

func TestDispatchSkillsLedgerLimit(t *testing.T) {
	gate := &draftReadyGate{number: 196, dir: t.TempDir()}
	report := reportSkills(t, t.TempDir(), `["private-to-this-dispatch"]`)
	round := reviewRound{Outcome: reviewPassed, ReviewerSkills: report,
		Dispatch: &draftDispatch{Skills: report, Issue: &issueDispatch{Number: 7, Skills: report}}}
	history := func() {
		t.Helper()
		if err := gate.recordReviewRound(round, nil); err != nil {
			t.Fatal(err)
		}
		text, err := gate.reviewHistory("", "", 5)
		if err != nil || strings.Contains(text, "private-to-this-dispatch") {
			t.Fatalf("review history exposed a report or became unreadable: %v", err)
		}
	}
	history()
	data, err := gate.reviewData()
	if err != nil {
		t.Fatal(err)
	}
	// The second round would overflow by one byte with its optional metadata.
	round.Reason = strings.Repeat("x", maxReviewRoundsSize-2*len(data)+8)
	history()
	rounds, err := gate.reviewRounds()
	if err != nil || len(rounds) != 2 || rounds[1].Outcome != reviewPassed || rounds[1].ReviewerSkills != nil || rounds[1].Dispatch.Issue.Number != 7 {
		t.Fatalf("optional data affected saved verdict: %v", err)
	}
}
