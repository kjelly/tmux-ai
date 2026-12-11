package cmd

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/llmore/tmux-ai/internal/tmux"
)

func TestLoopJobResumesRetainedReadyTask(t *testing.T) {
	const identityQuery = "display-message -p -t %7 " + loopPaneIdentity
	const stateQuery = "display-message -p -t %7 " + paneStateFormat
	const identity = "/tmp/tmux/socket\t100\t401"
	const prURL = "https://github.com/owner/repo/pull/42"
	ctx := context.Background()
	seed := func(t *testing.T) (prLoopOptions, *loopProgress, *tmux.FakeExecutor, *genericPRTask, *draftReadyGate) {
		t.Helper()
		t.Setenv("TMPDIR", t.TempDir())
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		progress := &loopProgress{Item: 42, PR: 42}
		path := filepath.Join(t.TempDir(), "progress.json")
		options := prLoopOptions{jobProgress: progress, saveJobProgress: func() error { return saveLoopJSON(path, progress) }}
		ex := tmux.NewFakeExecutor()
		ex.ExecResult[identityQuery] = identity + "\n"
		ex.ExecResult[stateQuery] = "0|0||claude"
		task, err := newGenericPRTask(42, prReady, prURL)
		if err != nil {
			t.Fatal(err)
		}
		if err := recordLoopReadyTask(ctx, ex, options, task, "%7"); err != nil {
			t.Fatal(err)
		}
		// A restarted worker reads the record back from the progress file.
		saved := new(loopProgress)
		if err := readLoopJSON(path, saved); err != nil {
			t.Fatal(err)
		}
		if saved.Ready == nil || saved.Ready.Dir != task.dir || saved.Ready.Pane != "%7" || saved.Ready.Identity != identity {
			t.Fatalf("saved Ready task = %+v", saved.Ready)
		}
		options.jobProgress = saved
		gate, err := newDraftReadyGate(prURL, 42)
		if err != nil {
			t.Fatal(err)
		}
		return options, saved, ex, task, gate
	}
	receive := func(t *testing.T, task *genericPRTask) {
		t.Helper()
		if err := os.Mkdir(filepath.Join(task.dir, "received"), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("reads the retained agent's reports", func(t *testing.T) {
		options, _, ex, task, gate := seed(t)
		receive(t, task)
		var out bytes.Buffer
		resumed, err := resumeLoopReadyTask(ctx, ex, options, 42, prReady, gate, &out)
		if err != nil {
			t.Fatal(err)
		}
		if resumed == nil || resumed.dir != task.dir || resumed.pane != "%7" || resumed.phase != prReady || resumed.number != 42 || resumed.url != prURL {
			t.Fatalf("resumed task = %+v", resumed)
		}
		// The runner cannot know that the pane still holds the agent that
		// received the task, so it must never wait for that pane.
		if !resumed.reportsOnly || !strings.Contains(out.String(), "leaves that pane alone") {
			t.Fatalf("the task must be restored for its reports only: %+v\n%s", resumed, &out)
		}
		// The restored task is the one whose Ready reports gate a merge.
		head := strings.Repeat("a", 40)
		report := `{"pr":42,"head_sha":"` + head + `","reason":"required check failed"}`
		if err := os.WriteFile(filepath.Join(task.dir, "blocker.json"), []byte(report), 0o600); err != nil {
			t.Fatal(err)
		}
		resumed.recordFinding = nil
		if err := resumed.verifyReadyOutcome(42, "merged", head); err == nil || !strings.Contains(err.Error(), "required check failed") {
			t.Fatalf("Ready blocker from the retained agent was ignored: %v", err)
		}
	})
	t.Run("refuses a task whose agent is known to be gone", func(t *testing.T) {
		for name, tc := range map[string]struct {
			arrange func(*testing.T, *tmux.FakeExecutor, *genericPRTask)
			want    string
		}{
			"task directory removed": {func(t *testing.T, _ *tmux.FakeExecutor, task *genericPRTask) {
				if err := os.RemoveAll(task.dir); err != nil {
					t.Fatal(err)
				}
			}, "is gone"},
			"no receipt": {func(*testing.T, *tmux.FakeExecutor, *genericPRTask) {}, "has no receipt"},
			"pane replaced": {func(t *testing.T, ex *tmux.FakeExecutor, task *genericPRTask) {
				receive(t, task)
				ex.ExecResult[identityQuery] = "/tmp/tmux/socket\t100\t999\n"
			}, "was replaced"},
			"pane closed": {func(t *testing.T, ex *tmux.FakeExecutor, task *genericPRTask) {
				receive(t, task)
				delete(ex.ExecResult, identityQuery)
				ex.ExecHook = func(args []string) (string, bool, error) {
					if strings.Join(args, " ") == identityQuery {
						return "", true, errors.New("can't find pane: %7")
					}
					return "", false, nil
				}
			}, "is unavailable"},
			// The launch shell keeps the pane identity after its agent exits.
			"agent exited to its shell": {func(t *testing.T, ex *tmux.FakeExecutor, task *genericPRTask) {
				receive(t, task)
				ex.ExecResult[stateQuery] = "0|0||bash"
			}, "has no agent"},
			"pane is dead": {func(t *testing.T, ex *tmux.FakeExecutor, task *genericPRTask) {
				receive(t, task)
				ex.ExecResult[stateQuery] = "0|1||claude"
			}, "has no agent"},
		} {
			t.Run(name, func(t *testing.T) {
				options, _, ex, task, gate := seed(t)
				tc.arrange(t, ex, task)
				resumed, err := resumeLoopReadyTask(ctx, ex, options, 42, prReady, gate, &bytes.Buffer{})
				if resumed != nil || err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "--retry") {
					t.Fatalf("resume = %+v, %v; want error containing %q and the retry command", resumed, err, tc.want)
				}
			})
		}
	})
	t.Run("a queued or merged PR needs no pane", func(t *testing.T) {
		for _, phase := range []prPhase{prQueued, prMerged} {
			options, _, ex, task, gate := seed(t)
			ex.ExecHook = func(args []string) (string, bool, error) {
				t.Fatalf("%s: queried tmux for a pane the runner does not use: %v", phase, args)
				return "", true, nil
			}
			resumed, err := resumeLoopReadyTask(ctx, ex, options, 42, phase, gate, &bytes.Buffer{})
			if err != nil || resumed == nil || resumed.dir != task.dir || !resumed.reportsOnly {
				t.Fatalf("%s: resume = %+v, %v; want the reports of the saved task", phase, resumed, err)
			}
			if err := os.RemoveAll(task.dir); err != nil {
				t.Fatal(err)
			}
			if _, err := resumeLoopReadyTask(ctx, ex, options, 42, phase, gate, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "cannot be checked") {
				t.Fatalf("%s accepted without the saved Ready reports: %v", phase, err)
			}
		}
	})
	t.Run("reports when the job delivered no Ready task", func(t *testing.T) {
		options, saved, ex, _, gate := seed(t)
		for name, record := range map[string]*loopReadyTask{"none": nil, "another PR": {PR: 41, Dir: saved.Ready.Dir, Pane: "%7", Identity: identity}} {
			saved.Ready = record
			var out bytes.Buffer
			resumed, err := resumeLoopReadyTask(ctx, ex, options, 42, prReady, gate, &out)
			if resumed != nil || err != nil || !strings.Contains(out.String(), "recorded no Ready task") {
				t.Fatalf("%s: resume = %+v, %v, output %q", name, resumed, err, out.String())
			}
		}
	})
	t.Run("a Draft task replaces the record", func(t *testing.T) {
		options, saved, ex, _, _ := seed(t)
		if err := recordLoopReadyTask(ctx, ex, options, &genericPRTask{number: 42, phase: prDraft}, "%8"); err != nil {
			t.Fatal(err)
		}
		if saved.Ready != nil {
			t.Fatalf("Ready task kept after a Draft dispatch: %+v", saved.Ready)
		}
	})
}

// A PR can merge while its job is stopped. The resumed runner then sees MERGED
// on its first query and must check the retained Ready agent's reports first.
func TestLoopJobChecksReadyReportsWhenResumedPRIsMerged(t *testing.T) {
	const prURL = "https://github.com/owner/repo/pull/42"
	head := strings.Repeat("a", 40)
	bin := t.TempDir()
	const gh = `#!/bin/sh
case "$*" in
  *'--json number,url,headRefName'*) printf '%s' '{"number":42,"url":"https://github.com/owner/repo/pull/42","headRefName":"fix"}';;
  *'--json number,state,isDraft,labels,headRefOid,url'*) printf '{"number":42,"state":"MERGED","isDraft":false,"labels":[],"headRefOid":"%s","url":"https://github.com/owner/repo/pull/42"}' "$TMUXAI_TEST_HEAD";;
  *'--json number,state,isDraft,labels'*)
    if [ -e "$TMUXAI_TEST_DRAFT_ONCE" ]; then
      rm "$TMUXAI_TEST_DRAFT_ONCE"
      printf '%s' '{"number":42,"state":"OPEN","isDraft":true,"labels":[]}'
    else
      printf '%s' '{"number":42,"state":"MERGED","isDraft":false,"labels":[]}'
    fi;;
  *) exit 42;;
esac
`
	for name, script := range map[string]string{"gh": gh, "tmux": "#!/bin/sh\nexit 1\n"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMUXAI_TEST_HEAD", head)
	draftOnce := filepath.Join(bin, "draft-once")
	t.Setenv("TMUXAI_TEST_DRAFT_ONCE", draftOnce)
	managedAgents := false
	run := func(t *testing.T, blocker bool) (string, string, error) {
		t.Helper()
		t.Setenv("TMPDIR", t.TempDir())
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		task, err := newGenericPRTask(42, prReady, prURL)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(task.dir, "received"), 0o700); err != nil {
			t.Fatal(err)
		}
		if blocker {
			report := `{"pr":42,"head_sha":"` + head + `","reason":"required check failed"}`
			if err := os.WriteFile(filepath.Join(task.dir, "blocker.json"), []byte(report), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		progress := &loopProgress{Item: 42, PR: 42, Ready: &loopReadyTask{PR: 42, Dir: task.dir, Pane: "%7", Identity: "/tmp/tmux/socket\t100\t401"}}
		options := testPRLoopOptions()
		options.GenericPrompts, options.Observe, options.jobObserving = true, true, true
		options.StablePolls = 1
		if managedAgents {
			options.DraftPane, options.ReadyPane = "", ""
			options.DraftAgent, options.ReadyAgent = "claude", "codex"
		}
		options.jobProgress, options.saveJobProgress = progress, func() error { return nil }
		var out bytes.Buffer
		err = runPRBatch(context.Background(), options, []int{42}, nil, &out)
		return task.dir, out.String(), err
	}
	t.Run("an unresolved blocker stops the job", func(t *testing.T) {
		_, out, err := run(t, true)
		if err == nil || !strings.Contains(err.Error(), "unresolved Ready report blocker.json") || !strings.Contains(err.Error(), "required check failed") ||
			strings.Contains(out, "merged; stopped") {
			t.Fatalf("merged PR hid the retained Ready blocker: %v\n%s", err, out)
		}
	})
	t.Run("a merge right after a Draft read still checks the blocker", func(t *testing.T) {
		// The resume read sees Draft and the next read of the same poll sees the merge.
		if err := os.WriteFile(draftOnce, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		_, out, err := run(t, true)
		if _, statErr := os.Stat(draftOnce); !os.IsNotExist(statErr) {
			t.Fatalf("the Draft read was not consumed: %v", statErr)
		}
		if err == nil || !strings.Contains(err.Error(), "unresolved Ready report blocker.json") || strings.Contains(out, "merged; stopped") {
			t.Fatalf("merge after a Draft read hid the retained Ready blocker: %v\n%s", err, out)
		}
	})
	// The retained pane may hold only a launcher whose agent exited. A managed
	// runner must not take that pane back and wait for a prompt there.
	t.Run("a managed job finishes without waiting for the retained pane", func(t *testing.T) {
		managedAgents = true
		defer func() { managedAgents = false }()
		done := make(chan struct{})
		var out string
		var err error
		go func() {
			defer close(done)
			_, out, err = run(t, false)
		}()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			t.Fatal("the runner is still waiting on the retained pane")
		}
		if err != nil || !strings.Contains(out, "merged; stopped") || !strings.Contains(out, "leaves that pane alone") {
			t.Fatalf("run = %v\n%s", err, out)
		}
	})
	t.Run("a merge without reports completes", func(t *testing.T) {
		dir, out, err := run(t, false)
		if err != nil || !strings.Contains(out, "merged; stopped") {
			t.Fatalf("run = %v\n%s", err, out)
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("finished Ready task directory was kept: %v", err)
		}
	})
}

// An issue-loop job finds the issue already closed by its merged PR. It must
// still hand that PR to the PR loop when the job retained a Ready task for it.
func TestIssueLoopJobChecksReadyReportsWhenResumedPRIsMerged(t *testing.T) {
	head := strings.Repeat("a", 40)
	bin := t.TempDir()
	const gh = `#!/bin/sh
case "$1 $2" in
  'api graphql') printf '%s' '{"data":{"node":{"issue":{"number":12,"url":"https://github.com/owner/repo/issues/12","state":"CLOSED",
    "timelineItems":{"nodes":[{"closer":{"__typename":"PullRequest","number":40,"url":"https://github.com/owner/repo/pull/40","state":"MERGED","baseRepository":{"id":"repo"}}}]}}}}}';;
  'pr view')
    case "$*" in
      *'--json number,url,headRefName'*) printf '%s' '{"number":40,"url":"https://github.com/owner/repo/pull/40","headRefName":"tmux-ai/issue-12"}';;
      *'--json number,state,isDraft,labels,headRefOid,url'*) printf '{"number":40,"state":"MERGED","isDraft":false,"labels":[],"headRefOid":"%s","url":"https://github.com/owner/repo/pull/40"}' "$TMUXAI_TEST_HEAD";;
      *'--json number,state,isDraft,labels'*) printf '%s' '{"number":40,"state":"MERGED","isDraft":false,"labels":[]}';;
      *) exit 42;;
    esac;;
  *) exit 42;;
esac
`
	for name, script := range map[string]string{"gh": gh, "tmux": "#!/bin/sh\nexit 1\n"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMUXAI_TEST_HEAD", head)
	run := func(t *testing.T, retained, blocker bool) (*loopProgress, string, error) {
		t.Helper()
		t.Setenv("TMPDIR", t.TempDir())
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		progress := &loopProgress{Item: 12, PR: 40}
		if retained {
			task, err := newGenericPRTask(40, prReady, "https://github.com/owner/repo/pull/40")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Join(task.dir, "received"), 0o700); err != nil {
				t.Fatal(err)
			}
			if blocker {
				report := `{"pr":40,"head_sha":"` + head + `","reason":"required check failed"}`
				if err := os.WriteFile(filepath.Join(task.dir, "blocker.json"), []byte(report), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			progress.Ready = &loopReadyTask{PR: 40, Dir: task.dir, Pane: "%7", Identity: "/tmp/tmux/socket\t100\t401"}
		}
		options := testPRLoopOptions()
		options.Repo = "github.com/owner/repo"
		options.GenericPrompts, options.Observe, options.jobObserving = true, true, true
		options.StablePolls = 1
		options.jobProgress, options.saveJobProgress = progress, func() error { return nil }
		var out bytes.Buffer
		issues := &issueLoop{repo: issueLoopRepository{ID: "repo", URL: "https://github.com/owner/repo", host: "github.com", path: "owner/repo"},
			numbers: []int{12}, options: options, out: &out}
		err := runPRBatch(context.Background(), options, []int{12}, issues, &out)
		return progress, out.String(), err
	}
	t.Run("an unresolved blocker stops the job", func(t *testing.T) {
		progress, out, err := run(t, true, true)
		if err == nil || !strings.Contains(err.Error(), "unresolved Ready report blocker.json") || !strings.Contains(err.Error(), "required check failed") ||
			progress.Phase == "no PR work needed" {
			t.Fatalf("merged issue PR hid the retained Ready blocker: %v (phase %q)\n%s", err, progress.Phase, out)
		}
	})
	t.Run("a merge without reports completes", func(t *testing.T) {
		if _, out, err := run(t, true, false); err != nil || !strings.Contains(out, "merged; stopped") {
			t.Fatalf("run = %v\n%s", err, out)
		}
	})
	t.Run("an issue without a retained Ready task is skipped", func(t *testing.T) {
		progress, out, err := run(t, false, false)
		if err != nil || progress.Phase != "no PR work needed" || !strings.Contains(out, "resolved by merged PR #40; skipping") {
			t.Fatalf("run = %v (phase %q)\n%s", err, progress.Phase, out)
		}
	})
}

// The submitted Ready pane was closed after its agent merged the PR. The
// resumed worker must still read the saved reports, and must leave them in
// place when they stop the job.
func TestLoopWorkerChecksReadyReportsAfterMergeAndPaneClosure(t *testing.T) {
	head := strings.Repeat("a", 40)
	bin := t.TempDir()
	const gh = `#!/bin/sh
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
	previousModel, previousHost := model, ollamaHost
	t.Cleanup(func() { model, ollamaHost = previousModel, previousHost })
	const id = "0000000000000001"
	blocker, numbers, jobDir := true, []int{42}, ""
	run := func(t *testing.T, state, resume string, keepTask bool) (string, string, error) {
		t.Helper()
		t.Setenv("TMUXAI_TEST_STATE", state)
		t.Setenv("TMPDIR", t.TempDir())
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		dir := t.TempDir()
		jobDir = dir
		options := testPRLoopOptions()
		options.Repo = "owner/repo"
		options.GenericPrompts, options.StablePolls = true, 1
		options.DraftPane, options.ReadyPane = "%6", "%7"
		job := loopJob{ID: id, State: jobRunning, Resume: resume, Spec: loopJobSpec{Kind: "pr-loop", Dir: dir, Numbers: numbers,
			Options: options, DraftIdentity: "/tmp/tmux/socket\t100\t400", ReadyIdentity: "/tmp/tmux/socket\t100\t401"}}
		if err := saveLoopJSON(loopJobPath(dir, id, ".job.json"), job); err != nil {
			t.Fatal(err)
		}
		task, err := newGenericPRTask(42, prReady, "https://github.com/owner/repo/pull/42")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(task.dir, "received"), 0o700); err != nil {
			t.Fatal(err)
		}
		report := `{"pr":42,"head_sha":"` + head + `","reason":"required check failed"}`
		if blocker {
			if err := os.WriteFile(filepath.Join(task.dir, "blocker.json"), []byte(report), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if !keepTask {
			if err := os.RemoveAll(task.dir); err != nil {
				t.Fatal(err)
			}
		}
		progress := loopProgress{Item: 42, PR: 42, Phase: "ready",
			Ready: &loopReadyTask{PR: 42, Dir: task.dir, Pane: "%7", Identity: "/tmp/tmux/socket\t100\t401"}}
		if err := saveLoopJSON(loopJobPath(dir, id, ".progress.json"), progress); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		err = runLoopWorker(context.Background(), &out, dir, id)
		return task.dir, out.String(), err
	}
	t.Run("the blocker stops the job and its reports are kept", func(t *testing.T) {
		taskDir, out, err := run(t, "MERGED", "observe", true)
		if err == nil || !strings.Contains(err.Error(), "unresolved Ready report blocker.json") || !strings.Contains(err.Error(), "required check failed") {
			t.Fatalf("worker = %v\n%s", err, out)
		}
		if _, err := os.Stat(filepath.Join(taskDir, "blocker.json")); err != nil {
			t.Fatalf("the failed job lost the Ready reports it still refers to: %v\n%s", err, out)
		}
		if !strings.Contains(out, "kept") {
			t.Fatalf("output = %q", out)
		}
	})
	// The server can exit after the worker finished and before it recorded the
	// result. The Ready task directory is gone by then, so the job must already
	// know that the item is complete.
	t.Run("a finished item is recorded before its reports are removed", func(t *testing.T) {
		blocker = false
		defer func() { blocker, numbers = true, []int{42} }()
		for _, batch := range [][]int{{42}, {42, 42}} {
			numbers = batch
			taskDir, out, err := run(t, "MERGED", "observe", true)
			if err != nil {
				t.Fatalf("worker = %v\n%s", err, out)
			}
			if _, err := os.Stat(taskDir); !os.IsNotExist(err) {
				t.Fatalf("task directory was not removed: %v", err)
			}
			path := loopJobPath(jobDir, id, ".progress.json")
			var saved loopProgress
			if err := readLoopJSON(path, &saved); err != nil || !saved.Done || saved.Ready != nil || saved.Index != len(batch)-1 {
				t.Fatalf("saved progress = %+v, %v; want the last item done without a Ready task", saved, err)
			}
			// The job record still says running with an observe resume.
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
	t.Run("a missing task directory stops an observe resume and advises a retry", func(t *testing.T) {
		if _, out, err := run(t, "MERGED", "observe", false); err == nil || !strings.Contains(err.Error(), "cannot be checked") || !strings.Contains(err.Error(), "--retry") {
			t.Fatalf("worker = %v\n%s", err, out)
		}
	})
	t.Run("the advised retry accepts the merge without the task or the panes", func(t *testing.T) {
		if _, out, err := run(t, "MERGED", "retry", false); err != nil || !strings.Contains(out, "merged; stopped") {
			t.Fatalf("worker = %v\n%s", err, out)
		}
	})
	t.Run("a retry that needs a pane still requires the submitted panes", func(t *testing.T) {
		_, out, err := run(t, "OPEN", "retry", false)
		if err == nil || !strings.Contains(err.Error(), "can't find pane") || strings.Contains(out, "->") {
			t.Fatalf("worker = %v\n%s", err, out)
		}
	})
}

// The explicit Ready pane holds a launcher whose agent exited: the pane has a
// foreground program but never shows an agent prompt. A job that resumed the PR
// in Ready and then sees the merge must go on to the next PR without waiting
// for that pane.
func TestLoopJobDoesNotWaitForRetainedPaneBetweenPRs(t *testing.T) {
	head := strings.Repeat("a", 40)
	bin := t.TempDir()
	const gh = `#!/bin/sh
state=MERGED
case "$*" in
  'pr view 42 '*)
    # PR 42 is seen in Ready a few times before GitHub reports the merge.
    count=$(cat "$TMUXAI_TEST_COUNT" 2>/dev/null || echo 0)
    echo $((count + 1)) > "$TMUXAI_TEST_COUNT"
    [ "$count" -ge 6 ] || state=OPEN;;
esac
number=$3
case "$*" in
  *'--json number,url,headRefName'*) printf '{"number":%s,"url":"https://github.com/owner/repo/pull/%s","headRefName":"fix"}' "$number" "$number";;
  *'--json number,state,isDraft,labels,headRefOid,url'*) printf '{"number":%s,"state":"%s","isDraft":false,"labels":[],"headRefOid":"%s","url":"https://github.com/owner/repo/pull/%s"}' "$number" "$state" "$TMUXAI_TEST_HEAD" "$number";;
  *'--json number,state,isDraft,labels'*) printf '{"number":%s,"state":"%s","isDraft":false,"labels":[]}' "$number" "$state";;
  *) exit 42;;
esac
`
	const tmuxShim = `#!/bin/sh
printf '%s\n' "$*" >> "$TMUXAI_TEST_TMUX_LOG"
case "$*" in
  'display-message -p -t '*' #{pane_id}') printf '%s\n' "$4";;
  'display-message -p -t '*'#{socket_path}'*) printf '/tmp/tmux/socket\t100\t401\n';;
  'display-message -p -t '*) printf '0|0||python3\n';;
  'capture-pane '*) printf 'launcher is running without an agent\n';;
  *) exit 1;;
