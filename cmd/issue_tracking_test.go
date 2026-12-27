package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestIssueLoopTrackingFlagValidation(t *testing.T) {
	// Invalid --tracking value on issue-loop fails validation.
	cmd := newIssueLoopCommand()
	cmd.SetArgs([]string{"1", "--repo", "owner/repo", "--agent", "codex", "--tracking", "bogus", "--dry-run"})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "invalid --tracking") {
		t.Fatalf("expected invalid --tracking error, got %v", err)
	}

	// pr-loop does not expose --tracking and remains unaffected.
	prCmd := newPRLoopCommand()
	if prCmd.Flags().Lookup("tracking") != nil {
		t.Fatal("pr-loop must not define --tracking")
	}

	// Valid --tracking values pass validate().
	for _, v := range []string{"", "expand", "defer"} {
		o := prLoopOptions{
			Tracking:           v,
			DraftAgent:         "codex",
			ReadyAgent:         "codex",
			DraftCommand:       "/draft {pr}",
			ReadyCommand:       "/ready {pr}",
			DraftAgentMode:     "auto",
			ReadyAgentMode:     "auto",
			PollInterval:       time.Second,
			StablePolls:        1,
			MaxActions:         1,
			AgentStartTimeout:  time.Second,
			TaskReceiptTimeout: time.Second,
		}
		if err := o.validate(); err != nil {
			t.Fatalf("validate(%q) failed: %v", v, err)
		}
	}
}

func TestIssueLoopTrackingParseURLAndCycleHelpers(t *testing.T) {
	repo := issueLoopRepository{URL: "https://github.com/kjelly/hufu"}
	cases := []struct {
		url    string
		wantN  int
		wantOK bool
	}{
		{"https://github.com/kjelly/hufu/issues/250", 250, true},
		{"https://github.com/kjelly/hufu/issues/250/", 0, false},
		{"https://github.com/kjelly/hufu/issues/250?x=1", 0, false},
		{"https://github.com/kjelly/hufu/issues/250#top", 0, false},
		{"https://github.com/kjelly/other/issues/250", 0, false},
		{"https://github.com/kjelly/hufu/pull/250", 0, false},
		{"https://github.com/kjelly/hufu/issues/0", 0, false},
	}
	for _, tc := range cases {
		n, ok := repo.parseIssueURL(tc.url)
		if n != tc.wantN || ok != tc.wantOK {
			t.Errorf("parseIssueURL(%q) = (%d, %v), want (%d, %v)", tc.url, n, ok, tc.wantN, tc.wantOK)
		}
	}

	cycle := findDependencyCycle([]int{250, 251, 252}, map[int][]int{
		250: {251},
		251: {250},
	})
	if formatIssueCycle(cycle) != "#250 -> #251 -> #250" {
		t.Fatalf("unexpected cycle: %v", cycle)
	}

	if got := findDependencyCycle([]int{250, 251}, map[int][]int{250: {251}, 251: {999}}); len(got) != 0 {
		t.Fatalf("expected no cycle, got %v", got)
	}
}

func TestParseTrackingAcceptance(t *testing.T) {
	if _, err := parseTrackingAcceptance([]byte(`{"issue":207,"passed":true,"summary":"ok","gaps":["missing"]}`), 207); err == nil {
		t.Fatal("expected contradictory report error")
	}
	if _, err := parseTrackingAcceptance([]byte(`{"issue":999,"passed":true,"summary":"ok","gaps":[]}`), 207); err == nil {
		t.Fatal("expected issue mismatch error")
	}
	if _, err := parseTrackingAcceptance([]byte(`{"issue":207,"passed":true,"summary":"   ","gaps":[]}`), 207); err == nil {
		t.Fatal("expected empty summary error")
	}
	rep, err := parseTrackingAcceptance([]byte(`{"issue":207,"passed":false,"summary":"incomplete","gaps":[]}`), 207)
	if err != nil || rep.Passed || !slices.Equal(rep.Gaps, []string{"incomplete"}) {
		t.Fatalf("unexpected failed report: %+v err=%v", rep, err)
	}
	rep, err = parseTrackingAcceptance([]byte(`{"issue":207,"passed":true,"summary":"all met","gaps":["  "]}`), 207)
	if err != nil || !rep.Passed || len(rep.Gaps) != 0 {
		t.Fatalf("unexpected passed report: %+v err=%v", rep, err)
	}
}

type trackingTestIssue struct {
	body     string
	state    string
	labels   []string
	subURLs  []string
	blockers []string
	pr       issueLoopPR
}

type trackingTestForge struct {
	loopForge
	mu             sync.Mutex
	repo           issueLoopRepository
	issues         map[int]*trackingTestIssue
	closed         []int
	closeComments  map[int]string
	transientLeft  map[string]int
	onAfterAccept  func(number int)
	relationsCalls []string
	issueCalls     []int
	closeCalls     []int
}

func newTrackingTestForge(ownerRepo string) *trackingTestForge {
	return &trackingTestForge{
		repo: issueLoopRepository{
			ID:   "repo-id",
			URL:  "https://github.com/" + ownerRepo,
			host: "github.com",
			path: ownerRepo,
			Default: struct{ Name string }{
				Name: "main",
			},
		},
		issues:        make(map[int]*trackingTestIssue),
		closeComments: make(map[int]string),
		transientLeft: make(map[string]int),
	}
}

func (f *trackingTestForge) name() string { return "github" }

func (f *trackingTestForge) validateSelector(string) error { return nil }

func (f *trackingTestForge) repository(context.Context, string) (issueLoopRepository, error) {
	return f.repo, nil
}

func (f *trackingTestForge) issue(_ context.Context, _ issueLoopRepository, number int, _ time.Duration) (issueLoopStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := fmt.Sprintf("issue:%d", number)
	if f.transientLeft[key] > 0 {
		f.transientLeft[key]--
		return issueLoopStatus{}, networkExitError("Post https://api.github.com/graphql: connection reset by peer")
	}
	f.issueCalls = append(f.issueCalls, number)
	iss, ok := f.issues[number]
	if !ok {
		// GitHub answers an unknown or pull request number with a null node.
		return issueLoopStatus{}, fmt.Errorf("query GitHub issue #%d: %w", number, errIssueNotFound)
	}
	var st issueLoopStatus
	st.Issue.Number = number
	st.Issue.Body = iss.body
	st.Issue.URL = fmt.Sprintf("%s/issues/%d", f.repo.URL, number)
	st.Issue.State = iss.state
	for _, lbl := range iss.labels {
		st.Issue.Labels.Nodes = append(st.Issue.Labels.Nodes, struct{ Name string }{Name: lbl})
	}
	st.Issue.SubIssues.TotalCount = len(iss.subURLs)
	if iss.pr.Number != 0 {
		st.Issue.Linked.TotalCount = 1
		st.Issue.Linked.Nodes = []issueLoopPR{iss.pr}
	}
	return st, nil
}

func (f *trackingTestForge) linkedPR(_ issueLoopRepository, status issueLoopStatus) (issueLoopPR, error) {
	if len(status.Issue.Linked.Nodes) == 1 {
		return status.Issue.Linked.Nodes[0], nil
	}
	return issueLoopPR{}, nil
}

func (f *trackingTestForge) relations(_ context.Context, _ issueLoopRepository, number int, relation string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := fmt.Sprintf("%s:%d", relation, number)
	if f.transientLeft[key] > 0 {
		f.transientLeft[key]--
		return nil, networkExitError("Get https://api.github.com: connection reset by peer")
	}
	f.relationsCalls = append(f.relationsCalls, key)
	iss, ok := f.issues[number]
	if !ok {
		return nil, fmt.Errorf("missing issue #%d", number)
	}
	var raw []string
	switch relation {
	case "sub_issues":
		raw = iss.subURLs
	case "dependencies/blocked_by":
		raw = iss.blockers
	}
	var open []string
	for _, u := range raw {
		if n, same := f.repo.parseIssueURL(u); same {
			if child, exists := f.issues[n]; exists && child.state == "CLOSED" {
				continue
			}
		}
		open = append(open, u)
	}
	return open, nil
}

