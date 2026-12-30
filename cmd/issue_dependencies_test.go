package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func previewDependencies(t *testing.T, f *trackingTestForge, args ...string) (string, error) {
	t.Helper()
	f.loopForge = &memoryLoopForge{}
	cmd := newLoopCommand(true)
	cmd.SetArgs(append([]string{"--dry-run", "--agent", "codex", "--repo", "kjelly/hufu"}, args...))
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	err := cmd.ExecuteContext(context.WithValue(t.Context(), forgeContextKey{}, f))
	return out.String(), err
}

func hufuDependencies() *trackingTestForge {
	f := newTrackingTestForge("kjelly/hufu")
	u := func(n int) string { return fmt.Sprintf("%s/issues/%d", f.repo.URL, n) }
	f.issues[207] = &trackingTestIssue{state: "OPEN", subURLs: []string{u(250)}}
	f.issues[250] = &trackingTestIssue{state: "OPEN", body: "拆自 #207。前置 PR 須先合併（#248、#205）。"}
	f.issues[248] = &trackingTestIssue{state: "CLOSED"}
	f.issues[205] = &trackingTestIssue{state: "OPEN", subURLs: []string{u(247), u(246), u(245)}}
	f.issues[247] = &trackingTestIssue{state: "OPEN", body: "## Dependencies\n- Blocked by #246"}
	f.issues[246] = &trackingTestIssue{state: "OPEN", blockers: []string{u(245)}}
	f.issues[245] = &trackingTestIssue{state: "OPEN"}
	return f
}

func TestIssueDependenciesHufu(t *testing.T) {
	out, err := previewDependencies(t, hufuDependencies(), "207")
	if err == nil || strings.Contains(out, "Would implement") || !strings.Contains(out, "/issues/205") || !strings.Contains(out, "#250") {
		t.Fatalf("expected #207 deferred before #250 dispatch: %v\n%s", err, out)
	}
}

func TestIssueDependenciesPreview(t *testing.T) {
	for _, args := range [][]string{{"207", "205"}, {"207", "250", "205"}, {"207", "--include-dependencies"}, {"205", "207", "--include-dependencies"}} {
		t.Run(strings.Join(args, "-"), func(t *testing.T) {
			f := hufuDependencies()
			out, err := previewDependencies(t, f, args...)
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			last := -1
			for _, step := range []string{"implement issue #245 ", "implement issue #246 ", "implement issue #247 ", "criteria for tracking issue #205 ", "implement issue #250 ", "criteria for tracking issue #207 "} {
				if i := strings.Index(out, step); i <= last || strings.Count(out, step) != 1 {
					t.Fatalf("missing, duplicate or out of order %q\n%s", step, out)
				} else {
					last = i
				}
			}
			if len(f.closeCalls) > 0 || strings.Contains(out, "implement issue #248 ") {
				t.Fatal(out)
			}
		})
	}
	if newPRLoopCommand().Flags().Lookup("include-dependencies") != nil {
		t.Fatal("flag exposed on pr-loop")
	}
}

// A blocking reference GitHub does not return as an Issue, such as a pull
// request or a number that does not exist, defers only the issue that
// declares it and keeps the batch's independent work.
func TestIssueDependenciesMissingPrerequisiteDefersOnlyThatIssue(t *testing.T) {
	f := hufuDependencies()
	f.issues[260] = &trackingTestIssue{state: "OPEN", body: "- Blocked by #201"}
	out, err := previewDependencies(t, f, "260", "245")
	var deferred deferredIssueBatch
	if !errors.As(err, &deferred) || !slices.Equal(deferred, []int{260}) {
		t.Fatalf("err = %v, want #260 deferred\n%s", err, out)
	}
	if strings.Count(out, "implement issue #245 ") != 1 || !strings.Contains(out, "Issue #260 deferred: prerequisite #201") {
		t.Fatalf("independent work must continue: %v\n%s", err, out)
	}
}