esac
`
	for name, script := range map[string]string{"gh": gh, "tmux": tmuxShim} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMUXAI_TEST_HEAD", head)
	t.Setenv("TMUXAI_TEST_COUNT", filepath.Join(bin, "count"))
	log := filepath.Join(bin, "tmux.log")
	t.Setenv("TMUXAI_TEST_TMUX_LOG", log)
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	task, err := newGenericPRTask(42, prReady, "https://github.com/owner/repo/pull/42")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(task.dir, "received"), 0o700); err != nil {
		t.Fatal(err)
	}
	progress := &loopProgress{Item: 42, PR: 42, Ready: &loopReadyTask{PR: 42, Dir: task.dir, Pane: "%7", Identity: "/tmp/tmux/socket\t100\t401"}}
	options := testPRLoopOptions()
	options.DraftPane, options.ReadyPane = "%6", "%7"
	options.GenericPrompts, options.Observe, options.jobObserving = true, true, true
	options.StablePolls, options.PollInterval, options.PhaseTimeout = 1, 10*time.Millisecond, 3*time.Second
	options.jobProgress, options.saveJobProgress = progress, func() error { return nil }
	var out bytes.Buffer
	err = runPRBatch(context.Background(), options, []int{42, 43}, nil, &out)
	calls, _ := os.ReadFile(log)
	if err != nil || !strings.Contains(out.String(), "PR owner/repo#42: merged; stopped.") || !strings.Contains(out.String(), "PR owner/repo#43: merged; stopped.") {
		t.Fatalf("the batch did not reach the next PR: %v\n%s\ntmux calls:\n%s", err, &out, calls)
	}
	// The PR was seen in Ready with the restored task before it merged.
	if !strings.Contains(out.String(), "leaves that pane alone") || !strings.Contains(out.String(), "observing ready") {
		t.Fatalf("the Ready task was not restored while the PR was Ready:\n%s", &out)
	}
}

func TestGenericPRTaskLeavesPaneAlone(t *testing.T) {
	var none *genericPRTask
	if none.leavesPaneAlone() || (&genericPRTask{pane: "%7"}).leavesPaneAlone() || !(&genericPRTask{pane: "%7", reportsOnly: true}).leavesPaneAlone() {
		t.Fatal("only a task restored for its reports leaves its pane alone")
	}
}

// GitHub reports Ready on the first read of an observe resume and Draft on the
// next one. The loop would observe that Draft with the Ready task restored,
// skip the Draft recovery and wait with no Draft task until the timeout.
func TestLoopJobStopsWhenResumedReadyPRReturnsToDraft(t *testing.T) {
	head := strings.Repeat("a", 40)
	bin := t.TempDir()
	const gh = `#!/bin/sh
