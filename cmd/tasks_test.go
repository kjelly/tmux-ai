package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/llmore/tmux-ai/internal/agentsession"
	"github.com/llmore/tmux-ai/internal/tmux"
)

const (
	taskTestIdentity = "/tmp/tmux-1000/default\t1700000000\t4242"
	taskTestApproval = "Bash command\n  go test ./...\nDo you want to proceed?\n❯ 1. Yes\n  2. No"
)

// taskTestState points the loop and launch state at a fresh directory and
// returns the loop server directory.
func taskTestState(t *testing.T) string {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir, err := loopStateDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func saveTaskJob(t *testing.T, dir, id, state, kind string, numbers []int, progress *loopProgress) {
	t.Helper()
	job := loopJob{ID: id, State: state, Created: time.Now(), Spec: loopJobSpec{Kind: kind, Numbers: numbers}}
	job.Spec.Options.Repo = "github.com/owner/repo"
	if err := saveLoopJSON(loopJobPath(dir, id, ".job.json"), job); err != nil {
		t.Fatal(err)
	}
	if progress != nil {
		if err := saveLoopJSON(loopJobPath(dir, id, ".progress.json"), *progress); err != nil {
			t.Fatal(err)
		}
	}
}

// holdTaskServer takes the service lock the way a running server does.
func holdTaskServer(t *testing.T, dir string) {
	t.Helper()
	lock, err := lockLoopFile(filepath.Join(dir, "server.lock"), syscall.LOCK_EX)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lock.Close() })
}

// paneTmux answers the identity and screen queries of the saved pane.
func paneTmux(identity string, dead bool, screen string) *tmux.FakeExecutor {
	ex := tmux.NewFakeExecutor()
	ex.ExecHook = func(args []string) (string, bool, error) {
		switch {
		case len(args) > 3 && args[2] == "display-message":
			out := identity + "\t0\n"
			if dead {
				out = identity + "\t1\n"
			}
			return out, true, nil
		case len(args) > 3 && args[2] == "capture-pane":
			return screen, true, nil
		}
		return "", false, nil
	}
	return ex
}

func taskByNumber(t *testing.T, report taskReport, number int) taskView {
	t.Helper()
	for _, task := range report.Tasks {
		if task.Number == number {
			return task
		}
	}
	t.Fatalf("no task for #%d in %+v", number, report.Tasks)
	return taskView{}
}

