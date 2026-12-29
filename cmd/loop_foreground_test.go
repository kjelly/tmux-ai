package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type historyForge struct {
	memoryLoopForge
	merged  bool
	onPhase func()
}

func (*historyForge) repository(context.Context, string) (issueLoopRepository, error) {
	return issueLoopRepository{ID: "R", host: "github.com", path: "owner/repo"}, nil
}
func (f *historyForge) phase(context.Context, string, int) (prPhase, error) {
	if f.fail != nil {
		return "", f.fail
	}
	f.onPhase()
	f.merged = true
	return prMerged, nil
}

func (f *historyForge) issue(ctx context.Context, r issueLoopRepository, n int, d time.Duration) (issueLoopStatus, error) {
	s, err := f.memoryLoopForge.issue(ctx, r, n, d)
	if f.merged {
		s.Issue.State = "CLOSED"
	}
	return s, err
}

func TestForegroundHistoryEntrypoints(t *testing.T) {
	for _, issues := range []bool{true, false} {
		taskTestState(t)
		f := &historyForge{onPhase: func() {
			if out := runLoopStats(t, "--repo", "owner/repo"); !strings.Contains(out, "running=1") {
				t.Errorf("issues=%v: %s", issues, out)
			}
		}}
		ctx := context.WithValue(t.Context(), forgeContextKey{}, f)
		o := testPRLoopOptions()
		o.Forge = f.name()
		if err := executeLoop(ctx, io.Discard, o, []int{7}, issues, ""); err != nil {
			t.Fatal(err)
		}
		if out := runLoopStats(t, "--repo", "owner/repo"); !strings.Contains(out, "done=1") {
			t.Errorf("issues=%v: %s", issues, out)
		}
	}
}

func TestForegroundStopsBeforeReview(t *testing.T) {
	for _, issues := range []bool{true, false} {
		for _, tc := range []struct {
			err           error
			state, reason string
		}{
			{&prAgentBlocker{reason: "SECRET"}, taskBlocked, "agent_blocked"},
			{context.Canceled, taskCancelled, "cancelled"},
			{errTaskAgentExited, jobFailed, "agent_exit"},
			{errors.New("SECRET"), jobFailed, "failed"},
		} {
			dir := taskTestState(t)
			f := &historyForge{}
			f.fail = tc.err
			ctx := context.WithValue(t.Context(), forgeContextKey{}, f)
			o := testPRLoopOptions()
			o.Forge = f.name()
			if err := executeLoop(ctx, io.Discard, o, []int{7, 12}, issues, ""); !errors.Is(err, tc.err) {
				t.Fatal(err)
			}
			h, err := readLoopHistory()
			if err != nil || len(h.foreground) != 1 {
				t.Fatalf("%v %+v", err, h)
			}
			item := h.foreground[0]
			if item.State != tc.state || item.Reason != tc.reason || issues && (item.PR != 8 || item.Issue != 7) || !issues && item.PR != 7 {
				t.Fatalf("%+v", item)
			}
			data, err := os.ReadFile(filepath.Join(dir, "foreground", item.filename()))
			if err != nil || strings.Contains(string(data), "SECRET") {
				t.Fatal(err, string(data))
			}
			if out := runLoopFailures(t, "--checkout", ".", "--json"); !strings.Contains(out, `"category":"`+tc.reason+`"`) {
				t.Fatal(out)
			}
		}
	}
}