case "$*" in
  *'--json number,url,headRefName'*) printf '%s' '{"number":42,"url":"https://github.com/owner/repo/pull/42","headRefName":"fix"}';;
  *'--json number,state,isDraft,labels'*)
    draft=true
    if [ -e "$TMUXAI_TEST_READY_ONCE" ]; then
      rm "$TMUXAI_TEST_READY_ONCE"
      draft=false
    fi
    printf '{"number":42,"state":"OPEN","isDraft":%s,"labels":[],"headRefOid":"%s","url":"https://github.com/owner/repo/pull/42"}' "$draft" "$TMUXAI_TEST_HEAD";;
  *) exit 42;;
esac
`
	const tmuxShim = `#!/bin/sh
case "$*" in
  'display-message -p -t '*' #{pane_id}') printf '%s\n' "$4";;
  'display-message -p -t '*'#{socket_path}'*) printf '/tmp/tmux/socket\t100\t401\n';;
  'display-message -p -t '*) printf '0|0||python3\n';;
  'capture-pane '*) printf 'launcher is running without an agent\n';;
  *) exit 1;;
esac
`
	for name, script := range map[string]string{"gh": gh, "tmux": tmuxShim} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMUXAI_TEST_HEAD", head)
	readyOnce := filepath.Join(bin, "ready-once")
	t.Setenv("TMUXAI_TEST_READY_ONCE", readyOnce)
	if err := os.WriteFile(readyOnce, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	task, err := newGenericPRTask(42, prReady, "https://github.com/owner/repo/pull/42")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(task.dir, "received"), 0o700); err != nil {
		t.Fatal(err)
	}
	progress := &loopProgress{Item: 42, PR: 42, Ready: &loopReadyTask{PR: 42, Dir: task.dir, Pane: "%7", Identity: "/tmp/tmux/socket\t100\t401"}}
	options := testPRLoopOptions()
	options.DraftPane, options.ReadyPane = "%6", "%7"
	options.GenericPrompts, options.Observe, options.jobObserving = true, true, true
	options.StablePolls, options.PollInterval, options.PhaseTimeout = 1, 10*time.Millisecond, 3*time.Second
	options.jobProgress, options.saveJobProgress = progress, func() error { return nil }
	var out bytes.Buffer
	err = runPRBatch(context.Background(), options, []int{42}, nil, &out)
	if err == nil || !strings.Contains(err.Error(), "returned to Draft while its Ready task was being resumed") || !strings.Contains(err.Error(), "--retry") {
		t.Fatalf("run = %v\n%s", err, &out)
	}
	// The reports stay available for the user and for the retry.
	if _, statErr := os.Stat(task.dir); statErr != nil || progress.Ready == nil {
		t.Fatalf("the Ready task was dropped: %v, %+v", statErr, progress.Ready)
	}
}

// The retained Ready agent reported a blocker and the Draft pane was closed.
// Reading the reports needs no Draft pane, so the job must report the blocker
// and not the missing pane.
func TestLoopWorkerReadsReadyReportsWithoutDraftPane(t *testing.T) {
	head := strings.Repeat("a", 40)
	bin := t.TempDir()
	const gh = `#!/bin/sh