func (f *trackingTestForge) closeIssue(_ context.Context, _ issueLoopRepository, number int, comment string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closeCalls = append(f.closeCalls, number)
	f.closed = append(f.closed, number)
	f.closeComments[number] = comment
	if iss, ok := f.issues[number]; ok {
		iss.state = "CLOSED"
	}
	return nil
}

func networkExitError(stderr string) error {
	cmd := exec.Command("sh", "-c", "printf '%s' \"$1\" >&2; exit 1", "sh", stderr)
	_, err := cmd.Output()
	return err
}

// setupAcceptanceAgent creates an isolated tmux server and a tiny python
// agent script that writes acceptance.json according to a per-issue map file.
func setupAcceptanceAgent(t *testing.T) (dir, agentCmd string, writeDecision func(issue int, body string)) {
	t.Helper()
	dir = t.TempDir()
	// Go 1.27 includes GOTMPDIR and the test name in the Unix socket path.
	socket := filepath.Join(dir, "s")
	t.Setenv("TMUX", socket+",1,0")
	t.Setenv("TMUX_PANE", "")
	// Ensure no inherited TMUX interferes and clean up our socket after test.
	t.Cleanup(func() {
		_ = exec.Command("tmux", "-S", socket, "kill-server").Run()
	})
	decisionsDir := filepath.Join(dir, "decisions")
	if err := os.MkdirAll(decisionsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	agentPath := filepath.Join(dir, "accept-agent")
	script := `#!/usr/bin/env python3
import json, pathlib, re, sys
decisions = pathlib.Path(sys.argv[1])
hook_flag = pathlib.Path(sys.argv[2])
prompt = input("> ")
m = re.search(r'task at "([^"]+)"', prompt)
task_path = pathlib.Path(m.group(1))
task = task_path.read_text()
receipt = pathlib.Path(json.loads(task.split("create the empty directory ", 1)[1].split(" to confirm receipt", 1)[0]))
receipt.mkdir()
report = pathlib.Path(json.loads(task.split("write only the report to ", 1)[1].split(" as JSON", 1)[0]))
issue_m = re.search(r'/issues/(\d+)', task)
num = issue_m.group(1)
dec_file = decisions / f"{num}.json"
body = dec_file.read_text() if dec_file.exists() else json.dumps({"issue": int(num), "passed": True, "summary": f"verified #{num}", "gaps": []})
tmp = report.with_suffix(".tmp")
tmp.write_text(body)
tmp.replace(report)
(hook_flag / f"accepted-{num}").write_text(str(len(list(hook_flag.glob(f"accepted-{num}*"))) + 1))
`
	if err := os.WriteFile(agentPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	hookDir := filepath.Join(dir, "hooks")
	if err := os.MkdirAll(hookDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeDecision = func(issue int, body string) {
		if err := os.WriteFile(filepath.Join(decisionsDir, fmt.Sprintf("%d.json", issue)), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir, shellQuote(agentPath) + " " + shellQuote(decisionsDir) + " " + shellQuote(hookDir), writeDecision
}

func newTestIssueLoop(f *trackingTestForge, out *bytes.Buffer, agentCmd string) (*issueLoop, *managedPRAgents) {
	opts := prLoopOptions{
		DraftAgent:         agentCmd,
		ReadyAgent:         agentCmd,
		DraftAgentMode:     "interactive",
		ReadyAgentMode:     "interactive",
		PollInterval:       20 * time.Millisecond,
		StablePolls:        1,
		MaxActions:         5,
		AgentStartTimeout:  5 * time.Second,
		TaskReceiptTimeout: 5 * time.Second,
		PhaseTimeout:       10 * time.Second,
		SubmitDelay:        20 * time.Millisecond,
	}
	l := &issueLoop{repo: f.repo, options: opts, out: out, agent: agentCmd}
	managed := &managedPRAgents{executor: loopExecutor(opts), options: opts, out: out}
	return l, managed
}

func TestIssueLoopTrackingRecursiveAndBlockedBy(t *testing.T) {
	_, agentCmd, _ := setupAcceptanceAgent(t)
	f := newTrackingTestForge("kjelly/hufu")
	u := func(n int) string { return fmt.Sprintf("%s/issues/%d", f.repo.URL, n) }

	// #207 -> #210 (tracking) -> [#251 blocked by #252, #252 runnable], plus cross-repo sub-issue #99.
	f.issues[207] = &trackingTestIssue{state: "OPEN", subURLs: []string{u(210)}}
	f.issues[210] = &trackingTestIssue{state: "OPEN", subURLs: []string{u(251), u(252)}}
	f.issues[251] = &trackingTestIssue{state: "OPEN", blockers: []string{u(252)}}
	f.issues[252] = &trackingTestIssue{state: "OPEN"}

	var out bytes.Buffer
	l, managed := newTestIssueLoop(f, &out, agentCmd)
	var leafOrder []int
	tr := &trackingRunner{
		attempted:     make(map[int]string),
		simulatedDone: make(map[int]bool),
		runLeaf: func(_ context.Context, num int, _ bool, _ *issueLoopStatus) (bool, error) {
			leafOrder = append(leafOrder, num)
			f.issues[num].state = "CLOSED"
			return false, nil
		},
	}
	ctx := context.WithValue(context.Background(), forgeContextKey{}, f)
	if err := l.processTracking(ctx, 207, []int{207}, managed, tr); err != nil {
		t.Fatalf("processTracking failed: %v\n%s", err, out.String())
	}
	if !slices.Equal(leafOrder, []int{252, 251}) {
		t.Fatalf("leaf order = %v, want [252 251]", leafOrder)
	}
	if !slices.Equal(f.closed, []int{210, 207}) {
		t.Fatalf("closed order = %v, want [210 207]", f.closed)
	}
	if !strings.Contains(out.String(), "#207 -> #210 -> sub-issue #252") {
		t.Fatalf("missing chain output:\n%s", out.String())
	}

	// Pure external blocker is never dispatched; parent is deferred.
	f2 := newTrackingTestForge("kjelly/hufu")
	f2.issues[207] = &trackingTestIssue{state: "OPEN", labels: []string{"tracking"}, blockers: []string{"https://github.com/other/repo/issues/55"}}
	out.Reset()
	l2, managed2 := newTestIssueLoop(f2, &out, agentCmd)
	dispatched := false
	tr2 := &trackingRunner{
		attempted:     make(map[int]string),
		simulatedDone: make(map[int]bool),
		runLeaf: func(context.Context, int, bool, *issueLoopStatus) (bool, error) {
			dispatched = true
			return false, nil
		},
	}
	ctx2 := context.WithValue(context.Background(), forgeContextKey{}, f2)
	err := l2.processTracking(ctx2, 207, []int{207}, managed2, tr2)
	var def deferredTrackingIssue
	if !errors.As(err, &def) || !strings.Contains(def.reason, "open blocking issues") || dispatched {
		t.Fatalf("expected pure blocker deferral without dispatch, got err=%v dispatched=%v", err, dispatched)
	}

	// Cross-repo sub-issue is never dispatched; parent is deferred.
	f3 := newTrackingTestForge("kjelly/hufu")
	f3.issues[207] = &trackingTestIssue{state: "OPEN", subURLs: []string{"https://github.com/other/repo/issues/99"}}
	l3, managed3 := newTestIssueLoop(f3, &out, agentCmd)
	ctx3 := context.WithValue(context.Background(), forgeContextKey{}, f3)
	err = l3.processTracking(ctx3, 207, []int{207}, managed3, tr2)
	if !errors.As(err, &def) || !strings.Contains(def.reason, "other/repo/issues/99") || dispatched {
		t.Fatalf("expected cross-repo sub-issue deferral, got err=%v dispatched=%v", err, dispatched)
	}
}

func TestIssueLoopTrackingRetriesChildBlockedBySibling(t *testing.T) {
	_, agentCmd, _ := setupAcceptanceAgent(t)
	f := newTrackingTestForge("kjelly/hufu")
	u := func(n int) string { return fmt.Sprintf("%s/issues/%d", f.repo.URL, n) }
	// #207 -> #210 (tracking) whose only child #251 is blocked by sibling #253.
	f.issues[207] = &trackingTestIssue{state: "OPEN", subURLs: []string{u(210), u(253)}}
	f.issues[210] = &trackingTestIssue{state: "OPEN", subURLs: []string{u(251)}}
	f.issues[251] = &trackingTestIssue{state: "OPEN", blockers: []string{u(253)}}
	f.issues[253] = &trackingTestIssue{state: "OPEN"}

	var out bytes.Buffer
	l, managed := newTestIssueLoop(f, &out, agentCmd)
	var leafOrder []int
	tr := &trackingRunner{
		attempted:     make(map[int]string),
		simulatedDone: make(map[int]bool),
		runLeaf: func(_ context.Context, num int, _ bool, _ *issueLoopStatus) (bool, error) {
			leafOrder = append(leafOrder, num)
			f.issues[num].state = "CLOSED"
			return false, nil
		},
	}
	ctx := context.WithValue(context.Background(), forgeContextKey{}, f)
	if err := l.processTracking(ctx, 207, []int{207}, managed, tr); err != nil {
		t.Fatalf("processTracking failed: %v\n%s", err, out.String())
	}
	if !slices.Equal(leafOrder, []int{253, 251}) {
		t.Fatalf("leaf order = %v, want [253 251]", leafOrder)
	}
	if !slices.Equal(f.closed, []int{210, 207}) {
		t.Fatalf("closed order = %v, want [210 207]", f.closed)
	}
	if !strings.Contains(out.String(), "sub-issue #210 deferred for open blockers") {
		t.Fatalf("missing blocker deferral log:\n%s", out.String())
	}
}

// Waking a parent after a prerequisite completes retries the wait, not a
// sub-issue that already failed in this batch.
func TestIssueLoopTrackingReentrySkipsFailedChild(t *testing.T) {
	_, agentCmd, _ := setupAcceptanceAgent(t)
	f := newTrackingTestForge("kjelly/hufu")
	u := func(n int) string { return fmt.Sprintf("%s/issues/%d", f.repo.URL, n) }
	// #207 -> #250 (waits for #205), #260 (reports a plain blocker).
	f.issues[207] = &trackingTestIssue{state: "OPEN", subURLs: []string{u(250), u(260)}}
	f.issues[250] = &trackingTestIssue{state: "OPEN", blockers: []string{u(205)}}
	f.issues[205] = &trackingTestIssue{state: "OPEN"}
	f.issues[260] = &trackingTestIssue{state: "OPEN"}

	var out bytes.Buffer
	l, managed := newTestIssueLoop(f, &out, agentCmd)
	var leafOrder []int
	tr := &trackingRunner{
		attempted:     make(map[int]string),
		simulatedDone: make(map[int]bool),
		runLeaf: func(_ context.Context, num int, _ bool, _ *issueLoopStatus) (bool, error) {
			leafOrder = append(leafOrder, num)
			if num == 260 {
				return false, deferredTrackingIssue{reason: "reported a blocker: decision needed", plain: true}
			}
			f.issues[num].state = "CLOSED"
			return false, nil
		},
	}
	ctx := context.WithValue(context.Background(), forgeContextKey{}, f)
	var def deferredTrackingIssue
	if err := l.processTracking(ctx, 207, []int{207}, managed, tr); !errors.As(err, &def) || !slices.Equal(def.deps, []int{205}) {
		t.Fatalf("expected deferred parent waiting for #205, got %v\n%s", err, out.String())
	}
	if !slices.Equal(leafOrder, []int{260}) {
		t.Fatalf("leaf order = %v, want [260]", leafOrder)
	}

	// #205 merges and the batch re-enters #207 to retry the recorded wait.
	f.issues[205].state = "CLOSED"
	if err := l.processTracking(ctx, 207, []int{207}, managed, tr); !errors.As(err, &def) || !strings.Contains(def.reason, "sub-issue #260 failed") {
		t.Fatalf("expected #260 failure to keep the parent deferred, got %v\n%s", err, out.String())
	}
	if !slices.Equal(leafOrder, []int{260, 250}) {
		t.Fatalf("leaf order after wake = %v, want [260 250]; a failed sub-issue was dispatched again", leafOrder)
	}
	if f.issues[250].state != "CLOSED" || f.issues[207].state != "OPEN" {
		t.Fatalf("states = #250 %s, #207 %s; want #250 closed and the parent deferred by #260",
			f.issues[250].state, f.issues[207].state)
	}
}

func TestIssueLoopResolveRechecksBlockedIssue(t *testing.T) {
	_, agentCmd, _ := setupAcceptanceAgent(t)
	f := newTrackingTestForge("kjelly/hufu")
	u := func(n int) string { return fmt.Sprintf("%s/issues/%d", f.repo.URL, n) }
	f.issues[250] = &trackingTestIssue{
		state:    "OPEN",
		blockers: []string{u(253)},
		pr:       issueLoopPR{Number: 251, URL: fmt.Sprintf("%s/pull/251", f.repo.URL), State: "OPEN"},
	}
	f.issues[253] = &trackingTestIssue{state: "OPEN"}
	f.transientLeft["issue:250"] = 1

	var out bytes.Buffer
	l, _ := newTestIssueLoop(f, &out, agentCmd)
	l.options.DryRun = true
	ctx := context.WithValue(context.Background(), forgeContextKey{}, f)

	// The relations read is retried after a transient failure, then the open
	// blocker defers the explicitly listed issue without starting the agent.
	_, err := l.resolve(ctx, 250, nil, false, nil)
	var def deferredTrackingIssue
	if !errors.As(err, &def) || def.retryable || !strings.Contains(def.reason, "open blocking issues") {
		t.Fatalf("expected blocked issue deferral, got %v\n%s", err, out.String())
	}
	if want := "Issue #250 deferred: open blocking issues: " + u(253); !strings.Contains(def.summary(250), want) {
		t.Fatalf("unexpected batch summary %q, want %q", def.summary(250), want)
	}
	if strings.Contains(out.String(), "/pull/251") {
		t.Fatalf("open blocker must win over the open PR:\n%s", out.String())
	}

	// Once the blocker closes, the same batch item is handed to its open PR.
	f.issues[253].state = "CLOSED"
	out.Reset()
	if pr, err := l.resolve(ctx, 250, nil, false, nil); err != nil || pr != 251 ||
		!strings.Contains(out.String(), "existing PR "+fmt.Sprintf("%s/pull/251", f.repo.URL)) {
		t.Fatalf("resolve after unblock = %d, %v\n%s", pr, err, out.String())
	}
}

func TestIssueLoopTrackingAcceptanceGuards(t *testing.T) {
	_, agentCmd, writeDecision := setupAcceptanceAgent(t)

	// Case 1: acceptance fails with gaps -> parent stays open and gaps are reported.
	f := newTrackingTestForge("kjelly/hufu")
	f.issues[206] = &trackingTestIssue{state: "OPEN", labels: []string{"tracking"}}
	writeDecision(206, `{"issue":206,"passed":false,"summary":"missing docs","gaps":["README not updated"]}`)
	var out bytes.Buffer
	l, managed := newTestIssueLoop(f, &out, agentCmd)
	tr := &trackingRunner{attempted: make(map[int]string), simulatedDone: make(map[int]bool)}
	ctx := context.WithValue(context.Background(), forgeContextKey{}, f)
	err := l.processTracking(ctx, 206, []int{206}, managed, tr)
	var def deferredTrackingIssue
	if !errors.As(err, &def) || !strings.Contains(def.reason, "README not updated") {
		t.Fatalf("expected acceptance gap deferral, got %v\n%s", err, out.String())
	}
	if len(f.closed) != 0 || f.issues[206].state != "OPEN" {
		t.Fatalf("parent must remain open when acceptance fails: closed=%v", f.closed)
	}

	// Case 2: invalid/contradictory acceptance report -> parent stays open.
	writeDecision(206, `{"issue":206,"passed":true,"summary":"looks good","gaps":["still missing X"]}`)
	err = l.processTracking(ctx, 206, []int{206}, managed, tr)
	if !errors.As(err, &def) || !strings.Contains(def.reason, "contradictory") {
		t.Fatalf("expected contradictory report deferral, got %v", err)
	}
	if len(f.closed) != 0 {
		t.Fatalf("parent must remain open on contradictory report: closed=%v", f.closed)
	}

	// Case 3: newly added sub-issue appears after acceptance -> parent NOT closed,
	// new sub-issue processed first, then re-accepted and closed.
	f2 := newTrackingTestForge("kjelly/hufu")
	f2.issues[207] = &trackingTestIssue{state: "OPEN", labels: []string{"tracking"}}
	f2.issues[255] = &trackingTestIssue{state: "OPEN"}
	writeDecision(207, `{"issue":207,"passed":true,"summary":"all clear","gaps":[]}`)
	// Wrap issueForge so the post-acceptance query returns a newly added sub-issue #255 once.
	postAdded := false
	wrapper := &postAcceptForge{
		trackingTestForge: f2,
		onIssue: func(num int) {
			if num == 207 && !postAdded {
				f2.mu.Lock()
				calls := 0
				for _, c := range f2.issueCalls {
					if c == 207 {
						calls++
					}
				}
				f2.mu.Unlock()
				if calls == 1 {
					// Next issue(207) call is the post-acceptance re-query.
					postAdded = true
					f2.mu.Lock()
					f2.issues[207].subURLs = []string{f2.repo.URL + "/issues/255"}
					f2.mu.Unlock()
				}
			}
		},
	}
	var leafOrder []int
	out.Reset()
	l2, managed2 := newTestIssueLoop(f2, &out, agentCmd)
	tr2 := &trackingRunner{
		attempted:     make(map[int]string),
		simulatedDone: make(map[int]bool),
		runLeaf: func(_ context.Context, num int, _ bool, _ *issueLoopStatus) (bool, error) {
			leafOrder = append(leafOrder, num)
			f2.mu.Lock()
			f2.issues[num].state = "CLOSED"
			f2.mu.Unlock()
			return false, nil
		},
	}
	ctx2 := context.WithValue(context.Background(), forgeContextKey{}, wrapper)
	if err := l2.processTracking(ctx2, 207, []int{207}, managed2, tr2); err != nil {
		t.Fatalf("expected retry after new sub-issue, got %v\n%s", err, out.String())
	}
	if !slices.Equal(leafOrder, []int{255}) {
		t.Fatalf("expected newly added #255 to be processed, got %v", leafOrder)
	}
	if !slices.Equal(f2.closed, []int{207}) {
		t.Fatalf("expected #207 closed after #255 finished, got %v", f2.closed)
	}
	if !strings.Contains(out.String(), "newly added open sub-issues") {
		t.Fatalf("missing newly added sub-issue log:\n%s", out.String())
	}
}

type postAcceptForge struct {
	*trackingTestForge
	onIssue func(num int)
}

func (p *postAcceptForge) issue(ctx context.Context, repo issueLoopRepository, number int, timeout time.Duration) (issueLoopStatus, error) {
	if p.onIssue != nil {
		p.onIssue(number)
	}
	return p.trackingTestForge.issue(ctx, repo, number, timeout)
}

func TestIssueLoopTrackingAcceptanceWithoutManagedAgents(t *testing.T) {
	_, agentCmd, _ := setupAcceptanceAgent(t)
	f := newTrackingTestForge("kjelly/hufu")
	f.issues[206] = &trackingTestIssue{state: "OPEN", labels: []string{"tracking"}}
	f.issues[207] = &trackingTestIssue{state: "OPEN", labels: []string{"tracking"}}

	// An issue-loop whose implementation runs native commands has no managed
	// agent for the batch; the acceptance reviewer still uses its agent pane.
	var out bytes.Buffer
	opts := prLoopOptions{
		GenericPrompts:     true,
		DraftCommand:       "draft {prompt}",
		ReadyCommand:       "ready {prompt}",
		Reviewer:           reviewAgent{Program: agentCmd, Mode: "interactive"},
		PollInterval:       20 * time.Millisecond,
		MaxActions:         5,
		AgentStartTimeout:  5 * time.Second,
		TaskReceiptTimeout: 5 * time.Second,
		PhaseTimeout:       10 * time.Second,
		SubmitDelay:        20 * time.Millisecond,
	}
	l := &issueLoop{repo: f.repo, options: opts, out: &out}
	tr := &trackingRunner{attempted: make(map[int]string), simulatedDone: make(map[int]bool)}
	ctx := context.WithValue(context.Background(), forgeContextKey{}, f)
	if err := l.processTracking(ctx, 206, []int{206}, nil, tr); err != nil {
		t.Fatalf("expected acceptance without managed agents, got %v\n%s", err, out.String())
	}
	if !slices.Equal(f.closed, []int{206}) {
		t.Fatalf("expected #206 closed after acceptance, got %v", f.closed)
	}

	// The same batch without a reviewer agent cannot verify the parent: it
	// defers with an actionable reason instead of launching an empty pane.
	opts.Reviewer = reviewAgent{}
	l.options = opts
	var def deferredTrackingIssue
	err := l.processTracking(ctx, 207, []int{207}, nil, tr)
	if !errors.As(err, &def) || !strings.Contains(def.reason, "needs a reviewer agent") {
		t.Fatalf("expected missing reviewer deferral, got %v\n%s", err, out.String())
	}
	if len(f.closed) != 1 || f.issues[207].state != "OPEN" {
		t.Fatalf("parent must stay open without a reviewer: closed=%v", f.closed)
	}
}

func TestIssueLoopTrackingChildFailureNeedsHumanAndCycles(t *testing.T) {
	_, agentCmd, _ := setupAcceptanceAgent(t)

	// Sub-issue failure defers parent with reason.
	f := newTrackingTestForge("kjelly/hufu")
	u := func(n int) string { return fmt.Sprintf("%s/issues/%d", f.repo.URL, n) }
	f.issues[207] = &trackingTestIssue{state: "OPEN", subURLs: []string{u(250)}}
	f.issues[250] = &trackingTestIssue{state: "OPEN"}
	var out bytes.Buffer
	l, managed := newTestIssueLoop(f, &out, agentCmd)
	tr := &trackingRunner{
		attempted:     make(map[int]string),
		simulatedDone: make(map[int]bool),
		runLeaf: func(context.Context, int, bool, *issueLoopStatus) (bool, error) {
			return false, errors.New("boom")
		},
	}
	ctx := context.WithValue(context.Background(), forgeContextKey{}, f)
	err := l.processTracking(ctx, 207, []int{207}, managed, tr)
	var def deferredTrackingIssue
	if !errors.As(err, &def) || !strings.Contains(def.reason, "sub-issue #250 failed: boom") {
		t.Fatalf("expected child failure deferral, got %v", err)
	}
	if len(f.closed) != 0 {
		t.Fatalf("parent must stay open when child fails")
	}

	// Sub-issue needs-human defers parent with reason. A new batch starts with
	// a fresh attempted map; failures are final only within one batch.
	tr = &trackingRunner{
		attempted:     make(map[int]string),
		simulatedDone: make(map[int]bool),
		runLeaf:       func(context.Context, int, bool, *issueLoopStatus) (bool, error) { return true, nil },
	}
	err = l.processTracking(ctx, 207, []int{207}, managed, tr)
	if !errors.As(err, &def) || !strings.Contains(def.reason, "needs human intervention") {
		t.Fatalf("expected needs-human deferral, got %v", err)
	}

	// Parent-child cycle: #207 -> #210 -> #207.
	f2 := newTrackingTestForge("kjelly/hufu")
	f2.issues[207] = &trackingTestIssue{state: "OPEN", subURLs: []string{u(210)}}
	f2.issues[210] = &trackingTestIssue{state: "OPEN", subURLs: []string{u(207)}}
	l2, managed2 := newTestIssueLoop(f2, &out, agentCmd)
	ctx2 := context.WithValue(context.Background(), forgeContextKey{}, f2)
	err = l2.processTracking(ctx2, 207, []int{207}, managed2, tr)
	if !errors.As(err, &def) || !strings.Contains(def.reason, "dependency cycle: #207 -> #210 -> #207") {
		t.Fatalf("expected ancestor cycle deferral, got %v", err)
	}

	// Sibling blocked-by cycle: #250 <-> #251.
	f3 := newTrackingTestForge("kjelly/hufu")
	f3.issues[207] = &trackingTestIssue{state: "OPEN", subURLs: []string{u(250), u(251)}}
	f3.issues[250] = &trackingTestIssue{state: "OPEN", blockers: []string{u(251)}}
	f3.issues[251] = &trackingTestIssue{state: "OPEN", blockers: []string{u(250)}}
	l3, managed3 := newTestIssueLoop(f3, &out, agentCmd)
	ctx3 := context.WithValue(context.Background(), forgeContextKey{}, f3)
	tr3 := &trackingRunner{attempted: make(map[int]string), simulatedDone: make(map[int]bool)}
	err = l3.processTracking(ctx3, 207, []int{207}, managed3, tr3)
	if !errors.As(err, &def) || !strings.Contains(def.reason, "dependency cycle: #250 -> #251 -> #250") {
		t.Fatalf("expected sibling cycle deferral, got %v", err)
	}
}

func TestIssueLoopTrackingTransientQueryRetry(t *testing.T) {
	_, agentCmd, _ := setupAcceptanceAgent(t)
	f := newTrackingTestForge("kjelly/hufu")
	f.issues[206] = &trackingTestIssue{state: "OPEN", labels: []string{"tracking"}}
	f.transientLeft["issue:206"] = 1
	f.transientLeft["dependencies/blocked_by:206"] = 1

	var out bytes.Buffer
	l, managed := newTestIssueLoop(f, &out, agentCmd)
	l.options.PollInterval = 10 * time.Millisecond
	tr := &trackingRunner{attempted: make(map[int]string), simulatedDone: make(map[int]bool)}
	ctx := context.WithValue(context.Background(), forgeContextKey{}, f)
	if err := l.processTracking(ctx, 206, []int{206}, managed, tr); err != nil {
		t.Fatalf("expected transient retries to recover, got %v\n%s", err, out.String())
	}
	if !slices.Equal(f.closed, []int{206}) {
		t.Fatalf("expected #206 closed once, got %v", f.closed)
	}
	if len(f.closeCalls) != 1 {
		t.Fatalf("closeIssue called %d times, want 1", len(f.closeCalls))
	}
	if !strings.Contains(out.String(), "retrying in") {
		t.Fatalf("expected retry log:\n%s", out.String())
	}
}

func TestIssueLoopDispatchReadsRetryTransientFailure(t *testing.T) {
	_, agentCmd, _ := setupAcceptanceAgent(t)
	ctxFor := func(f *trackingTestForge) (context.Context, *issueLoop, *bytes.Buffer) {
		var out bytes.Buffer
		l, _ := newTestIssueLoop(f, &out, agentCmd)
		return context.WithValue(context.Background(), forgeContextKey{}, f), l, &out
	}

	// Before handing off to a linked Draft PR one dropped read must not abort
	// the handoff, which would fail the child and defer its tracking parent.
	f := newTrackingTestForge("kjelly/hufu")
	f.issues[250] = &trackingTestIssue{state: "OPEN", pr: issueLoopPR{
		Number: 251, URL: f.repo.URL + "/pull/251", State: "OPEN",
	}}
	f.transientLeft["issue:250"] = 1
	ctx, l, out := ctxFor(f)
	if err := l.verifyHandoff(ctx, 250, 251); err != nil {
		t.Fatalf("verify handoff after a transient read: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "retrying in") {
		t.Fatalf("handoff did not retry the read:\n%s", out.String())
	}

	// The refresh before dispatch happens after the checkout is prepared, so a
	// dropped read there must be retried instead of discarding the checkout.
	f2 := newTrackingTestForge("kjelly/hufu")
	f2.issues[250] = &trackingTestIssue{state: "OPEN"}
	f2.transientLeft["issue:250"] = 1
	ctx2, l2, out2 := ctxFor(f2)
	status, pr, err := l2.recheckLinkedPR(ctx2, 250)
	if err != nil || pr.Number != 0 || status.Issue.Number != 250 {
		t.Fatalf("recheck after a transient read = #%d pr %d, %v\n%s", status.Issue.Number, pr.Number, err, out2.String())
	}
	if !strings.Contains(out2.String(), "retrying in") {
		t.Fatalf("recheck did not retry the read:\n%s", out2.String())
	}
}

func TestIssueLoopTrackingHufuAndResume(t *testing.T) {
	for _, tc := range []struct {
		name      string
		numbers   []int
		preOpenPR bool
		resumeJob bool
		transient string
	}{
		{name: "parent-own-pr", numbers: []int{208}},
		{name: "agent-dependency", numbers: []int{207, 265, 11, 12}},
		{name: "hufu-default", numbers: []int{206, 207, 265}},
		{name: "dedup-and-existing-pr", numbers: []int{207, 250, 265}, preOpenPR: true},
		{name: "job-resume-during-child", numbers: []int{206, 207, 265}, preOpenPR: true, resumeJob: true},
		// One dropped read right after the child checkout and right before the
		// handoff to the linked Draft PR must not defer the tracking parent.
		{name: "transient-read-after-checkout", numbers: []int{206, 207, 265}, transient: "checkout"},
		{name: "transient-read-before-handoff", numbers: []int{207, 250, 265}, preOpenPR: true, transient: "handoff"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runHufuEndToEndScenario(t, tc.numbers, tc.preOpenPR, tc.resumeJob, tc.transient)
		})
	}
}

func runHufuEndToEndScenario(t *testing.T, numbers []int, preOpenPR, resumeJob bool, transient string) {
	t.Helper()
	dir := t.TempDir()
	stateDir := filepath.Join(dir, "state")
	t.Setenv("XDG_STATE_HOME", stateDir)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	// A long subtest name in t.TempDir can exceed the Unix socket path limit.
	socketDir, socketErr := os.MkdirTemp("", "tracking-")
	if socketErr != nil {
		t.Fatal(socketErr)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(socketDir); err != nil {
			t.Error(err)
		}
	})
	socket := filepath.Join(socketDir, "tmux.sock")
	t.Setenv("TMUX", socket+",1,0")
	t.Setenv("TMUX_PANE", "")
	t.Cleanup(func() { _ = exec.Command("tmux", "-S", socket, "kill-server").Run() })

	// Shared bare repo so isolated checkouts work end-to-end.
	origin := filepath.Join(dir, "origin.git")
	work := filepath.Join(dir, "seed")
	if out, err := exec.Command("git", "init", "--bare", "-b", "main", origin).CombinedOutput(); err != nil {
		t.Fatalf("git init bare: %v %s", err, out)
	}
	if out, err := exec.Command("git", "clone", origin, work).CombinedOutput(); err != nil {
		t.Fatalf("git clone: %v %s", err, out)
	}
	if err := os.WriteFile(filepath.Join(work, "README.md"), []byte("init\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"config", "user.name", "Test"},
		{"config", "user.email", "test@example.invalid"},
		{"config", "commit.gpgsign", "false"},
		{"add", "README.md"},
		{"commit", "-qm", "init"},
		{"push", "-q", "origin", "main"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", work}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	useManagedPRWorkingDirectory(t, work)
	// Point github-like URL to local bare repo via isolated global git config insteadOf.
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(dir, "git-config"))
	checkoutGit(t, work, "config", "--global", "url."+origin+".insteadOf", "https://github.com/kjelly/hufu")
	t.Setenv("HUFU_TEST_ROOT", dir)

	// Initialize state file representing GitHub state for #206, #207, #250, #265.
	type ghPR struct {
		Number int    `json:"number"`
		State  string `json:"state"`
		Draft  bool   `json:"draft"`
		Head   string `json:"head"`
	}
	type ghState struct {
		Issues    map[string]string   `json:"issues"`
		Labels    map[string][]string `json:"labels"`
		SubIssues map[string][]int    `json:"sub_issues"`
		PRs       map[string]ghPR     `json:"prs"`
		Events    []string            `json:"events"`
		// Drop one graphql read for issue 250 once armed by the marker below.
		Arm           string         `json:"arm"`
		FailGraphql   map[string]int `json:"fail_graphql"`
		CheckoutArmed bool           `json:"checkout_armed"`
		HandoffArmed  bool           `json:"handoff_armed"`
	}
	st := ghState{
		Issues: map[string]string{
			"11":  "OPEN",
			"12":  "OPEN",
			"206": "OPEN",
			"207": "OPEN",
			"208": "OPEN",
			"244": "CLOSED",
			"250": "OPEN",
			"265": "OPEN",
		},
		Labels: map[string][]string{
			"206": {"tracking"},
		},
		SubIssues: map[string][]int{
			"207": {250},
			"208": {244},
		},
		PRs:         make(map[string]ghPR),
		Events:      []string{},
		Arm:         transient,
		FailGraphql: map[string]int{},
	}
	agentDependency := slices.Equal(numbers, []int{207, 265, 11, 12})
	t.Setenv("HUFU_REPORT_DEP", "")
	if agentDependency {
		st.FailGraphql["12"] = 1
		t.Setenv("HUFU_REPORT_DEP", "1")
	}
	if preOpenPR {
		// Create branch tmux-ai/issue-250 and push it to origin so checkout succeeds.
		for _, args := range [][]string{
			{"switch", "-c", "tmux-ai/issue-250"},
			{"commit", "--allow-empty", "-qm", "wip 250"},
			{"push", "-q", "origin", "tmux-ai/issue-250", "HEAD:refs/pull/251/head"},
			{"switch", "main"},
		} {
			if out, err := exec.Command("git", append([]string{"-C", work}, args...)...).CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v %s", args, err, out)
			}
		}
		head := checkoutGit(t, work, "rev-parse", "tmux-ai/issue-250")
		st.PRs["250"] = ghPR{Number: 251, State: "DRAFT", Draft: true, Head: head}
	}
	statePath := filepath.Join(dir, "gh-state.json")
	raw, _ := json.Marshal(st)
	if err := os.WriteFile(statePath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	writeBin := func(name, content string) string {
		p := filepath.Join(bin, name)
		if err := os.WriteFile(p, []byte(content), 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	writeBin("gh", `#!/usr/bin/env python3
import fcntl, json, os, pathlib, re, subprocess, sys
root = pathlib.Path(os.environ["HUFU_TEST_ROOT"])
state_path = root / "gh-state.json"
lock_path = root / "gh-state.lock"
args = sys.argv[1:]
repo = "https://github.com/kjelly/hufu"
def load():
    return json.loads(state_path.read_text())
def save(s):
    tmp = state_path.with_suffix(".tmp")
    tmp.write_text(json.dumps(s))
    tmp.replace(state_path)
with open(lock_path, "w") as lf:
    fcntl.flock(lf, fcntl.LOCK_EX)
    s = load()
    if args[:2] == ["repo", "view"]:
        print(json.dumps({"id": "repo-id", "url": repo, "defaultBranchRef": {"name": "main"}}))
    elif args[:2] == ["repo", "clone"]:
        if s.get("arm") == "checkout" and not s.get("checkout_armed"):
            s.setdefault("fail_graphql", {})["250"] = 1
            s["checkout_armed"] = True
            save(s)
        subprocess.run(["git", "clone", "-q", str(root / "origin.git"), args[3]], check=True)
    elif args[:2] == ["api", "graphql"]:
        n = int([a for a in args if a.startswith("issue=")][0].split("=", 1)[1])
        sn = str(n)
        if s.get("fail_graphql", {}).get(sn, 0) > 0:
            s["fail_graphql"][sn] -= 1
            save(s)
            sys.stderr.write("connecting to api.github.com: connection reset by peer\n")
            sys.exit(1)
        state = s["issues"][sn]
        labels = [{"name": l} for l in s["labels"].get(sn, [])]
        subs = s["sub_issues"].get(sn, [])
        pr_nodes = []
        pr = s["prs"].get(sn)
        timeline = []
        if pr and pr["state"] in ("DRAFT", "READY"):
            pr_nodes.append({
                "number": pr["number"], "url": f"{repo}/pull/{pr['number']}", "state": "OPEN",
                "isDraft": pr["state"] == "DRAFT", "baseRefName": "main", "headRefName": f"tmux-ai/issue-{n}",
                "headRefOid": pr["head"], "baseRepository": {"id": "repo-id"}, "headRepository": {"id": "repo-id"},
                "closingIssuesReferences": {"totalCount": 1, "nodes": [{"number": n, "repository": {"id": "repo-id"}}]},
            })
        elif pr and pr["state"] == "MERGED":
            timeline.append({"closer": {
                "__typename": "PullRequest", "number": pr["number"], "url": f"{repo}/pull/{pr['number']}",
                "state": "MERGED", "isDraft": False, "baseRefName": "main", "headRefName": f"tmux-ai/issue-{n}",
                "headRefOid": pr["head"], "baseRepository": {"id": "repo-id"}, "headRepository": {"id": "repo-id"},
                "closingIssuesReferences": {"totalCount": 1, "nodes": [{"number": n, "repository": {"id": "repo-id"}}]},
            }})
        print(json.dumps({"data": {"node": {
            "issue": {
                "number": n, "url": f"{repo}/issues/{n}", "state": state, "title": f"issue {n}",
                "body": "Implement the final PR here after #244." if n == 208 else ("Requires #11\nRequires #12" if n == 250 and os.getenv("HUFU_REPORT_DEP") else ""),
                "labels": {"nodes": labels}, "subIssues": {"totalCount": len(subs)},
                "closedByPullRequestsReferences": {"totalCount": len(pr_nodes), "nodes": pr_nodes},
                "timelineItems": {"nodes": timeline},
            },
            "pullRequests": {"totalCount": len(pr_nodes), "nodes": pr_nodes},
        }}}))
    elif args[:2] == ["api", "--hostname"]:
        ep = args[4]
        m = re.search(r'/issues/(\d+)/(sub_issues|dependencies/blocked_by)', ep)
        sn, rel = m.group(1), m.group(2)
        if rel == "sub_issues":
            res = [{"state": s["issues"][str(c)].lower(), "html_url": f"{repo}/issues/{c}"} for c in s["sub_issues"].get(sn, [])]
        else:
            res = []
        print(json.dumps(res))
    elif args[:2] == ["issue", "close"]:
        n = int(args[2])
        s["issues"][str(n)] = "CLOSED"
        s["events"].append(f"close:{n}")
        save(s)
    elif args[:2] == ["pr", "view"]:
        target = args[2].rsplit("/", 1)[-1]
        pr_num = int(target)
        if s.get("arm") == "handoff" and pr_num == 251 and not s.get("handoff_armed"):
            s.setdefault("fail_graphql", {})["250"] = 1
            s["handoff_armed"] = True
            save(s)
        found = None
        for sn, pr in s["prs"].items():
            if pr["number"] == pr_num:
                found = (int(sn), pr)
                break
        if not found:
            sys.exit(f"missing PR {pr_num}")
        sn, pr = found
        pstate = "MERGED" if pr["state"] == "MERGED" else "OPEN"
        merged_at = "2026-01-01T00:00:00Z" if pr["state"] == "MERGED" else None
        print(json.dumps({
            "number": pr_num, "url": f"{repo}/pull/{pr_num}",
            "state": pstate, "isDraft": pr["state"] == "DRAFT",
            "headRefName": f"tmux-ai/issue-{sn}", "baseRefName": "main",
            "headRepository": {"name": "hufu", "nameWithOwner": "kjelly/hufu"},
            "headRepositoryOwner": {"login": "kjelly"},
            "headRefOid": pr["head"], "mergeStateStatus": "CLEAN",
            "mergedAt": merged_at, "autoMergeRequest": None, "labels": [],
        }))
    elif args[:2] == ["pr", "checkout"]:
        pr_num = int(args[2].rsplit("/", 1)[1])
        sn = next(k for k, v in s["prs"].items() if v["number"] == pr_num)
        subprocess.run(["git", "switch", f"tmux-ai/issue-{sn}"], check=True)
    elif args[:2] == ["pr", "ready"]:
        pr_num = int(args[2].rsplit("/", 1)[1])
        for sn, pr in s["prs"].items():
            if pr["number"] == pr_num:
                pr["state"] = "READY"
                save(s)
                break
    else:
        raise AssertionError(f"unexpected gh args: {args}")
`)

	agent := writeBin("agent", `#!/usr/bin/env python3
import fcntl, json, os, pathlib, re, subprocess, sys
root = pathlib.Path(os.environ["HUFU_TEST_ROOT"])
state_path = root / "gh-state.json"
lock_path = root / "gh-state.lock"
role = sys.argv[1]
def update(fn):
    with open(lock_path, "w") as lf:
        fcntl.flock(lf, fcntl.LOCK_EX)
        s = json.loads(state_path.read_text())
        fn(s)
        tmp = state_path.with_suffix(".tmp")
        tmp.write_text(json.dumps(s))
        tmp.replace(state_path)
prompt = input("> ")
if role == "issue":
    m = re.search(r'task at "([^"]+)"', prompt)
    task = pathlib.Path(m.group(1)).read_text()
    receipt = pathlib.Path(json.loads(task.split("create the empty directory ", 1)[1].split(" to confirm receipt", 1)[0]))
    receipt.mkdir()
    num = int(re.search(r'/issues/(\d+)', task).group(1))
    if num == 250 and os.getenv("HUFU_REPORT_DEP") and json.loads(state_path.read_text())["issues"]["11"] == "OPEN":
        assert '"blocked_by"' in task
        update(lambda s:s["events"].append("blocked:250"))
        report = pathlib.Path(m.group(1)).parent / "blocked.txt"
        tmp = report.with_suffix(".tmp")
        tmp.write_text(json.dumps(dict(status="blocked", reason="dependency", blocked_by=[11,12], evidence="Requires #11\nRequires #12")))
        tmp.replace(report)
        input("> ")
        sys.exit(0)
    pr_num = num + 1
    branch = f"tmux-ai/issue-{num}"
    pathlib.Path(f"issue-{num}.txt").write_text(f"fix {num}\n")
    subprocess.run(["git", "add", f"issue-{num}.txt"], check=True)
    subprocess.run(["git", "-c", "user.name=Test", "-c", "user.email=test@example.invalid",
                    "-c", "commit.gpgsign=false", "commit", "-qm", f"fix {num}"], check=True)
    subprocess.run(["git", "push", "-q", "origin", f"HEAD:refs/heads/{branch}", f"HEAD:refs/pull/{pr_num}/head"], check=True)
    head = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
    def record(s):
        s["prs"][str(num)] = {"number": pr_num, "state": "DRAFT", "draft": True, "head": head}
        s["events"].append(f"implement:{num}")
    update(record)
    input("> ")
elif role == "draft":
    pr_num = int(prompt.split()[-1])
    def record(s):
        for sn, pr in s["prs"].items():
            if pr["number"] == pr_num:
                pr["state"] = "READY"
                pr["draft"] = False
                s["events"].append(f"draft:{sn}")
    update(record)
    input("> ")
elif role == "ready":
    m = re.search(r'task at "([^"]+)"', prompt)
    if m:
        task = pathlib.Path(m.group(1)).read_text()
        receipt = pathlib.Path(json.loads(task.split("create the empty directory ", 1)[1].split(" to confirm receipt", 1)[0]))
        receipt.mkdir()
        report = pathlib.Path(json.loads(task.split("write only the report to ", 1)[1].split(" as JSON", 1)[0]))
        num = int(re.search(r'/issues/(\d+)', task).group(1))
        tmp = report.with_suffix(".tmp")
        result = {"issue": num, "passed": True, "summary": f"verified {num}", "gaps": []}
        if num == 208:
            assert "implementation_required" in task and "evidence" in task
            result.update(passed=False, intent="implementation_required", evidence="Implement the final PR here after #244.", summary="shared quota missing", gaps=["shared quota"])
        tmp.write_text(json.dumps(result))
        tmp.replace(report)
        def record(s):
            s["events"].append(f"accept:{num}")
        update(record)
    else:
        pr_num = int(prompt.split()[-1])
        def record(s):
            for sn, pr in s["prs"].items():
                if pr["number"] == pr_num:
                    pr["state"] = "MERGED"
                    s["issues"][sn] = "CLOSED"
                    s["events"].append(f"merge:{sn}")
        update(record)
        input("> ")
`)

	cfgDir := filepath.Join(dir, "cfg")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	opts := prLoopOptions{
		Forge:              "github",
		Repo:               "github.com/kjelly/hufu",
		DraftAgent:         shellQuote(agent) + " draft",
		ReadyAgent:         shellQuote(agent) + " ready",
		DraftAgentMode:     "interactive",
		ReadyAgentMode:     "interactive",
		DraftCommand:       "/draft {pr}",
		ReadyCommand:       "/ready {pr}",
		IsolatedCheckout:   true,
		ArchiveSessions:    false,
		MaxParallel:        1,
		PollInterval:       30 * time.Millisecond,
		StablePolls:        1,
		MaxActions:         5,
		AgentStartTimeout:  5 * time.Second,
		TaskReceiptTimeout: 5 * time.Second,
		PhaseTimeout:       15 * time.Second,
		SubmitDelay:        20 * time.Millisecond,
		Tracking:           "expand",
	}
	issueAgent := shellQuote(agent) + " issue"

	var out bytes.Buffer
	if resumeJob {
		jobDir := filepath.Join(stateDir, "tmux-ai", "server")
		if err := prepareLoopDir(jobDir); err != nil {
			t.Fatal(err)
		}
		id := "0000000000000194"
		job := loopJob{
			ID:    id,
			State: jobRunning,
			Spec: loopJobSpec{
				Kind:       "issue-loop",
				Dir:        work,
				Numbers:    numbers,
				IssueAgent: issueAgent,
				Options:    opts,
			},
		}
		if err := saveLoopJSON(loopJobPath(jobDir, id, ".job.json"), job); err != nil {
			t.Fatal(err)
		}
		// Simulate interruption while #207's child #250 already had PR #251 created.
		progress := loopProgress{Index: 1, Item: 207, PR: 251, Phase: "Draft"}
		if err := saveLoopJSON(loopJobPath(jobDir, id, ".progress.json"), progress); err != nil {
			t.Fatal(err)
		}
		if err := runLoopWorker(context.Background(), &out, jobDir, id); err != nil {
			t.Fatalf("runLoopWorker failed: %v\n%s", err, out.String())
		}
	} else {
		if err := executeLoop(context.Background(), &out, opts, numbers, true, issueAgent); err != nil {
			t.Fatalf("executeLoop failed: %v\n%s", err, out.String())
		}
	}

	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatal(err)
	}
	if agentDependency {
		want := []string{"blocked:250", "implement:265", "draft:265", "merge:265", "implement:11", "draft:11", "merge:11", "implement:12", "draft:12", "merge:12", "implement:250", "draft:250", "merge:250", "accept:207", "close:207"}
		if !slices.Equal(st.Events, want) || !strings.Contains(out.String(), "retrying in") {
			t.Fatalf("events=%v want=%v\n%s", st.Events, want, &out)
		}
		return
	}
	if slices.Equal(numbers, []int{208}) {
		want := []string{"accept:208", "implement:208", "draft:208", "merge:208"}
		if !slices.Equal(st.Events, want) || st.Issues["208"] != "CLOSED" {
			t.Fatalf("events=%v issues=%v\n%s", st.Events, st.Issues, &out)
		}
		return
	}
	if transient != "" && !strings.Contains(out.String(), "retrying in") {
		t.Fatalf("transient %s read was not retried:\n%s", transient, out.String())
	}
	if resumeJob {
		want := []string{"draft:250", "merge:250", "accept:207", "close:207", "implement:265", "draft:265", "merge:265"}
		if !slices.Equal(st.Events, want) {
			t.Fatalf("events = %v, want %v\n%s", st.Events, want, out.String())
		}
		return
	}
	if preOpenPR {
		// #250 reused existing PR #251 (no implement:250), ran before #265, and wasn't dispatched twice.
		want := []string{"draft:250", "merge:250", "accept:207", "close:207", "implement:265", "draft:265", "merge:265"}
		if !slices.Equal(st.Events, want) {
			t.Fatalf("events = %v, want %v\n%s", st.Events, want, out.String())
		}
		return
	}
	// Default hufu flow: #206 accepted & closed -> #250 implemented & merged -> #207 accepted & closed -> #265 implemented & merged.
	want := []string{"accept:206", "close:206", "implement:250", "draft:250", "merge:250", "accept:207", "close:207", "implement:265", "draft:265", "merge:265"}
	if !slices.Equal(st.Events, want) {
		t.Fatalf("events = %v, want %v\n%s", st.Events, want, out.String())
	}
	if !strings.Contains(out.String(), "Tracking issue #207 -> sub-issue #250") {
		t.Fatalf("missing parent-child progress line:\n%s", out.String())
	}
}

func TestIssueLoopTrackingParentImplementation(t *testing.T) {
	_, agent, decide := setupAcceptanceAgent(t)
	f := newTrackingTestForge("kjelly/hufu")
	f.issues[206] = &trackingTestIssue{state: "OPEN", body: "本單等 #244 合併後實作。", subURLs: []string{f.repo.URL + "/issues/244"}}
	f.issues[244] = &trackingTestIssue{state: "CLOSED"}
	decide(206, `{"issue":206,"passed":false,"intent":"implementation_required","evidence":"本單等 #244 合併後實作。","summary":"shared quota missing","gaps":["shared quota"]}`)
	var out bytes.Buffer
	l, managed := newTestIssueLoop(f, &out, agent)
	ctx := context.WithValue(t.Context(), forgeContextKey{}, f)
	var calls []int
	tr := &trackingRunner{runLeaf: func(_ context.Context, n int, _ bool, reviewed *issueLoopStatus) (bool, error) {
		calls = append(calls, n)
		// The PR appeared while the acceptance reviewer was working.
		f.issues[n].pr = issueLoopPR{Number: 300, State: "OPEN"}
		if pr, err := l.resolve(ctx, n, managed, false, reviewed); err != nil || pr != 300 {
			t.Fatalf("resume PR: %d %v", pr, err)
		}
		return false, nil
	}}
	if err := l.processTracking(ctx, 206, []int{206}, managed, tr); err != nil || !slices.Equal(calls, []int{206}) || len(f.closed) > 0 {
		t.Fatalf("parent handoff calls=%v closed=%v err=%v\n%s", calls, f.closed, err, &out)
	}

	f.issues[206].pr = issueLoopPR{}
	for _, tc := range []struct {
		name   string
		labels []string
		body   string
	}{
		{"explicit tracking", []string{"Tracking"}, "本單等 #244 合併後實作。"},
		{"invented quote", nil, "Only verify the completed work."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.issues[206].labels, f.issues[206].body = tc.labels, tc.body
			var deferred deferredTrackingIssue
			if err := l.processTracking(ctx, 206, []int{206}, managed, tr); !errors.As(err, &deferred) || len(calls) != 1 || len(f.closed) > 0 {
				t.Fatalf("unsafe handoff calls=%v closed=%v err=%v", calls, f.closed, err)
			}
		})
	}
}

func TestParentIntentRecheck(t *testing.T) {
	f := newTrackingTestForge("kjelly/hufu")
	issue := &trackingTestIssue{state: "OPEN", body: "Own PR", subURLs: []string{f.repo.URL + "/issues/244"}}
	f.issues[206], f.issues[244] = issue, &trackingTestIssue{state: "CLOSED"}
	l, _ := newTestIssueLoop(f, &bytes.Buffer{}, "")
	ctx := context.WithValue(t.Context(), forgeContextKey{}, f)
	reviewed, err := l.queryWithRetry(ctx, 206)
	if err != nil {
		t.Fatal(err)
	}
	var missingAgent deferredTrackingIssue
	if _, err := l.resolve(ctx, 206, nil, false, &reviewed); !errors.As(err, &missingAgent) || !strings.Contains(err.Error(), "managed issue agent") {
		t.Fatalf("expected deferral without a managed agent, got %v", err)
	}
	for _, change := range []string{"body", "blocker", "child", "label"} {
		t.Run(change, func(t *testing.T) {
			copyIssue := *issue
			f.issues[206] = &copyIssue
			switch change {
			case "body":
				copyIssue.body = "changed"
			case "blocker":
				copyIssue.blockers = []string{f.repo.URL + "/issues/300"}
			case "child":
				copyIssue.subURLs = []string{f.repo.URL + "/issues/300"}
			case "label":
				copyIssue.labels = []string{"tracking"}
			}
			var deferred deferredTrackingIssue
			if _, err := l.resolve(ctx, 206, nil, true, &reviewed); !errors.As(err, &deferred) {
				t.Fatalf("expected deferral, got %v", err)
			}
		})
	}
}

func TestTrackingIntentValidation(t *testing.T) {
	for _, fields := range []string{
		`"intent":"implementation_required","evidence":"own PR","gaps":["missing"]`,
		`"intent":"implementation_required","passed":false,"gaps":["missing"]`,
		`"intent":"implementation_required","passed":false,"evidence":"own PR"`,
		`"intent":"implementation_required","passed":true,"evidence":"own PR"`,
		`"intent":"other","passed":true`,
		`"intent":"uncertain","passed":true`,
		`"intent":"satisfied","passed":false`,
	} {
		if _, err := parseTrackingAcceptance([]byte(`{"issue":206,"summary":"test",`+fields+`}`), 206); err == nil {
			t.Errorf("accepted %s", fields)
		}
	}
}