func TestForegroundConcurrentHistory(t *testing.T) {
	dir := taskTestState(t)
	repo := issueLoopRepository{ID: "R", host: "github.com", path: "owner/repo"}
	start := time.Date(2024, 12, 27, 12, 0, 0, 0, time.UTC)
	paths := []string{t.TempDir(), t.TempDir()}
	var wg sync.WaitGroup
	for i := range 3 {
		job := ""
		if i == 2 {
			job = "0000000000000001"
		}
		a, err := newLoopAdmission(dir, repo, 3, job)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.acquire(t.Context(), []string{fmt.Sprintf("pr#%d", i+1)}, func(string) {}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(a.release)
		a.record.Started = start.Add(time.Duration(i) * time.Second)
		wg.Add(1)
		go func() {
			defer wg.Done()
			item := a.startHistory(newAdmissionToken(), i+1, i == 0)
			if i == 2 {
				if item != nil {
					t.Error("background lease counted twice")
				}
				return
			}
			item.Checkout = paths[i]
			if i == 0 {
				item.transition("issue", start)
				item.link(8)
				item.transition("handoff", start.Add(time.Second))
			}
			item.transition("draft", start.Add(3*time.Second))
			if i == 0 {
				item.State, item.Reason = taskBlocked, "agent_blocked"
				item.transition("", start.Add(5*time.Second))
			}
		}()
	}
	wg.Wait()
	id := "0000000000000001"
	job := loopJob{ID: id, State: jobFailed, Spec: loopJobSpec{Dir: paths[1], Kind: "pr-loop", Numbers: []int{3}, Options: prLoopOptions{Repo: "owner/repo"}}}
	file := loopJobPath(dir, id, ".job.json")
	if err := saveLoopJSON(file, job); err != nil {
		t.Fatal(err)
	}
	progress := loopJobPath(dir, id, ".progress.json")
	if err := saveLoopJSON(progress, loopProgress{Item: 3}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(progress, start, start); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(file, start, start); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	w := historyWindow{start, start.Add(5 * time.Second), historyRepo("owner/repo")}
	h, err := readLoopHistory()
	if err != nil {
		t.Fatal(err)
	}
	stats := summarizeLoopHistory(h, w)
	if stats.Tasks[taskRunning] != 1 || stats.Tasks[jobFailed] != 1 || stats.Tasks[taskBlocked] != 1 || stats.Decided != 1 || stats.Stages["draft"].Unknown != 1 || *stats.Stages["handoff"].Median != 2 {
		t.Fatalf("%+v", stats)
	}
	w.through = w.through.Add(-time.Nanosecond)
	if summarizeLoopHistory(h, w).Tasks[taskBlocked] != 0 {
		t.Fatal("upper bound ignored")
	}
	for i, path := range paths {
		args := []string{"--since", "1000000h", "--checkout", path, "--repo", "owner/repo"}
		var report loopStats
		data := runLoopStats(t, append(args, "--json")...)
		if err := json.Unmarshal([]byte(data), &report); err != nil || report.Tasks[taskRunning] != i || report.Tasks[jobFailed] != i || report.Tasks[taskBlocked] != 1-i {
			t.Fatal(err, data)
		}
		if out := runLoopStats(t, args...); !strings.Contains(out, fmt.Sprintf("running=%d", i)) {
			t.Fatal(out)
		}
		if out := runLoopFailures(t, args...); strings.Contains(out, "agent_blocked") != (i == 0) {
			t.Fatal(out)
		}
	}
}

func TestForegroundInterruptedAndTrim(t *testing.T) {
	dir := taskTestState(t)
	a, err := newLoopAdmission(dir, issueLoopRepository{ID: "R", path: "owner/repo"}, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if _, err := a.acquire(t.Context(), []string{"issue#1"}, func(string) {}); err != nil {
			t.Fatal(err)
		}
		item := a.startHistory(newAdmissionToken(), i+1, true)
		item.transition("issue", time.Now())
		a.release()
	}
	root := filepath.Join(dir, "foreground")
	trimForeground(root, 2)
	if err := os.WriteFile(filepath.Join(root, "broken.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	h, err := readLoopHistory()
	if err != nil || h.invalid != 1 || len(h.foreground) != 2 || h.foreground[0].Issue != 2 {
		t.Fatalf("%v %+v", err, h)
	}
	if out := runLoopStats(t); !strings.Contains(out, "running=0 unknown=2") || !strings.Contains(out, "issue 0 unknown unknown 2") {
		t.Fatal(out)
	}
	if out := runLoopFailures(t); !strings.Contains(out, "interrupted false 2") {
		t.Fatal(out)
	}
}