case "$*" in
  *'--json number,url,headRefName'*) printf '%s' '{"number":42,"url":"https://github.com/owner/repo/pull/42","headRefName":"fix"}';;
  *'--json number,state,isDraft,labels'*) printf '{"number":42,"state":"OPEN","isDraft":false,"labels":[],"headRefOid":"%s","url":"https://github.com/owner/repo/pull/42"}' "$TMUXAI_TEST_HEAD";;
  'api --hostname github.com graphql '*) printf '{"data":{"resource":{"number":42,"state":"OPEN","isDraft":false,"isInMergeQueue":false,"headRefOid":"%s","labels":{"nodes":[]}}}}' "$TMUXAI_TEST_HEAD";;
  *) exit 42;;
esac
`
	const tmuxShim = `#!/bin/sh
case "$*" in
  *'-t %6'*) echo "can't find pane: %6" >&2; exit 1;;
  'display-message -p -t '*' #{pane_id}') printf '%s\n' "$4";;
  'display-message -p -t '*'#{socket_path}'*) printf '/tmp/tmux/socket\t100\t401\n';;
  'display-message -p -t '*) printf '0|0||claude\n';;
  'display-message -p '*) printf '/tmp/tmux/socket\t100\n';;
  'capture-pane '*) printf 'working\n';;
  *) exit 1;;
