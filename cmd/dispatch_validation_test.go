package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func validationFixture(id string, seconds, exit int) string {
	return fmt.Sprintf(`{"run_id":"%s","head_sha":"%s","base_sha":"%s","clean":true,
 "check":"%s","scope":"%s","environment":"%s","duration_seconds":%d,"exit_code":%d,
 "command":"curl -u user:SECRET","source":"runner_verified"}`,
		strings.Repeat(id, 32), strings.Repeat("a", 40), strings.Repeat("b", 40),
		strings.Repeat("c", 64), strings.Repeat("d", 64), strings.Repeat("e", 64), seconds, exit)
}

func validationFile(t *testing.T, data string) validationReport {
	t.Helper()
	dir := t.TempDir()
	if err := atomicReplaceFile(filepath.Join(dir, "validation.json"), []byte(data)); err != nil {
		t.Fatal(err)
	}
	return readValidation(dir)
}

func TestTimelineValidation(t *testing.T) {
	taskTestState(t)
	issue, draft := validationFixture("1", 60, 0), validationFixture("2", 90, 1)
	d := &draftDispatch{
		Issue:      &issueDispatch{Number: 7, Validation: validationFile(t, "["+issue+"]")},
		Validation: validationFile(t, "["+issue+","+draft+"]"),
	}
	row := reviewRound{PR: 196, PRURL: "https://github.com/owner/repo/pull/196", Round: 1, Outcome: reviewPassed, VerifiedChecks: []string{"SECRET"}, Dispatch: d}
	timelineLedger(t, "reports", row)
	out := runTimeline(t)
	for _, token := range []string{"duration_seconds=60 exit_code=0", "duration_seconds=90 exit_code=1", "possible_duplicate_of=" + strings.Repeat("1", 32), "runner_verified_checks=1"} {
		if strings.Count(out, token) != 1 {
			t.Fatal(out)
		}
	}
	if strings.Count(out, "source=agent_reported") != 2 {
		t.Fatal(out)
	}
	var report timelineReport
	raw := runTimeline(t, "--json")
	if err := json.Unmarshal([]byte(raw), &report); err != nil {
		t.Fatal(err)
	}
	got := map[string][]timelineValidation{}
	for _, e := range report.Events {
		got[e.Event] = append(got[e.Event], e.Validation...)
	}
	a, b := got["issue_dispatch"], got["draft_dispatch"]
	if len(a) != 1 || len(b) != 1 || *a[0].Seconds != 60 || *b[0].Seconds != 90 || *a[0].Exit != 0 || *b[0].Exit != 1 || b[0].Duplicate != a[0].ID || a[0].Source != "agent_reported" || b[0].Source != "agent_reported" {
		t.Fatal(raw)
	}
}

func TestTimelineValidationDirectDraft(t *testing.T) {
	taskTestState(t)
	first, second := validationFixture("1", 60, 0), validationFixture("2", 90, 0)
	for _, change := range []string{strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 64), strings.Repeat("d", 64), strings.Repeat("e", 64), "true", ""} {
		other := second
		if change == "true" {
			other = strings.Replace(second, change, "false", 1)
		} else if change != "" {
			other = strings.Replace(second, change, strings.Repeat("f", len(change)), 1)
		}
		d := &draftDispatch{Validation: validationFile(t, "["+first+","+other+"]")}
		timelineLedger(t, "direct", reviewRound{PR: 196, PRURL: "https://github.com/owner/repo/pull/196", Round: 1, Dispatch: d})
		out := runTimeline(t)
		if strings.Contains(out, "issue_dispatch") || strings.Count(out, "duration_seconds=") != 2 || strings.Contains(out, "150") || strings.Contains(out, "possible_duplicate_of") != (change == "") {
			t.Fatal(out)
		}
	}
}