// Every state is listed with its reason, next step and PR link, rebuilt from
// the saved job records alone: no server runs and nothing else was saved.
func TestTasksListEveryStateAfterRestart(t *testing.T) {
	dir := taskTestState(t)
	saveTaskJob(t, dir, "00000000000000a1", jobQueued, "pr-loop", []int{10}, nil)
	saveTaskJob(t, dir, "00000000000000a2", jobDone, "pr-loop", []int{20}, &loopProgress{Index: 0, Item: 20, Phase: "merged"})
	saveTaskJob(t, dir, "00000000000000a3", jobStopped, "pr-loop", []int{30}, &loopProgress{Item: 30, Phase: "waiting for Draft"})
	saveTaskJob(t, dir, "00000000000000a4", jobFailed, "issue-loop", []int{40}, &loopProgress{Item: 40, PR: 41, Phase: "Draft"})
	// Running when the server died: no server holds the lock.
	saveTaskJob(t, dir, "00000000000000a5", jobRunning, "issue-loop", []int{50}, &loopProgress{Item: 50, PR: 51, Phase: "Draft"})

	report, err := buildTasks(context.Background(), tmux.NewFakeExecutor(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Warnings) > 0 {
		t.Fatalf("warnings: %v", report.Warnings)
	}
	for number, want := range map[int]string{10: taskQueued, 20: taskDone, 30: taskCancelled, 40: taskBlocked, 50: taskBlocked} {
		task := taskByNumber(t, report, number)
		if task.State != want {
			t.Errorf("#%d state = %s, want %s (%+v)", number, task.State, want, task)
		}
		if task.Basis != basisJob {
			t.Errorf("#%d basis = %q, want the job record", number, task.Basis)
		}
		if task.State != taskDone && (task.Reason == "" || task.Next == "") {
			t.Errorf("#%d lacks a reason or next step: %+v", number, task)
		}
	}
	if got := taskByNumber(t, report, 20).PRURL; got != "https://github.com/owner/repo/pull/20" {
		t.Errorf("PR link of a PR task = %q", got)
	}
	failed := taskByNumber(t, report, 40)
	if failed.PRURL != "https://github.com/owner/repo/pull/41" || !strings.Contains(failed.Next, "jobs logs 00000000000000a4") {
		t.Errorf("failed issue task = %+v", failed)
	}
	interrupted := taskByNumber(t, report, 50)
	if !strings.Contains(interrupted.Reason, "Server exited") || !strings.Contains(interrupted.Next, "jobs release 00000000000000a5") {
		t.Errorf("interrupted task = %+v", interrupted)
	}
	// Reading the projection saved nothing: the job on disk is still running.
	var saved loopJob
	if err := readLoopJSON(loopJobPath(dir, "00000000000000a5", ".job.json"), &saved); err != nil || saved.State != jobRunning {
		t.Fatalf("projection changed the job record: %+v, %v", saved, err)
	}
}

// With a server running, the same record is a live task and not interrupted.
func TestTasksRunningJobWithServer(t *testing.T) {
	dir := taskTestState(t)
	holdTaskServer(t, dir)
	saveTaskJob(t, dir, "00000000000000b1", jobRunning, "pr-loop", []int{7, 8, 9}, &loopProgress{Index: 1, Item: 8, Phase: "Ready review"})

	report, err := buildTasks(context.Background(), tmux.NewFakeExecutor(), dir)
	if err != nil {
		t.Fatal(err)
	}
	for number, want := range map[int]string{7: taskBlocked, 8: taskRunning, 9: taskQueued} {
		if got := taskByNumber(t, report, number).State; got != want {
			t.Errorf("#%d state = %s, want %s", number, got, want)
		}
	}
	if got := taskByNumber(t, report, 8).Reason; got != "Ready review" {
		t.Errorf("reason = %q", got)
	}
}

// A pane ID that a restarted tmux server handed to another process is stale,
// never the current worker, and its screen is not read.
func TestTasksStalePaneIsNotTheWorker(t *testing.T) {
	cases := []struct {
		name     string
		ex       func() *tmux.FakeExecutor
		want     string
		wantRead bool
	}{
		{"same identity", func() *tmux.FakeExecutor { return paneTmux(taskTestIdentity, false, "") }, taskPaneLive, true},
		{"reused pane ID", func() *tmux.FakeExecutor {
			return paneTmux("/tmp/tmux-1000/default\t1800000000\t999", false, taskTestApproval)
		}, taskPaneStale, false},
		{"agent exited", func() *tmux.FakeExecutor { return paneTmux(taskTestIdentity, true, taskTestApproval) }, taskPaneExited, false},
		{"pane closed", func() *tmux.FakeExecutor {
			ex := tmux.NewFakeExecutor()
			ex.ExecError = errors.New("can't find pane: %7")
			return ex
		}, taskPaneGone, false},
		{"no server", func() *tmux.FakeExecutor {
			ex := tmux.NewFakeExecutor()
			ex.ExecError = errors.New("no server running on /tmp/tmux-1000/default")
			return ex
		}, taskPaneGone, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := taskTestState(t)
			holdTaskServer(t, dir)
			saveTaskJob(t, dir, "00000000000000c1", jobRunning, "issue-loop", []int{5}, &loopProgress{Item: 5, Phase: "Draft", Pane: "%7", Identity: taskTestIdentity})
			ex := tc.ex()
			report, err := buildTasks(context.Background(), ex, dir)
			if err != nil {
				t.Fatal(err)
			}
			task := taskByNumber(t, report, 5)
			if task.Pane == nil || task.Pane.Status != tc.want {
				t.Fatalf("pane = %+v, want status %s", task.Pane, tc.want)
			}
			read := false
			for _, call := range ex.ExecCalls {
				read = read || (len(call) > 2 && call[2] == "capture-pane")
			}
			if read != tc.wantRead {
				t.Errorf("screen read = %t, want %t", read, tc.wantRead)
			}
			if task.State == taskNeedsInput {
				t.Errorf("a %s pane produced needs_input", tc.want)
			}
			if task.Pane.Status != taskPaneLive && task.Pane.Detail == "" {
				t.Errorf("a %s pane has no explanation", tc.want)
			}
		})
	}
}