esac
`
	for name, script := range map[string]string{"gh": gh, "tmux": tmuxShim} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMUXAI_TEST_HEAD", head)
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	previousModel, previousHost := model, ollamaHost
	t.Cleanup(func() { model, ollamaHost = previousModel, previousHost })
	const id = "0000000000000001"
	dir := t.TempDir()
	options := testPRLoopOptions()
	options.Repo, options.GenericPrompts, options.StablePolls = "owner/repo", true, 1
	options.DraftPane, options.ReadyPane = "%6", "%7"
	options.PollInterval, options.PhaseTimeout = 10*time.Millisecond, 3*time.Second
	job := loopJob{ID: id, State: jobRunning, Resume: "observe", Spec: loopJobSpec{Kind: "pr-loop", Dir: dir, Numbers: []int{42},
		Options: options, DraftIdentity: "/tmp/tmux/socket\t100\t400", ReadyIdentity: "/tmp/tmux/socket\t100\t401"}}
	if err := saveLoopJSON(loopJobPath(dir, id, ".job.json"), job); err != nil {
		t.Fatal(err)
	}
	task, err := newGenericPRTask(42, prReady, "https://github.com/owner/repo/pull/42")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(task.dir, "received"), 0o700); err != nil {
		t.Fatal(err)
	}
	report := `{"pr":42,"head_sha":"` + head + `","reason":"required check failed"}`
	if err := os.WriteFile(filepath.Join(task.dir, "blocker.json"), []byte(report), 0o600); err != nil {
		t.Fatal(err)
	}
	progress := loopProgress{Item: 42, PR: 42, Phase: "ready",
		Ready: &loopReadyTask{PR: 42, Dir: task.dir, Pane: "%7", Identity: "/tmp/tmux/socket\t100\t401"}}
	if err := saveLoopJSON(loopJobPath(dir, id, ".progress.json"), progress); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err = runLoopWorker(context.Background(), &out, dir, id)
	if err == nil || !strings.Contains(err.Error(), "reported a blocker") || !strings.Contains(err.Error(), "required check failed") || strings.Contains(err.Error(), "%6") {
		t.Fatalf("worker = %v\n%s", err, &out)
	}
}

// The job observed the PR in Ready through its restored task. The PR then
// returns to Draft after the Ready pane was closed. Handing the PR back needs
// the Draft pane only.
func TestLoopWorkerHandsBackToDraftWithoutReadyPane(t *testing.T) {
	head := strings.Repeat("a", 40)
	bin := t.TempDir()
	const gh = `#!/bin/sh
