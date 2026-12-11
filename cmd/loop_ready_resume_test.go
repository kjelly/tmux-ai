package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRecordLoopReadyTask(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	progress := &loopProgress{Item: 42, PR: 42}
	path := filepath.Join(t.TempDir(), "progress.json")
	options := prLoopOptions{jobProgress: progress, saveJobProgress: func() error { return saveLoopJSON(path, progress) }}
	task, err := newGenericPRTask(42, prReady, "https://github.com/owner/repo/pull/42")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(task.dir)
	if err := recordLoopReadyTask(options, task, "%7"); err != nil {
		t.Fatal(err)
	}
	var saved loopProgress
	if err := readLoopJSON(path, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Ready == nil || saved.Ready.PR != 42 || saved.Ready.Dir != task.dir || saved.Ready.Pane != "%7" {
		t.Fatalf("saved Ready task = %+v", saved.Ready)
	}
	if err := recordLoopReadyTask(options, &genericPRTask{number: 42, phase: prDraft}, "%6"); err != nil {
		t.Fatal(err)
	}
	if err := readLoopJSON(path, &saved); err != nil || saved.Ready != nil {
		t.Fatalf("Ready task kept after a Draft dispatch: %+v, %v", saved.Ready, err)
	}
}

// A job stopped after it delivered a Ready task. The agent may still be
// working, or it may have written reports that GitHub alone does not show, so
// an observe resume stops for the user, and a confirmed retry continues from
// the GitHub state without the task or the panes it does not need.
func TestLoopWorkerStopsForDeliveredReadyTask(t *testing.T) {
	head := strings.Repeat("a", 40)
	bin := t.TempDir()
	const gh = `#!/bin/sh
printf '%s\n' "$*" >> "$TMUXAI_TEST_GH_LOG"
case "$*" in
  *'--json number,url,headRefName'*) printf '%s' '{"number":42,"url":"https://github.com/owner/repo/pull/42","headRefName":"fix"}';;
  *'--json number,state,isDraft,labels,headRefOid,url'*) printf '{"number":42,"state":"%s","isDraft":false,"labels":[],"headRefOid":"%s","url":"https://github.com/owner/repo/pull/42"}' "$TMUXAI_TEST_STATE" "$TMUXAI_TEST_HEAD";;
  *'--json number,state,isDraft,labels'*) printf '{"number":42,"state":"%s","isDraft":false,"labels":[]}' "$TMUXAI_TEST_STATE";;
  *) exit 42;;
esac
`
	for name, script := range map[string]string{"gh": gh, "tmux": "#!/bin/sh\necho \"can't find pane\" >&2\nexit 1\n"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMUXAI_TEST_HEAD", head)
	ghLog := filepath.Join(bin, "gh.log")
	t.Setenv("TMUXAI_TEST_GH_LOG", ghLog)
	previousModel, previousHost := model, ollamaHost
	t.Cleanup(func() { model, ollamaHost = previousModel, previousHost })
	const id = "0000000000000001"
	numbers, jobDir := []int{42}, ""
	run := func(t *testing.T, state, resume, kind string) (string, string, error) {
		t.Helper()
		os.Remove(ghLog)
		t.Setenv("TMUXAI_TEST_STATE", state)
		t.Setenv("TMPDIR", t.TempDir())
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		dir := t.TempDir()
		jobDir = dir
		options := testPRLoopOptions()
		options.Repo = "owner/repo"
		options.GenericPrompts, options.StablePolls = true, 1
		options.DraftPane, options.ReadyPane = "%6", "%7"
		job := loopJob{ID: id, State: jobRunning, Resume: resume, Spec: loopJobSpec{Kind: kind, Dir: dir, Numbers: numbers,
			Options: options, DraftIdentity: "/tmp/tmux/socket\t100\t400", ReadyIdentity: "/tmp/tmux/socket\t100\t401"}}
		if err := saveLoopJSON(loopJobPath(dir, id, ".job.json"), job); err != nil {
			t.Fatal(err)
		}
		task, err := newGenericPRTask(42, prReady, "https://github.com/owner/repo/pull/42")
		if err != nil {
			t.Fatal(err)
		}
		report := `{"pr":42,"head_sha":"` + head + `","reason":"required check failed"}`
		if err := os.WriteFile(filepath.Join(task.dir, "blocker.json"), []byte(report), 0o600); err != nil {
			t.Fatal(err)
		}
		progress := loopProgress{Item: numbers[0], PR: 42, Phase: "ready", Ready: &loopReadyTask{PR: 42, Dir: task.dir, Pane: "%7"}}
		if err := saveLoopJSON(loopJobPath(dir, id, ".progress.json"), progress); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		err = runLoopWorker(context.Background(), &out, dir, id)
		return task.dir, out.String(), err
	}
	for _, kind := range []string{"pr-loop", "issue-loop"} {
		for _, state := range []string{"OPEN", "MERGED"} {
			t.Run("an observe resume stops before GitHub: "+kind+" "+state, func(t *testing.T) {
				taskDir, out, err := run(t, state, "observe", kind)
				if err == nil || !strings.Contains(err.Error(), "--retry") || !strings.Contains(err.Error(), taskDir) || !strings.Contains(err.Error(), "%7") {
					t.Fatalf("worker = %v\n%s", err, out)
				}
				if calls, _ := os.ReadFile(ghLog); len(calls) != 0 {
					t.Fatalf("the stopped resume read GitHub:\n%s", calls)
				}
				if _, err := os.Stat(filepath.Join(taskDir, "blocker.json")); err != nil {
					t.Fatalf("the Ready reports were removed: %v", err)
				}
			})
		}
	}
	t.Run("the confirmed retry accepts the merge without the panes", func(t *testing.T) {
		if _, out, err := run(t, "MERGED", "retry", "pr-loop"); err != nil || !strings.Contains(out, "merged; stopped") {
			t.Fatalf("worker = %v\n%s", err, out)
		}
	})
	t.Run("a retry that needs a pane still requires the submitted panes", func(t *testing.T) {
		_, out, err := run(t, "OPEN", "retry", "pr-loop")
		if err == nil || !strings.Contains(err.Error(), "can't find pane") || strings.Contains(out, "->") {
			t.Fatalf("worker = %v\n%s", err, out)
		}
	})
	// The server can exit after the worker finished and before it recorded the
	// result. The item's completion clears its Ready task, so the next resume
	// neither stops for it nor runs the item again.
	t.Run("a finished item is recorded with its Ready task cleared", func(t *testing.T) {
		defer func() { numbers = []int{42} }()
		for _, batch := range [][]int{{42}, {42, 42}} {
			numbers = batch
			if _, out, err := run(t, "MERGED", "retry", "pr-loop"); err != nil {
				t.Fatalf("worker = %v\n%s", err, out)
			}
			path := loopJobPath(jobDir, id, ".progress.json")
			var saved loopProgress
			if err := readLoopJSON(path, &saved); err != nil || !saved.Done || saved.Ready != nil || saved.Index != len(batch)-1 {
				t.Fatalf("saved progress = %+v, %v; want the last item done without a Ready task", saved, err)
			}
			var job loopJob
			if err := readLoopJSON(loopJobPath(jobDir, id, ".job.json"), &job); err != nil {
				t.Fatal(err)
			}
			job.Resume = "observe"
			if err := saveLoopJSON(loopJobPath(jobDir, id, ".job.json"), job); err != nil {
				t.Fatal(err)
			}
			var again bytes.Buffer
			if err := runLoopWorker(context.Background(), &again, jobDir, id); err != nil {
				t.Fatalf("resume after a lost result = %v\n%s", err, &again)
			}
			if !strings.Contains(again.String(), "finished before the job stopped") {
				t.Fatalf("output = %q", &again)
			}
		}
	})
	t.Run("a job resumed after a finished item continues with the next one", func(t *testing.T) {
		numbers = []int{41, 42}
		defer func() { numbers = []int{42} }()
		t.Setenv("TMUXAI_TEST_STATE", "MERGED")
		dir := t.TempDir()
		options := testPRLoopOptions()
		options.Repo, options.GenericPrompts, options.StablePolls = "owner/repo", true, 1
		options.DraftPane, options.ReadyPane = "%6", "%7"
		job := loopJob{ID: id, State: jobRunning, Resume: "observe", Spec: loopJobSpec{Kind: "pr-loop", Dir: dir, Numbers: numbers, Options: options}}
		if err := saveLoopJSON(loopJobPath(dir, id, ".job.json"), job); err != nil {
			t.Fatal(err)
		}
		if err := saveLoopJSON(loopJobPath(dir, id, ".progress.json"), loopProgress{Item: 41, PR: 41, Phase: "merged", Done: true}); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := runLoopWorker(context.Background(), &out, dir, id); err != nil {
			t.Fatalf("worker = %v\n%s", err, &out)
		}
		var saved loopProgress
		if err := readLoopJSON(loopJobPath(dir, id, ".progress.json"), &saved); err != nil || saved.Index != 1 || saved.Item != 42 || !saved.Done {
			t.Fatalf("saved progress = %+v, %v", saved, err)
		}
		if strings.Contains(out.String(), "#41") {
			t.Fatalf("the finished item ran again:\n%s", &out)
		}
	})
}