// The #119 human-input detection is shared: a live pane that asks for a
// response makes the task needs_input, which is marked as observed. The same
// screen on a pane that is no longer the worker does nothing, and a finished
// prompt returns the task to running.
func TestTasksNeedsInputFromLivePane(t *testing.T) {
	dir := taskTestState(t)
	holdTaskServer(t, dir)
	saveTaskJob(t, dir, "00000000000000d1", jobRunning, "issue-loop", []int{6}, &loopProgress{Item: 6, Phase: "Draft", Pane: "%3", Identity: taskTestIdentity})

	report, err := buildTasks(context.Background(), paneTmux(taskTestIdentity, false, taskTestApproval), dir)
	if err != nil {
		t.Fatal(err)
	}
	task := taskByNumber(t, report, 6)
	if task.State != taskNeedsInput || task.Basis != basisPane {
		t.Fatalf("task = %+v, want an observed needs_input", task)
	}
	if !strings.Contains(task.Reason, "%3") || !strings.Contains(task.Next, "respond in pane %3") {
		t.Errorf("needs_input does not point at the pane: %+v", task)
	}

	report, err = buildTasks(context.Background(), paneTmux(taskTestIdentity, false, "Working on the change…\n"), dir)
	if err != nil {
		t.Fatal(err)
	}
	if task := taskByNumber(t, report, 6); task.State != taskRunning || task.Basis != basisJob {
		t.Errorf("after the prompt: %+v, want running on the job record", task)
	}
}