draft=true
count=$(cat "$TMUXAI_TEST_COUNT" 2>/dev/null || echo 0)
case "$*" in
  *'--json number,url,headRefName'*) printf '%s' '{"number":42,"url":"https://github.com/owner/repo/pull/42","headRefName":"fix"}';;
  *'--json number,state,isDraft,labels'*)
    echo $((count + 1)) > "$TMUXAI_TEST_COUNT"
    if [ "$count" -lt 6 ]; then draft=false; else : > "$TMUXAI_TEST_CLOSED"; fi
    printf '{"number":42,"state":"OPEN","isDraft":%s,"labels":[],"headRefOid":"%s","url":"https://github.com/owner/repo/pull/42"}' "$draft" "$TMUXAI_TEST_HEAD";;
  *) exit 42;;
esac
`
	const tmuxShim = `#!/bin/sh
printf '%s\n' "$*" >> "$TMUXAI_TEST_TMUX_LOG"
case "$*" in
  *'-t %7'*) if [ -e "$TMUXAI_TEST_CLOSED" ]; then echo "can't find pane: %7" >&2; exit 1; fi;;
esac
case "$*" in
  'display-message -p -t '*' #{pane_id}') printf '%s\n' "$4";;
  'display-message -p -t %6 '*'#{socket_path}'*) printf '/tmp/tmux/socket\t100\t400\n';;
  'display-message -p -t %7 '*'#{socket_path}'*) printf '/tmp/tmux/socket\t100\t401\n';;
  'display-message -p -t '*) printf '0|0||claude\n';;
  'display-message -p '*) printf '/tmp/tmux/socket\t100\n';;
  'capture-pane '*) printf 'working\n';;
  *) exit 1;;
