package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/llmore/tmux-ai/internal/tmux"
)

func TestTasksBatchResults(t *testing.T) {
	for _, kind := range []string{"pr-loop", "issue-loop"} {
		for _, pause := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/pause=%t", kind, pause), func(t *testing.T) {
				checkTaskBatch(t, kind, pause)
			})
		}
	}
}

func checkTaskBatch(t *testing.T, kind string, pause bool) {
	dir := taskTestState(t)
	const id = "0000000000000214"
	bin := t.TempDir()
	const gh = `#!/bin/sh
case "$1 $2" in
 'api graphql')
    n=${10#issue=}
    pr=$((n+10))
    if test -f "$BIN/$pr"; then
      printf '{"data":{"node":{"issue":{"number":%s,"url":"https://github.com/owner/repo/issues/%s","state":"CLOSED","timelineItems":{"nodes":[{"closer":{"number":%s,"state":"MERGED","baseRepository":{"id":"repo"}}}]}}}}}' "$n" "$n" "$pr"
    else
      printf '{"data":{"node":{"issue":{"number":%s,"url":"https://github.com/owner/repo/issues/%s","state":"OPEN","closedByPullRequestsReferences":{"totalCount":1,"nodes":[{"number":%s,"url":"https://github.com/owner/repo/pull/%s","state":"OPEN","baseRepository":{"id":"repo"}}]}}}}}' "$n" "$n" "$pr" "$pr"
    fi ;;
 'api --hostname') echo '[]' ;;
 'pr view')
    if test "$3" = 11 && test "$PAUSE" = true; then
      echo '{"labels":[{"name":"needs-human"}]}'
    else
      touch "$BIN/$3"
      printf '{"number":%s,"state":"MERGED","labels":[]}' "$3"
    fi ;;
 *) exit 2 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(gh), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BIN", bin)
	t.Setenv("PAUSE", fmt.Sprint(pause))
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	numbers := []int{11, 12, 13}
	var p loopProgress
	var out bytes.Buffer
	path := loopJobPath(dir, id, ".progress.json")
	opts := prLoopOptions{Repo: "github.com/owner/repo", NeedsHumanLabel: "needs-human", jobProgress: &p, saveJobProgress: func() error { return saveLoopJSON(path, p) }}
	var issues *issueLoop
	if kind == "issue-loop" {
		numbers = []int{1, 2, 3}
		issues = &issueLoop{repo: issueLoopRepository{ID: "repo", URL: "https://github.com/owner/repo", host: "github.com", path: "owner/repo"}, numbers: numbers, options: opts, out: &out}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// Stop once after confirming item B and again as item C starts.
	// Each restart reads just the atomic progress file.
	if pause {
		save := opts.saveJobProgress
		for _, index := range []int{1, 2} {
			opts.saveJobProgress = func() error {
				if err := save(); err != nil {
					return err
				}
				if p.Index == index && len(p.Results) == 2 {
					return context.Canceled
				}
				return nil
			}
			if err := runPRBatch(ctx, opts, numbers[p.Index:], issues, &out); !errors.Is(err, context.Canceled) {
				t.Fatalf("stop at %d: %v\n%s", index, err, &out)
			}
			p = loopProgress{}
			if err := readLoopJSON(path, &p); err != nil {
				t.Fatal(err)
			}
			saveTaskJob(t, dir, id, jobRunning, kind, numbers, nil)
			report, err := loadTaskReport(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			a, b := taskByNumber(t, report, numbers[0]), taskByNumber(t, report, numbers[1])
			if a.State != taskBlocked || !strings.Contains(a.Reason, "needs-human") || a.PR != 11 || b.State != taskDone || b.PR != 12 {
				t.Fatalf("restart at %d: %+v", index, report.Tasks)
			}
			opts.jobStartIndex = p.Index
		}
		opts.saveJobProgress = save
	}
	if err := runPRBatch(ctx, opts, numbers[p.Index:], issues, &out); err != nil {
		t.Fatalf("%v\n%s", err, &out)
	}
	saveTaskJob(t, dir, id, jobDone, kind, numbers, nil)
	run := func(args ...string) string {
		t.Helper()
		c := newTasksCommand()
		c.SetArgs(args)
		var buf bytes.Buffer
		c.SetOut(&buf)
		if err := c.Execute(); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}
	// The commands must work with no GitHub executable available.
	t.Setenv("PATH", t.TempDir())
	table := run("list")
	var report taskReport
	if err := json.Unmarshal([]byte(run("list", "--json")), &report); err != nil {
		t.Fatal(err)
	}
	for i, n := range numbers {
		task := taskByNumber(t, report, n)
		state := taskDone
		detail := run("show", task.ID)
		if i == 0 && pause {
			state = taskBlocked
			if !strings.Contains(task.Reason, "needs-human") || !strings.Contains(task.Next, "remove") || !strings.Contains(detail, "needs-human") {
				t.Errorf("missing handoff: %s", detail)
			}
		}
		url := fmt.Sprintf("https://github.com/owner/repo/pull/%d", 11+i)
		if task.State != state || task.PRURL != url || !strings.Contains(table, url) || !strings.Contains(detail, url) || !strings.Contains(detail, "State:    "+state) {
			t.Errorf("want %s %s, got %+v", state, url, task)
		}
	}
	var blocked taskReport
	if err := json.Unmarshal([]byte(run("list", "--state", "blocked", "--json")), &blocked); err != nil {
		t.Fatal(err)
	}
	if pause && (len(blocked.Tasks) != 1 || blocked.Tasks[0].Number != numbers[0]) || !pause && len(blocked.Tasks) != 0 {
		t.Errorf("blocked = %+v", blocked)
	}
}

func TestTasksRetryReplacesOnlyOneResult(t *testing.T) {
	dir := taskTestState(t)
	const id = "0000000000000214"
	numbers := []int{7, 8}
	p := runTaskRunner(t, dir, id, numbers, nil)
	first := p.Results[7]
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(`#!/bin/sh
echo '{"number":8,"state":"MERGED","labels":[]}'
`), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	opts := prLoopOptions{Repo: "github.com/owner/repo", NeedsHumanLabel: "needs-human", jobStartIndex: p.Index, jobProgress: &p, saveJobProgress: func() error { return saveLoopJSON(loopJobPath(dir, id, ".progress.json"), p) }}
	var out bytes.Buffer
	if err := runPRBatch(t.Context(), opts, numbers[p.Index:], nil, &out); err != nil {
		t.Fatal(err)
	}
	saveTaskJob(t, dir, id, jobDone, "pr-loop", numbers, nil)
	report, err := loadTaskReport(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if p.Results[7] != first || taskByNumber(t, report, 7).State != taskBlocked || taskByNumber(t, report, 8).State != taskDone {
		t.Fatalf("retry: %+v", report.Tasks)
	}
}

// Once the label is gone, a resumed item is working again. Its saved pause must
// not hide that.
func TestTasksResumedItemDropsItsPause(t *testing.T) {
	dir := taskTestState(t)
	const id = "0000000000000214"
	p := runTaskRunner(t, dir, id, []int{7}, nil)
	if !p.Results[7].Paused {
		t.Fatalf("results = %+v", p.Results)
	}
	fakeLabelGH(t, "")
	dispatched := false
	opts := prLoopOptions{Repo: "github.com/owner/repo", NeedsHumanLabel: "needs-human", jobProgress: &p}
	opts.saveJobProgress = func() error {
		// The first save starts the item; the second follows the label check.
		if dispatched {
			return context.Canceled
		}
		dispatched = true
		return nil
	}
	var out bytes.Buffer
	if err := runPRBatch(t.Context(), opts, []int{7}, nil, &out); !errors.Is(err, context.Canceled) {
		t.Fatalf("resume: %v\n%s", err, &out)
	}
	job := loopJob{ID: id, State: jobRunning, Spec: loopJobSpec{Kind: "pr-loop", Numbers: []int{7}, Options: opts}}
	task := projectJobTasks(t.Context(), tmux.NewFakeExecutor(), job, p, nil)[0]
	if task.State != taskRunning || task.Next != "" {
		t.Fatalf("resumed task = %+v", task)
	}
}

func TestTasksLegacyBatchCannotConfirmMissingResults(t *testing.T) {
	dir := taskTestState(t)
	saveTaskJob(t, dir, "0000000000000214", jobDone, "issue-loop", []int{7, 8, 9}, &loopProgress{Index: 1, Item: 8, PR: 12})
	report, err := loadTaskReport(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []int{7, 8, 9} {
		task := taskByNumber(t, report, n)
		if task.State != taskBlocked || !strings.Contains(task.Reason, "cannot confirm") || !strings.Contains(task.Next, "jobs logs") {
			t.Errorf("legacy: %+v", task)
		}
	}
}