// A pane screen never completes or fails a task: output that looks finished
// leaves a running job running, and a stopped job stays cancelled whatever
// its pane shows.
func TestTasksPaneTextNeverDecidesCompletion(t *testing.T) {
	dir := taskTestState(t)
	holdTaskServer(t, dir)
	saveTaskJob(t, dir, "00000000000000e1", jobRunning, "issue-loop", []int{1}, &loopProgress{Item: 1, Phase: "Draft", Pane: "%1", Identity: taskTestIdentity})
	saveTaskJob(t, dir, "00000000000000e2", jobStopped, "issue-loop", []int{2}, &loopProgress{Item: 2, Phase: "Draft", Pane: "%1", Identity: taskTestIdentity})

	report, err := buildTasks(context.Background(), paneTmux(taskTestIdentity, false, "All tests passed. Task complete. PR opened.\n"), dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := taskByNumber(t, report, 1).State; got != taskRunning {
		t.Errorf("running task = %s, want running", got)
	}
	if got := taskByNumber(t, report, 2); got.State != taskCancelled || got.Pane == nil {
		t.Errorf("stopped task = %+v, want cancelled with its pane reported", got)
	}
}

func TestTasksAdmissionWaitIsQueued(t *testing.T) {
	dir := taskTestState(t)
	holdTaskServer(t, dir)
	saveTaskJob(t, dir, "00000000000000f1", jobRunning, "issue-loop", []int{3}, &loopProgress{Phase: "admission waiting, owner/repo: 2 of 2 write slots in use; 1 waiting"})
	report, err := buildTasks(context.Background(), tmux.NewFakeExecutor(), dir)
	if err != nil {
		t.Fatal(err)
	}
	task := taskByNumber(t, report, 3)
	if task.State != taskQueued || !strings.Contains(task.Reason, "2 of 2 write slots") {
		t.Errorf("task = %+v", task)
	}
}

func TestTasksDeferredAndLeftToAPersonAreBlocked(t *testing.T) {
	dir := taskTestState(t)
	holdTaskServer(t, dir)
	saveTaskJob(t, dir, "0000000000000a01", jobRunning, "issue-loop", []int{3, 4}, &loopProgress{Index: 1, Item: 4, PR: 44, Phase: `left to a person: label "needs-human"`, DeferredIssues: []int{3}})
	report, err := buildTasks(context.Background(), tmux.NewFakeExecutor(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if task := taskByNumber(t, report, 3); task.State != taskBlocked || !strings.Contains(task.Reason, "deferred") {
		t.Errorf("deferred task = %+v", task)
	}
	if task := taskByNumber(t, report, 4); task.State != taskBlocked || !strings.Contains(task.Next, "label") || task.PRURL == "" {
		t.Errorf("left-to-a-person task = %+v", task)
	}
}

// The review rounds and the launches the loop already saved appear on the
// task: HEAD, live base and next action of the latest round, and each agent
// launch with its native session IDs.
func TestTasksCarryReviewEvidenceAndAttempts(t *testing.T) {
	dir := taskTestState(t)
	holdTaskServer(t, dir)
	const jobID = "0000000000000b02"
	saveTaskJob(t, dir, jobID, jobRunning, "issue-loop", []int{138}, &loopProgress{Item: 138, PR: 150, Phase: "Ready"})

	gate, err := newDraftReadyGate("https://github.com/owner/repo/pull/150", 150)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(gate.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	rounds := []reviewRound{
		{Round: 1, PR: 150, Head: "aaa", Base: "bbb", Outcome: reviewNeedsFix, Reason: "missing case", Next: "fix it"},
		{Round: 2, PR: 150, Head: "ccc", Base: "bbb", Outcome: reviewPassed, Reason: "ok", Next: "mark Ready", VerifiedChecks: []string{"go test"}},
	}
	data, _ := json.Marshal(rounds)
	if err := os.WriteFile(gate.reviewRoundsPath(), data, 0o600); err != nil {
		t.Fatal(err)
	}

	first, err := agentsession.Create("claude", "/work/issue-138", "Issue #138 issue agent")
	if err != nil {
		t.Fatal(err)
	}
	first.JobID, first.Item, first.Phase, first.Agent = jobID, 138, "issue", "claude"
	first.Sessions = []agentsession.Session{{ID: "native-1"}}
	if err := first.Save(); err != nil {
		t.Fatal(err)
	}
	// Another job's launch for the same number is not an attempt of this task.
	other, err := agentsession.Create("claude", "/work/other", "Issue #138 issue agent")
	if err != nil {
		t.Fatal(err)
	}
	other.JobID, other.Item = "0000000000000b03", 138
	if err := other.Save(); err != nil {
		t.Fatal(err)
	}

	report, err := buildTasks(context.Background(), tmux.NewFakeExecutor(), dir)
	if err != nil {
		t.Fatal(err)
	}
	task := taskByNumber(t, report, 138)
	e := task.Evidence
	if e == nil || e.Round != 2 || e.Head != "ccc" || e.Base != "bbb" || e.Outcome != "passed" || e.Next != "mark Ready" || len(e.VerifiedChecks) != 1 {
		t.Fatalf("evidence = %+v", e)
	}
	if len(task.Attempts) != 1 || task.Attempts[0].ID != first.ID || task.Attempts[0].Worktree != "/work/issue-138" ||
		len(task.Attempts[0].Sessions) != 1 || task.Attempts[0].Sessions[0] != "native-1" {
		t.Fatalf("attempts = %+v", task.Attempts)
	}

	var out bytes.Buffer
	if err := writeTaskDetail(&out, task); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"pull/150", "HEAD ccc, base bbb", "native sessions native-1", "/work/issue-138"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("detail lacks %q:\n%s", want, out.String())
		}
	}
}

func TestTasksTableJSONAndStateFilter(t *testing.T) {
	dir := taskTestState(t)
	saveTaskJob(t, dir, "0000000000000c01", jobQueued, "pr-loop", []int{10}, nil)
	saveTaskJob(t, dir, "0000000000000c02", jobDone, "pr-loop", []int{20}, &loopProgress{Item: 20, Phase: "merged"})

	report, err := loadTaskReport(context.Background(), []string{taskDone})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Tasks) != 1 || report.Tasks[0].Number != 20 {
		t.Fatalf("done filter = %+v", report.Tasks)
	}
	if _, err := loadTaskReport(context.Background(), []string{"finished"}); err == nil || !strings.Contains(err.Error(), "unknown state") {
		t.Errorf("unknown state error = %v", err)
	}

	report, err = loadTaskReport(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var table bytes.Buffer
	if err := writeTaskTable(&table, &table, report); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"TASK", "NEXT", "0000000000000c01/10", "queued", "pr #20", "https://github.com/owner/repo/pull/20"} {
		if !strings.Contains(table.String(), want) {
			t.Errorf("table lacks %q:\n%s", want, table.String())
		}
	}
	var js bytes.Buffer
	if err := writeTaskJSON(&js, report); err != nil {
		t.Fatal(err)
	}
	var decoded taskReport
	if err := json.Unmarshal(js.Bytes(), &decoded); err != nil || len(decoded.Tasks) != 2 {
		t.Fatalf("json = %s, %v", js.String(), err)
	}

	var none bytes.Buffer
	if err := writeTaskJSON(&none, taskReport{}); err != nil || !strings.Contains(none.String(), `"tasks": []`) {
		t.Errorf("empty json = %q, %v", none.String(), err)
	}
}

// Without any saved loop state the command lists nothing and creates nothing.
func TestTasksWithoutStateCreatesNothing(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir, err := loopStateDir()
	if err != nil {
		t.Fatal(err)
	}
	report, err := buildTasks(context.Background(), tmux.NewFakeExecutor(), dir)
	if err != nil || len(report.Tasks) != 0 {
		t.Fatalf("report = %+v, %v", report, err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("state directory was created: %v", err)
	}
}

func TestTasksUnreadableRecordsWarnInsteadOfHiding(t *testing.T) {
	dir := taskTestState(t)
	saveTaskJob(t, dir, "0000000000000d01", jobDone, "pr-loop", []int{1}, nil)
	if err := os.WriteFile(loopJobPath(dir, "0000000000000d02", ".job.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	report, err := buildTasks(context.Background(), tmux.NewFakeExecutor(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Tasks) != 1 || len(report.Warnings) != 1 || !strings.Contains(report.Warnings[0], "0000000000000d02") {
		t.Fatalf("report = %+v", report)
	}
}

// A launch for the PR of an issue-loop item is tagged with the Issue, the
// item of the job, so the Issue's task lists it as an attempt.
func TestTagLaunchRecordUsesTheJobItem(t *testing.T) {
	options := testPRLoopOptions()
	options.jobID = "0000000000000e01"
	options.jobProgress = &loopProgress{Item: 138, PR: 150}
	rec := &agentsession.Record{}
	tagLaunchRecord(rec, options, 150, prReady)
	if rec.JobID != "0000000000000e01" || rec.Item != 138 || rec.Phase != string(prReady) {
		t.Errorf("issue-loop launch = %+v", rec)
	}

	options.jobProgress = nil
	rec = &agentsession.Record{}
	tagLaunchRecord(rec, options, 7, prDraft)
	if rec.Item != 7 {
		t.Errorf("a launch without job progress is tagged with its own number: %+v", rec)
	}
}

// runTaskRunner runs the real batch runner for numbers against a gh that
// reports needs-human on every PR, with progress saved where the loop server
// saves it. It returns the saved progress.
func runTaskRunner(t *testing.T, dir, id string, numbers []int, admission *loopAdmission) loopProgress {
	t.Helper()
	fakeLabelGH(t, `{"name":"needs-human"}`)
	path := loopJobPath(dir, id, ".progress.json")
	var progress loopProgress
	options := prLoopOptions{
		Repo: "github.com/owner/repo", NeedsHumanLabel: "needs-human", jobID: id, admission: admission,
		jobProgress: &progress, saveJobProgress: func() error { return saveLoopJSON(path, progress) },
	}
	var out bytes.Buffer
	if err := runPRBatch(context.Background(), options, numbers, nil, &out); err != nil {
		t.Fatalf("runner: %v\n%s", err, &out)
	}
	return progress
}

// The runner skips a PR left to a person and still finishes, so its job is
// done. The task stays blocked, which is what `--state blocked` must find.
func TestTasksFinishedJobKeepsItemLeftToAPersonBlocked(t *testing.T) {
	dir := taskTestState(t)
	progress := runTaskRunner(t, dir, "0000000000000b01", []int{7}, nil)
	saveTaskJob(t, dir, "0000000000000b01", jobDone, "pr-loop", []int{7}, nil)
	report, err := buildTasks(context.Background(), tmux.NewFakeExecutor(), dir)
	if err != nil {
		t.Fatal(err)
	}
	task := taskByNumber(t, report, 7)
	if task.State != taskBlocked || task.Reason != progress.Phase || !strings.Contains(task.Next, "label") || task.JobState != jobDone {
		t.Errorf("task = %+v, saved phase %q", task, progress.Phase)
	}
	if blocked, err := loadTaskReportFrom(t, dir, taskBlocked); err != nil || len(blocked.Tasks) != 1 {
		t.Errorf("--state blocked = %+v, %v", blocked.Tasks, err)
	}
}

// A job that waits for its first write slot has saved a phase and no item; one
// that waits for a later item still names the item that finished before it.
// The waiting item is queued in both, and an item before it is done.
func TestTasksAdmissionWaitNamesTheWaitingItem(t *testing.T) {
	wait := "admission waiting, owner/repo: 1 of 1 write slots in use; 1 waiting"
	for _, tc := range []struct {
		name     string
		progress loopProgress
		want     map[int]string
	}{
		{"first item", loopProgress{Phase: wait}, map[int]string{4: taskQueued, 5: taskQueued}},
		{"later item", loopProgress{Index: 1, Item: 4, Results: map[int]loopItemResult{4: {Reason: "merged"}}, Phase: wait}, map[int]string{4: taskDone, 5: taskQueued}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := taskTestState(t)
			holdTaskServer(t, dir)
			saveTaskJob(t, dir, "0000000000000c01", jobRunning, "pr-loop", []int{4, 5}, &tc.progress)
			report, err := buildTasks(context.Background(), tmux.NewFakeExecutor(), dir)
			if err != nil {
				t.Fatal(err)
			}
			for number, want := range tc.want {
				if got := taskByNumber(t, report, number); got.State != want {
					t.Errorf("#%d = %+v, want %s", number, got, want)
				}
			}
			if got := taskByNumber(t, report, 4).Reason; tc.name == "first item" && !strings.Contains(got, "1 of 1 write slots") {
				t.Errorf("reason = %q", got)
			}
		})
	}
}

// The runner saves the waiting item's position before it waits, while Item
// still names the item before it.
func TestPRBatchSavesTheWaitingItemPositionBeforeAdmission(t *testing.T) {
	fastAdmissionPoll(t)
	state := admissionState(t)
	holder, runner := testAdmission(t, state, "r", 1), testAdmission(t, state, "r", 1)
	mustAdmit(t, holder, "pr#1")
	defer holder.release()
	ctx, cancel := context.WithCancel(context.Background())
	var saved loopProgress
	progress := loopProgress{Index: 0, Item: 4, Phase: "ready"}
	options := prLoopOptions{
		jobStartIndex: 1, admission: runner, jobProgress: &progress,
		saveJobProgress: func() error {
			if strings.HasPrefix(progress.Phase, "admission ") {
				saved = progress
				cancel()
			}
			return nil
		},
	}
	var out bytes.Buffer
	if err := runPRBatch(ctx, options, []int{5}, nil, &out); !errors.Is(err, context.Canceled) {
		t.Fatalf("runner = %v", err)
	}
	if saved.Index != 1 || saved.Item != 4 {
		t.Errorf("progress saved while waiting = %+v, want Index 1 with Item still 4", saved)
	}
}

// A batch that ends with deferred tracking issues is failed as a whole, but
// the issues that finished before or at its end are done.
func TestTasksDeferredBatchBlocksOnlyDeferredIssues(t *testing.T) {
	dir := taskTestState(t)
	holdTaskServer(t, dir)
	saveTaskJob(t, dir, "0000000000000d01", jobFailed, "issue-loop", []int{3, 4}, &loopProgress{Index: 1, Item: 4, Results: map[int]loopItemResult{4: {Reason: "merged"}}, Phase: loopPhaseBatchDeferred, DeferredIssues: []int{3}})
	report, err := buildTasks(context.Background(), tmux.NewFakeExecutor(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := taskByNumber(t, report, 3).State; got != taskBlocked {
		t.Errorf("deferred issue = %s, want blocked", got)
	}
	if got := taskByNumber(t, report, 4); got.State != taskDone || got.JobState != jobFailed {
		t.Errorf("final issue = %+v, want done in a failed job", got)
	}
}

func loadTaskReportFrom(t *testing.T, dir, state string) (taskReport, error) {
	t.Helper()
	report, err := buildTasks(context.Background(), tmux.NewFakeExecutor(), dir)
	report.Tasks = slices.DeleteFunc(report.Tasks, func(task taskView) bool { return task.State != state })
	return report, err
}

func TestTasksResumeAfterStopBeforeDispatch(t *testing.T) {
	dir := taskTestState(t)
	ex := tmux.NewFakeExecutor()
	s := &loopServer{dir: dir, wake: make(chan struct{}, 1), executor: ex}
	r, err := s.request(loopRequest{Action: "submit", Spec: &loopJobSpec{
		Kind: "pr-loop", Dir: dir, Numbers: []int{42}, Options: testPRLoopOptions(),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.request(loopRequest{Action: "stop", ID: r.ID}); err != nil {
		t.Fatal(err)
	}
	report, err := buildTasks(context.Background(), ex, dir)
	if err != nil {
		t.Fatal(err)
	}
	task := taskByNumber(t, report, 42)
	if _, err := s.request(loopRequest{Action: "resume", ID: r.ID}); err == nil || !strings.Contains(err.Error(), loopResumeConfirmation) {
		t.Fatalf("unconfirmed resume = %v", err)
	}
	if task.State != taskCancelled || !strings.Contains(task.Next, "inspect") ||
		!strings.Contains(task.Next, "tmux-ai jobs resume "+r.ID+" --confirmed --retry") ||
		strings.Contains(task.Next, "jobs release") {
		t.Fatalf("stopped before dispatch: %+v", task)
	}
	if _, err := s.request(loopRequest{Action: "resume", ID: r.ID, Confirm: true, Retry: true}); err != nil || s.jobs[0].State != jobQueued {
		t.Fatalf("confirmed retry = %v, state = %s", err, s.jobs[0].State)
	}
}

func TestTasksBatchResumeHint(t *testing.T) {
	for _, state := range []string{jobInterrupted, jobFailed} {
		job := loopJob{ID: "batch", State: state, Spec: loopJobSpec{Numbers: []int{1, 2, 3}}}
		tasks := projectJobTasks(context.Background(), tmux.NewFakeExecutor(), job, loopProgress{Item: 2, Index: 1, Phase: "draft"}, nil)
		for _, task := range tasks[1:] {
			if !strings.Contains(task.Next, "jobs resume batch --confirmed --retry") || strings.Contains(task.Next, "jobs release") {
				t.Errorf("%s task #%d: %q", state, task.Number, task.Next)
			}
		}
	}
}

func TestTasksForegroundAndBackground(t *testing.T) {
	dir := taskTestState(t)
	issue := testAdmission(t, dir, "one", 2)
	pr := testAdmission(t, dir, "two", 2)
	background := testAdmission(t, dir, "three", 2)
	background.jobID = "0000000000000abc"
	saveTaskJob(t, dir, background.jobID, jobQueued, "pr-loop", []int{9}, nil)
	for _, a := range []*loopAdmission{issue, pr, background} {
		t.Cleanup(a.release)
	}
	mustAdmit(t, issue, "issue#7")
	mustAdmit(t, pr, "pr#7")
	mustAdmit(t, background, "pr#9")
	run := func(args ...string) string {
		t.Helper()
		cmd := newTasksCommand()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetArgs(args)
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	var report taskReport
	if err := json.Unmarshal([]byte(run("list", "--json")), &report); err != nil || len(report.Tasks) != 3 {
		t.Fatalf("mixed tasks: %+v, %v", report, err)
	}
	var id string
	for _, task := range report.Tasks {
		if task.Kind == "issue" {
			id = task.ID
		}
	}
	if id == "" || report.Tasks[1].Repo == report.Tasks[2].Repo {
		t.Fatalf("missing distinct repos: %+v", report)
	}
	if err := issue.bindClaim(context.Background(), "pr#12"); err != nil {
		t.Fatal(err)
	}
	detail := run("show", id)
	if !strings.Contains(detail, "#12") || !strings.Contains(detail, "foreground") || strings.Contains(detail, "job ") {
		t.Fatal(detail)
	}
	if got := run("list", "--state", "running"); strings.Count(got, "foreground") != 2 || strings.Contains(got, background.jobID) {
		t.Fatal(got)
	}
	if got := run("show", background.jobID+"/9"); !strings.Contains(got, "queued") || !strings.Contains(got, "background") {
		t.Fatal(got)
	}
	issue.release()
	if got := run("list"); strings.Contains(got, id) {
		t.Fatal(got)
	}
}

func TestTasksForegroundObservation(t *testing.T) {
	dir := taskTestState(t)
	a := testAdmission(t, dir, "one", 2)
	t.Cleanup(a.release)
	mustAdmit(t, a, "issue#7")
	if err := a.bindClaim(context.Background(), "pr#12"); err != nil {
		t.Fatal(err)
	}
	a.record.Panes = []admissionPane{{ID: "%7", Identity: taskTestIdentity}}
	if err := a.markDispatch(); err != nil {
		t.Fatal(err)
	}
	path := a.path("lease-" + a.token + ".json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, socket := range []string{"/other", "/tmp/tmux-1000/default"} {
		rec, err := agentsession.Create("claude", "/work", "PR #12 draft agent")
		if err != nil {
			t.Fatal(err)
		}
		rec.Agent, rec.Item, rec.Phase = "claude", 12, "draft"
		rec.Pane, rec.TmuxSocket, rec.TmuxStarted = "%7", socket, "1700000000"
		if err := rec.Save(); err != nil {
			t.Fatal(err)
		}
	}
	query := func(ex *tmux.FakeExecutor, wantState, wantPane string) {
		t.Helper()
		report, err := buildTasks(context.Background(), ex, dir)
		if err != nil || len(report.Warnings) != 0 {
			t.Fatalf("%+v %v", report, err)
		}
		if wantState == "" {
			if len(report.Tasks) != 0 {
				t.Fatal(report)
			}
		} else {
			task := taskByNumber(t, report, 7)
			if task.State != wantState || task.Pane == nil || task.Pane.Status != wantPane || len(task.Attempts) != 1 || task.PR != 12 {
				t.Fatalf("%+v", task)
			}
			if wantPane == taskPaneLive && (task.Agent != "claude" || task.Phase != "draft") {
				t.Fatal(task)
			}
			if wantPane != taskPaneLive && task.Agent != "" {
				t.Fatal(task)
			}
		}
		for _, call := range ex.ExecCalls {
			if call[2] != "display-message" && !(call[2] == "capture-pane" && wantState == taskNeedsInput) {
				t.Fatalf("unexpected call %v", call)
			}
		}
	}
	unavailable := tmux.NewFakeExecutor()
	unavailable.ExecError = errors.New("error connecting to socket (Permission denied)")
	query(unavailable, taskRunning, taskPaneUnknown)
	query(paneTmux(taskTestIdentity, false, taskTestApproval), taskNeedsInput, taskPaneLive)
	query(paneTmux(taskTestIdentity+"1", false, taskTestApproval), taskRunning, taskPaneStale)
	a.abandon()
	query(unavailable, taskBlocked, taskPaneUnknown)
	query(paneTmux(taskTestIdentity, false, taskTestApproval), taskBlocked, taskPaneLive)
	query(paneTmux(taskTestIdentity+"1", false, taskTestApproval), "", "")
	query(paneTmux(taskTestIdentity, true, ""), "", "")
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("lease changed: %s %v", after, err)
	}
}

// A runner that resumes with --observe, or that works through the sub-issues
// of a tracking issue, still shows the agent in its recorded pane.
func TestTasksForegroundMatchesLaunchByPane(t *testing.T) {
	dir := taskTestState(t)
	rec, err := agentsession.Create("claude", "/work", "Issue #101 issue agent")
	if err != nil {
		t.Fatal(err)
	}
	rec.Agent, rec.Item, rec.Phase = "claude", 101, "issue"
	rec.Pane, rec.TmuxSocket, rec.TmuxStarted = "%7", "/tmp/tmux-1000/default", "1700000000"
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	// The lease starts after the launch, as it does when a runner takes over.
	a := testAdmission(t, dir, "one", 2)
	t.Cleanup(a.release)
	mustAdmit(t, a, "issue#100")
	a.record.Panes = []admissionPane{{ID: "%7", Identity: taskTestIdentity}}
	for _, claim := range []string{"issue#99", "pr#150", "issue#101"} {
		if err := a.bindClaim(context.Background(), claim); err != nil {
			t.Fatal(err)
		}
	}
	report, err := buildTasks(context.Background(), paneTmux(taskTestIdentity, false, ""), dir)
	if err != nil {
		t.Fatal(err)
	}
	task := taskByNumber(t, report, 100)
	if task.Agent != "claude" || task.Phase != "issue" || len(task.Attempts) != 1 {
		t.Errorf("launch not matched: %+v", task)
	}
	if task.PR != 0 {
		t.Errorf("PR #%d belongs to an earlier sub-issue", task.PR)
	}
}

// A runner that stops while tmux answers leaves its dispatched work listed.
func TestTasksForegroundRunnerStopsDuringQuery(t *testing.T) {
	dir := taskTestState(t)
	a := testAdmission(t, dir, "one", 2)
	mustAdmit(t, a, "issue#7")
	a.record.Panes = []admissionPane{{ID: "%7", Identity: taskTestIdentity}}
	if err := a.markDispatch(); err != nil {
		t.Fatal(err)
	}
	ex := paneTmux(taskTestIdentity, false, "")
	answer := ex.ExecHook
	ex.ExecHook = func(args []string) (string, bool, error) {
		a.abandon()
		return answer(args)
	}
	report, err := buildTasks(context.Background(), ex, dir)
	if err != nil {
		t.Fatal(err)
	}
	if task := taskByNumber(t, report, 7); task.State != taskBlocked {
		t.Fatalf("%+v", task)
	}
}

// Only a live runner's lock is probed, so listing tasks cannot make a
// resuming runner find an exited runner's lease locked.
func TestTasksForegroundLeavesExitedRunnerLock(t *testing.T) {
	dir := taskTestState(t)
	a := testAdmission(t, dir, "one", 2)
	mustAdmit(t, a, "issue#7")
	exited := exec.Command("true")
	if err := exited.Run(); err != nil {
		t.Fatal(err)
	}
	a.record.PID = exited.Process.Pid
	if err := a.markDispatch(); err != nil {
		t.Fatal(err)
	}
	lock := a.path("lease-" + a.token + ".lock")
	a.abandon()
	// Without the file, any attempt to open the lock drops the task.
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	report, err := buildTasks(context.Background(), tmux.NewFakeExecutor(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if task := taskByNumber(t, report, 7); task.State != taskBlocked {
		t.Fatalf("%+v", task)
	}
}