// A receipt reused after an aborted review can gain runs the first round lacked.
func TestTimelineValidationReusedReceipt(t *testing.T) {
	taskTestState(t)
	first, second := validationFixture("1", 60, 0), validationFixture("2", 90, 0)
	round := func(n int, data string) reviewRound {
		return reviewRound{PR: 196, PRURL: "https://github.com/owner/repo/pull/196", Round: n, Dispatch: &draftDispatch{
			Skills: &dispatchSkills{ID: strings.Repeat("9", 32)}, Validation: validationFile(t, data)}}
	}
	timelineLedger(t, "reused", round(1, "["+first+"]"), round(2, "["+first+","+second+"]"), round(3, "["+first+","+second+"]"))
	out := runTimeline(t)
	if strings.Count(out, "draft_dispatch") != 1 || strings.Count(out, "duration_seconds=60") != 1 || strings.Count(out, "duration_seconds=90") != 1 ||
		strings.Count(out, "possible_duplicate_of="+strings.Repeat("1", 32)) != 1 {
		t.Fatal(out)
	}
}

func TestTimelineValidationUnknown(t *testing.T) {
	taskTestState(t)
	run := validationFixture("1", 60, 0)
	for _, data := range []string{"", "not JSON", strings.Repeat(" ", 4096) + "[" + run + "]", "[{}]"} {
		dir := t.TempDir()
		if data != "" {
			if err := atomicReplaceFile(filepath.Join(dir, "validation.json"), []byte(data)); err != nil {
				t.Fatal(err)
			}
		}
		d := &draftDispatch{Issue: &issueDispatch{Number: 7}, Validation: readValidation(dir)}
		timelineLedger(t, "missing", reviewRound{PR: 196, PRURL: "https://github.com/owner/repo/pull/196", Round: 1, Dispatch: d})
		out := runTimeline(t, "--json")
		if strings.Count(out, `"handoff_status":"completed"`) != 2 || strings.Count(out, `"validation_status":"unknown"`) != 2 || strings.Contains(out, `"validation":`) {
			t.Fatal(out)
		}
		out = runTimeline(t)
		if strings.Count(out, "handoff_status=completed validation_status=unknown") != 2 || strings.Contains(out, "duration_seconds") || strings.Contains(out, "exit_code") {
			t.Fatal(out)
		}
	}
}

func TestValidationOptional(t *testing.T) {
	run := validationFixture("1", 60, 0)
	for _, bad := range []string{"{}", strings.Repeat(" ", 4096) + "[" + run + "]", "[" + strings.Repeat(run+",", 6) + run + "]",
		strings.Replace("["+run+"]", "duration_seconds", "missing", 1),
		strings.Replace("["+run+"]", strings.Repeat("c", 64), "SECRET", 1)} {
		if len(validationFile(t, bad)) != 0 {
			t.Fatal("accepted invalid report")
		}
	}
	var d draftDispatch
	if err := json.Unmarshal([]byte(`{"head_sha":"aaa","validation":"SECRET"}`), &d); err != nil || d.Head != "aaa" || len(d.Validation) != 0 {
		t.Fatal(d, err)
	}
}

func checkValidationHandoff(t *testing.T, marker, pr, stage string, seconds, exit int) {
	t.Helper()
	dir, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(string(dir)); !os.IsNotExist(err) {
		t.Fatalf("task still present: %s (%v)", dir, err)
	}
	args := []string{"--pr", pr, "--repo", "owner/repo"}
	raw, err := timelineQuery(t, append(args, "--json")...)
	var report timelineReport
	if err != nil || json.Unmarshal([]byte(raw), &report) != nil || strings.Contains(raw, "SECRET") {
		t.Fatal(err, raw)
	}
	for _, e := range report.Events {
		if e.Event != stage || len(e.Validation) != 1 {
			continue
		}
		run := e.Validation[0]
		if e.HandoffStatus != "completed" || e.ValidationStatus != "reported" || run.Source != "agent_reported" || !validationSHA.MatchString(run.Head) || run.Base != strings.Repeat("b", 40) || *run.Seconds != float64(seconds) || *run.Exit != exit {
			t.Fatal(raw)
		}
		out, err := timelineQuery(t, args...)
		if err != nil || strings.Contains(out, "SECRET") || !strings.Contains(out, "source=agent_reported head_sha="+run.Head+" base_sha="+run.Base) || !strings.Contains(out, fmt.Sprintf("duration_seconds=%d exit_code=%d", seconds, exit)) {
			t.Fatal(err, out)
		}
		return
	}
	t.Fatal(raw)
}