// gh exits non-zero when GitHub reports NOT_FOUND for the issue field, which is
// how a pull request number or an unknown number answers. That answer must
// defer only the issue that declares it and continue the batch.
func TestIssueDependenciesMissingPrerequisiteFromGhNotFound(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	const gh = `#!/usr/bin/env python3
import json, sys
args = sys.argv[1:]
repo = "https://github.com/kjelly/hufu"
def issue(n, body=""):
    return {"data": {"node": {
        "issue": {"number": n, "url": f"{repo}/issues/{n}", "state": "OPEN", "body": body,
                  "labels": {"totalCount": 0, "nodes": []}, "subIssues": {"totalCount": 0},
                  "closedByPullRequestsReferences": {"totalCount": 0, "nodes": []},
                  "timelineItems": {"nodes": []}},
        "pullRequests": {"totalCount": 0, "nodes": []}}}}
if args[:2] == ["repo", "view"]:
    print(json.dumps({"id": "repo-id", "url": repo, "defaultBranchRef": {"name": "main"}}))
elif args[:2] == ["api", "graphql"]:
    n = int(next(a.split("=", 1)[1] for a in args if a.startswith("issue=")))
    if n == 250:
        print(json.dumps(issue(250, "- Blocked by #201")))
    elif n == 245:
        print(json.dumps(issue(245)))
    elif n == 201:
        print(json.dumps({"data": {"node": {"issue": None}},
            "errors": [{"type": "NOT_FOUND", "path": ["node", "issue"],
                        "message": "Could not resolve to an Issue with the number of 201."}]}))
        print("gh: Could not resolve to an Issue with the number of 201.", file=sys.stderr)
        sys.exit(1)
    else:
        sys.exit(2)
elif args[:2] == ["api", "--hostname"]:
    print("[]")
else:
    sys.exit(2)
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(gh), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := newLoopCommand(true)
	cmd.SetArgs([]string{"--dry-run", "--agent", "codex", "--repo", "kjelly/hufu", "250", "245"})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	err := cmd.ExecuteContext(t.Context())
	var deferred deferredIssueBatch
	if !errors.As(err, &deferred) || !slices.Equal(deferred, []int{250}) {
		t.Fatalf("err = %v, want #250 deferred\n%s", err, &out)
	}
	if strings.Count(out.String(), "implement issue #245 ") != 1 || !strings.Contains(out.String(), "Issue #250 deferred: prerequisite #201") ||
		strings.Contains(out.String(), "implement issue #250 ") {
		t.Fatalf("independent work must continue: %v\n%s", err, &out)
	}
}

// One failed child must not discard a sibling's wait, or the sibling is never
// planned after its prerequisite completes in the same batch.
func TestIssueDependenciesChildFailureKeepsSiblingWait(t *testing.T) {
	f := hufuDependencies()
	f.issues[207].subURLs = append(f.issues[207].subURLs, f.repo.URL+"/issues/260")
	f.issues[260] = &trackingTestIssue{state: "OPEN", body: "- Blocked by #201"}
	out, err := previewDependencies(t, f, "207", "205")
	var deferred deferredIssueBatch
	if !errors.As(err, &deferred) || !slices.Equal(deferred, []int{207}) {
		t.Fatalf("err = %v, want #207 deferred\n%s", err, out)
	}
	if !strings.Contains(out, "sub-issue #260 failed: prerequisite #201") ||
		strings.Count(out, "implement issue #250 ") != 1 || strings.Contains(out, "implement issue #260 ") {
		t.Fatalf("sibling wait lost after child failure: %v\n%s", err, out)
	}
}

// A wait recorded under a nested tracking issue must reach the batch item even
// when a sibling fails; otherwise the runnable sub-issue never returns after
// its prerequisite completes.
func TestIssueDependenciesNestedChildFailureKeepsWait(t *testing.T) {
	f := hufuDependencies()
	u := func(n int) string { return fmt.Sprintf("%s/issues/%d", f.repo.URL, n) }
	f.issues[200] = &trackingTestIssue{state: "OPEN", subURLs: []string{u(207)}}
	f.issues[207].subURLs = append(f.issues[207].subURLs, u(260))
	f.issues[260] = &trackingTestIssue{state: "OPEN", body: "- Blocked by #201"}
	out, err := previewDependencies(t, f, "200", "205")
	var deferred deferredIssueBatch
	if !errors.As(err, &deferred) || !slices.Equal(deferred, []int{200}) {
		t.Fatalf("err = %v, want #200 deferred\n%s", err, out)
	}
	if !strings.Contains(out, "sub-issue #260 failed: prerequisite #201") ||
		strings.Count(out, "implement issue #250 ") != 1 || strings.Contains(out, "implement issue #260 ") {
		t.Fatalf("nested sibling wait lost after child failure: %v\n%s", err, out)
	}
}

func TestIssueDependenciesCycleAndScope(t *testing.T) {
	f := hufuDependencies()
	f.issues[1] = &trackingTestIssue{state: "OPEN", body: "Blocked by #2"}
	f.issues[2] = &trackingTestIssue{state: "OPEN", blockers: []string{f.repo.URL + "/issues/1"}}
	f.issues[3] = &trackingTestIssue{state: "OPEN", blockers: []string{"https://github.com/other/repo/issues/4"}}
	out, err := previewDependencies(t, f, "1", "3", "245", "--include-dependencies")
	if err == nil || !strings.Contains(out, "#1 -> #2 -> #1") || !strings.Contains(out, "other/repo/issues/4") || strings.Count(out, "Would implement") != 1 || !strings.Contains(out, "implement issue #245") {
		t.Fatalf("unexpected cycle/scope: %v\n%s", err, out)
	}
}

func TestIssueDependenciesSharedAndTransitive(t *testing.T) {
	f := hufuDependencies()
	f.issues[5] = &trackingTestIssue{state: "OPEN", body: "Blocked by: #246, #247"}
	out, err := previewDependencies(t, f, "5", "247", "--include-dependencies")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, n := range []int{245, 246, 247, 5} {
		if strings.Count(out, fmt.Sprintf("implement issue #%d ", n)) != 1 {
			t.Fatal(out)
		}
	}
}

const directLine = "**直接相依**　#319（B2）、#320（B3）"

func directDependencies() *trackingTestForge {
	f := newTrackingTestForge("kjelly/hufu")
	f.issues[319] = &trackingTestIssue{state: "CLOSED"}
	f.issues[320] = &trackingTestIssue{state: "OPEN"}
	f.issues[321] = &trackingTestIssue{state: "OPEN", body: directLine}
	f.issues[322] = &trackingTestIssue{state: "OPEN"}
	return f
}

func TestIssueDependenciesDirectReport(t *testing.T) {
	f := directDependencies()
	ctx := context.WithValue(t.Context(), forgeContextKey{}, f)
	var out bytes.Buffer
	l, _ := newTestIssueLoop(f, &out, "codex")
	file := filepath.Join(t.TempDir(), "blocked.txt")
	data := `{"status":"blocked","reason":"dependency","blocked_by":[320],"evidence":"` + directLine + `"}`
	if err := os.WriteFile(file, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := l.waitForDraftPR(ctx, 321, &managedPRAgents{}, "pane", file)
	var d deferredTrackingIssue
	if !errors.As(err, &d) || !slices.Equal(d.deps, []int{320}) {
		t.Fatalf("expected #321 to wait for #320: %v", err)
	}
	f.issues[320].state = "CLOSED"
	_, err = l.waitForDraftPR(ctx, 321, &managedPRAgents{}, "pane", file)
	if err == nil || !strings.Contains(err.Error(), "no reported prerequisite is open") {
		t.Fatalf("stale report: %v", err)
	}
}

func TestIssueDependenciesDirectPreview(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     []string
		state320 string
		deferred bool
		want     []int
	}{
		{"expand", []string{"321", "--include-dependencies"}, "OPEN", false, []int{320, 321}},
		{"independent", []string{"321", "322"}, "OPEN", true, []int{322}},
		{"same batch", []string{"321", "322", "320"}, "OPEN", false, []int{322, 320, 321}},
		{"closed", []string{"321", "--include-dependencies"}, "CLOSED", false, []int{321}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := directDependencies()
			f.issues[320].state = tc.state320
			out, err := previewDependencies(t, f, tc.args...)
			if tc.deferred {
				var deferred deferredIssueBatch
				if !errors.As(err, &deferred) || !slices.Equal(deferred, []int{321}) || !strings.Contains(out, "/issues/320") {
					t.Fatalf("expected #321 deferred on #320: %v\n%s", err, out)
				}
			} else if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			if len(f.closeCalls) != 0 || strings.Count(out, "Would implement issue") != len(tc.want) {
				t.Fatalf("unexpected actions: close=%v\n%s", f.closeCalls, out)
			}
			last := -1
			for _, n := range tc.want {
				i := strings.Index(out, fmt.Sprintf("Would implement issue #%d ", n))
				if i <= last {
					t.Fatalf("want order %v\n%s", tc.want, out)
				}
				last = i
			}
		})
	}
}

func TestIssueDependenciesText(t *testing.T) {
	body := "拆自 #207。前置 PR 須先合併（#248、#205）。\n## Dependencies\r\n- Blocked by #246\r\n" +
		"Related to #22\n> Blocked by #23\n<!--\nBlocked by #24\n-->\n~~~txt\nBlocked by #25\n~~~\n" +
		"Blocked by owner/other#26\nBlocked by #27 or #28\n    Blocked by #29\n" + "```\nBlocked by #30\n```"
	if got := declaredDependencies(issueProse(body)); !slices.Equal(got, []int{248, 205, 246}) {
		t.Fatalf("declarations: %v", got)
	}
	body = "例如 " + directLine + "\n> " + directLine + "\n```\n" + directLine + "\n```\n" +
		"**直接相依** org/repo#318（B1）\n**直接相依** #319（B2）、#320（B3）"
	if got := declaredDependencies(issueProse(body)); !slices.Equal(got, []int{319, 320}) {
		t.Fatalf("direct declarations: %v", got)
	}
}