esac
`
	for name, script := range map[string]string{"gh": gh, "tmux": tmuxShim} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMUXAI_TEST_HEAD", head)
	t.Setenv("TMUXAI_TEST_COUNT", filepath.Join(bin, "count"))
	t.Setenv("TMUXAI_TEST_CLOSED", filepath.Join(bin, "closed"))
	log := filepath.Join(bin, "tmux.log")
	t.Setenv("TMUXAI_TEST_TMUX_LOG", log)
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	previousModel, previousHost := model, ollamaHost
	t.Cleanup(func() { model, ollamaHost = previousModel, previousHost })
	const id = "0000000000000001"
	dir := t.TempDir()
	options := testPRLoopOptions()
	options.Repo, options.GenericPrompts, options.StablePolls = "owner/repo", true, 1
	options.DraftPane, options.ReadyPane = "%6", "%7"
	options.PollInterval, options.PhaseTimeout = 10*time.Millisecond, 3*time.Second
	job := loopJob{ID: id, State: jobRunning, Resume: "observe", Spec: loopJobSpec{Kind: "pr-loop", Dir: dir, Numbers: []int{42},
		Options: options, DraftIdentity: "/tmp/tmux/socket\t100\t400", ReadyIdentity: "/tmp/tmux/socket\t100\t401"}}
	if err := saveLoopJSON(loopJobPath(dir, id, ".job.json"), job); err != nil {
		t.Fatal(err)
	}
	task, err := newGenericPRTask(42, prReady, "https://github.com/owner/repo/pull/42")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(task.dir, "received"), 0o700); err != nil {
		t.Fatal(err)
	}
	progress := loopProgress{Item: 42, PR: 42, Phase: "ready",
		Ready: &loopReadyTask{PR: 42, Dir: task.dir, Pane: "%7", Identity: "/tmp/tmux/socket\t100\t401"}}
	if err := saveLoopJSON(loopJobPath(dir, id, ".progress.json"), progress); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err = runLoopWorker(context.Background(), &out, dir, id)
	calls, _ := os.ReadFile(log)
	// The shim accepts no input, so the delivery itself fails; it must have
	// been attempted on the Draft pane, and nothing may ask for the Ready pane.
	if !strings.Contains(out.String(), "draft -> %6") || err == nil || strings.Contains(err.Error(), "%7") {
		t.Fatalf("worker = %v\n%s\ntmux calls:\n%s", err, &out, calls)
	}
}