func TestIssueDependenciesAgent(t *testing.T) {
	f := hufuDependencies()
	ctx := context.WithValue(t.Context(), forgeContextKey{}, f)
	var out bytes.Buffer
	l, _ := newTestIssueLoop(f, &out, "codex")
	f.issues[250].body = "Requires #205 before implementation."
	file := filepath.Join(t.TempDir(), "blocked.txt")
	for _, tc := range []struct {
		data  string
		valid bool
	}{
		{"missing tool", false},
		{`{"status":"blocked","reason":"dependency","blocked_by":[20],"evidence":"Requires #20"}`, false},
		{`{"status":"blocked","reason":"dependency","blocked_by":[205],"evidence":"unrelated #205"}`, false},
		{`{"status":"blocked","reason":"dependency","blocked_by":[205],"evidence":"Requires #205 before implementation."}`, true},
	} {
		if err := os.WriteFile(file, []byte(tc.data), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := l.waitForDraftPR(ctx, 250, &managedPRAgents{}, "pane", file)
		var d deferredTrackingIssue
		if !tc.valid {
			if err == nil || errors.As(err, &d) || !strings.Contains(err.Error(), "reported a blocker") {
				t.Fatalf("legacy/invalid: %v", err)
			}
		} else if !errors.As(err, &d) || !slices.Equal(d.deps, []int{205}) {
			t.Fatalf("dependency: %v", err)
		}
	}
	// A quoted number that is not an issue defers only this item, as on dispatch.
	body := f.issues[250].body
	f.issues[250].body = "Requires #205\nRequires #9999"
	if err := os.WriteFile(file, []byte(`{"status":"blocked","reason":"dependency","blocked_by":[205,9999],"evidence":"Requires #205\nRequires #9999"}`), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := l.waitForDraftPR(ctx, 250, &managedPRAgents{}, "pane", file)
	var unknown deferredTrackingIssue
	if !errors.As(err, &unknown) || !strings.Contains(unknown.reason, "prerequisite #9999 is not an issue") {
		t.Fatalf("unknown prerequisite: %v", err)
	}
	f.issues[250].body = body
	l.options.DryRun = true
	if _, err := l.resolve(ctx, 250, nil, false, nil); err == nil {
		t.Fatal("repeated dispatch while still blocked")
	}
	f.issues[250].body = "No longer required"
	if _, err := l.resolve(ctx, 250, nil, false, nil); err != nil {
		t.Fatal(err)
	}
}

func TestIssueDependenciesResume(t *testing.T) {
	f := hufuDependencies()
	f.loopForge = &memoryLoopForge{}
	ctx := context.WithValue(t.Context(), forgeContextKey{}, f)
	dir := t.TempDir()
	id := "0000000000000207"
	job := loopJob{ID: id, State: jobRunning, Spec: loopJobSpec{Kind: "issue-loop", Numbers: []int{207}, Options: prLoopOptions{
		Forge: "github", DryRun: true, IncludeDependencies: true, DraftAgent: "codex", ReadyAgent: "codex",
	}}}
	if err := saveLoopJSON(loopJobPath(dir, id, ".job.json"), job); err != nil {
		t.Fatal(err)
	}
	progress := loopProgress{Item: 205, Index: 1, DeferredIssues: []int{207}, Dependencies: &issueDependencyState{
		Waiting: map[int][]int{207: {205}}, Extra: []int{205}, Planned: map[int]bool{245: true},
	}}
	path := loopJobPath(dir, id, ".progress.json")
	if err := saveLoopJSON(path, progress); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := runLoopWorker(ctx, &out, dir, id); err != nil {
		t.Fatalf("%v\n%s", err, &out)
	}
	var saved loopProgress
	if err := readLoopJSON(path, &saved); err != nil {
		t.Fatal(err)
	}
	if len(saved.DeferredIssues) != 0 || saved.Item != 207 || saved.Index != 2 || strings.Contains(out.String(), "implement issue #245 ") || strings.Count(out.String(), "implement issue #250 ") != 1 {
		t.Fatalf("progress=%+v\n%s", saved, &out)
	}
	tasks := projectJobTasks(ctx, nil, job, saved, nil)
	if len(tasks) != 2 || tasks[1].Number != 207 || tasks[1].State != taskDone {
		t.Fatalf("unexpected tasks: %+v", tasks)
	}
}

func TestIssueDependenciesProgress(t *testing.T) {
	f := hufuDependencies()
	ctx := context.WithValue(t.Context(), forgeContextKey{}, f)
	var out bytes.Buffer
	l, _ := newTestIssueLoop(f, &out, "codex")
	l.numbers = []int{207, 205}
	l.recordWait(207, deferredTrackingIssue{deps: []int{205}})
	for _, want := range [][]int{nil, {207}, nil} {
		next, err := l.nextDependencyRound(ctx, []int{207}, nil)
		if err != nil || !slices.Equal(next, want) {
			t.Fatalf("got %v, %v; want %v", next, err, want)
		}
		f.issues[205].state = "CLOSED"
		f.transientLeft["issue:205"] = 1
	}
	if !strings.Contains(out.String(), "retrying in") {
		t.Fatal(out.String())
	}
}

func TestIssueDependenciesSeparateLines(t *testing.T) {
	f := hufuDependencies()
	f.issues[250].body = "Requires #11\nRequires #12"
	f.issues[11] = &trackingTestIssue{state: "OPEN"}
	f.issues[12] = &trackingTestIssue{state: "OPEN"}
	ctx := context.WithValue(t.Context(), forgeContextKey{}, f)
	var out bytes.Buffer
	l, _ := newTestIssueLoop(f, &out, "codex")
	file := filepath.Join(t.TempDir(), "blocked.txt")
	if err := os.WriteFile(file, []byte(`{"status":"blocked","reason":"dependency","blocked_by":[11,12],"evidence":"Requires #11\nRequires #12"}`), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := l.waitForDraftPR(ctx, 250, &managedPRAgents{}, "pane", file)
	var d deferredTrackingIssue
	if !errors.As(err, &d) || !slices.Equal(d.deps, []int{11, 12}) {
		t.Fatalf("dependency: %v", err)
	}
}

func TestDependencyEvidence(t *testing.T) {
	const row = "| #250 | #11, #12 | #99 |"
	const other = "| #251 | #13 | #14 |"
	const table = "| Issue | Prerequisites | Related |\n| --- | :--- | ---: |\n" + other + "\n" + row
	for _, tc := range []struct {
		name, body, quote string
		ids               []int
		valid             bool
	}{
		{"single", "Requires #11, #12.", "Requires #11, #12.", []int{12, 11}, true},
		{"direct extra", directLine, directLine, []int{320, 3}, false},
		{"direct missing", "Related #320", directLine, []int{320}, false},
		{"direct example", "例如 " + directLine, directLine, []int{320}, false},
		{"list", "- Requires #11\r\n- Related #99\r\n- Depends on #12", "- Requires #11\n- Depends on #12", []int{11, 12}, true},
		{"table", table, row, []int{11, 12}, true},
		{"other column", table, row, []int{11, 99}, false},
		{"other row", table, row + "\n" + other, []int{11, 13}, false},
		{"missing header", row, row, []int{11}, false},
		{"sentence", "Adds the UI. This requires #11 to be merged first.", "This requires #11 to be merged first.", []int{11}, true},
		{"reference first", "#11 必須先合併。", "#11 必須先合併。", []int{11}, true},
		{"annotated", "Blocked by #11 (API) and #12 (DB)", "Blocked by #11 (API) and #12 (DB)", []int{11, 12}, true},
		{"parenthesized", "拆自 #99。前置 PR 須先合併（#11、#12）。", "拆自 #99。前置 PR 須先合併（#11、#12）。", []int{11, 12}, true},
		{"split parent", "拆自 #99。前置 PR 須先合併（#11、#12）。", "拆自 #99。前置 PR 須先合併（#11、#12）。", []int{11, 99}, false},
		{"blank between", "Requires #11\n\nRequires #12", "Requires #11\n\nRequires #12", []int{11, 12}, true},
		{"aside", "Requires #11 (see #12)", "Requires #11 (see #12)", []int{11}, true},
		{"other sentence", "Requires #11. Related #12.", "Requires #11. Related #12.", []int{11, 12}, false},
		{"row fragment", "| #251 | Requires #13 |", "Requires #13", []int{13}, false},
		{"related", "Requires #11 (see #12)", "Requires #11 (see #12)", []int{11, 12}, false},
		{"truncated", "Requires #110", "Requires #11", []int{11}, false},
		{"missing quote", "Requires #11\nRequires #12", "Requires #11", []int{11, 12}, false},
		{"foreign", "Requires org/repo#11", "Requires org/repo#11", []int{11}, false},
		{"quote", "> Requires #11", "Requires #11", []int{11}, false},
		{"code", "```\nRequires #11\n```", "Requires #11", []int{11}, false},
		{"inline", "Requires `#11`", "Requires `#11`", []int{11}, false},
		{"self", "Requires #250", "Requires #250", []int{250}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := dependencyReport{Status: "blocked", Reason: "dependency", BlockedBy: tc.ids, Evidence: tc.quote}
			if err := r.validate(250, issueProse(tc.body)); (err == nil) != tc.valid {
				t.Fatalf("validate = %v, want valid=%v", err, tc.valid)
			}
		})
	}
}

func TestDependencyRetryAndResume(t *testing.T) {
	f := hufuDependencies()
	f.issues[250].body = "Requires #205\nRequires #246"
	ctx := context.WithValue(t.Context(), forgeContextKey{}, f)
	var out bytes.Buffer
	l, _ := newTestIssueLoop(f, &out, "codex")
	status, err := l.queryOnce(ctx, 250)
	if err != nil {
		t.Fatal(err)
	}
	data := []byte(`{"status":"blocked","reason":"dependency","blocked_by":[205,246],"evidence":"Requires #205\nRequires #246"}`)
	// The original poll saw both lines, but the next successful read won't.
	f.issues[250].body = "Requires #205"
	f.transientLeft["issue:246"] = 1
	detail, err := l.agentDependency(ctx, status, data)
	if err != nil || !strings.Contains(detail, "does not match") || len(l.dependencies.Reports) != 0 || !slices.Equal(f.issueCalls, []int{250, 205, 250}) {
		t.Fatalf("stale report: %q %v reads=%v", detail, err, f.issueCalls)
	}
	f.issues[250].body = status.Issue.Body
	_, err = l.agentDependency(ctx, status, data)
	var d deferredTrackingIssue
	if !errors.As(err, &d) {
		t.Fatal(err)
	}
	resumed, _ := newTestIssueLoop(f, &out, "codex")
	resumed.prepareDependencies(prLoopOptions{jobProgress: &loopProgress{Dependencies: &l.dependencies}})
	f.issues[205].state = "CLOSED"
	open, err := resumed.openDependencies(ctx, status)
	if err != nil || !slices.Equal(open, []string{f.repo.URL + "/issues/246"}) {
		t.Fatalf("resumed: %v %v", open, err)
	}
	f.issues[250].body = "No dependencies"
	f.transientLeft["issue:246"] = 1
	open, err = resumed.openDependencies(ctx, status)
	if err != nil || len(open) != 0 {
		t.Fatalf("stale after retry: %v %v", open, err)
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	f.transientLeft["issue:205"] = 1
	if _, err := l.agentDependency(cancelled, status, data); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
}
