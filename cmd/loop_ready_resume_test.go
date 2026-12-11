package cmd

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/llmore/tmux-ai/internal/tmux"
)

// stubLoopForeground replaces the ps lookup of a pane's foreground process.
func stubLoopForeground(t *testing.T, process *string) {
	t.Helper()
	previous := loopForegroundProcess
	loopForegroundProcess = func(context.Context, tmux.Executor, string, string) (string, error) { return *process, nil }
	t.Cleanup(func() { loopForegroundProcess = previous })
}

func TestLoopJobResumesRetainedReadyTask(t *testing.T) {
	const identityQuery = "display-message -p -t %7 " + loopPaneIdentity
	const stateQuery = "display-message -p -t %7 " + paneStateFormat
	foreground := "500 100 image agent"
	stubLoopForeground(t, &foreground)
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
		foreground = "500 100 image agent"
		task, err := newGenericPRTask(42, prReady, prURL)
		if err != nil {
			t.Fatal(err)
		}
		if err := recordLoopReadyTask(ctx, ex, options, task, "%7", nil); err != nil {
			t.Fatal(err)
		}
		// A restarted worker reads the record back from the progress file.
		saved := new(loopProgress)
		if err := readLoopJSON(path, saved); err != nil {
			t.Fatal(err)
		}
		if saved.Ready == nil || saved.Ready.Dir != task.dir || saved.Ready.Pane != "%7" || saved.Ready.Identity != identity || saved.Ready.Foreground != foreground {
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
		resumed, err := resumeLoopReadyTask(ctx, ex, options, 42, prReady, gate, nil, &out)
		if err != nil {
			t.Fatal(err)
		}
		if resumed == nil || resumed.dir != task.dir || resumed.pane != "%7" || resumed.phase != prReady || resumed.number != 42 || resumed.url != prURL {
			t.Fatalf("resumed task = %+v", resumed)
		}
		if !strings.Contains(out.String(), "resumed Ready task from pane %7") {
			t.Fatalf("output = %q", out.String())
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
	t.Run("adopts the managed session and checkout", func(t *testing.T) {
		options, saved, ex, task, gate := seed(t)
		receive(t, task)
		checkout := t.TempDir()
		saved.Ready.Session, saved.Ready.Checkout, saved.Ready.CheckoutSequence = "$3", checkout, 2
		managed := &managedPRAgents{executor: ex, out: &bytes.Buffer{}}
		if _, err := resumeLoopReadyTask(ctx, ex, options, 42, prReady, gate, managed, &bytes.Buffer{}); err != nil {
			t.Fatal(err)
		}
		if managed.session != "$3" || managed.activePane != "%7" || managed.panes[prReady] != "%7" ||
			managed.checkout != checkout || managed.checkedOutPR != 42 || managed.checkoutSequence != 2 {
			t.Fatalf("managed state = %+v", managed)
		}
	})
	t.Run("refuses a task it can no longer follow", func(t *testing.T) {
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
			}, "no longer runs the recorded agent"},
			// The launch shell keeps the pane identity after its agent exits.
			"agent exited to its shell": {func(t *testing.T, ex *tmux.FakeExecutor, task *genericPRTask) {
				receive(t, task)
				ex.ExecResult[stateQuery] = "0|0||bash"
			}, "must have a live foreground agent"},
			"another agent started in the same shell": {func(t *testing.T, _ *tmux.FakeExecutor, task *genericPRTask) {
				receive(t, task)
				foreground = "731 200 image agent"
			}, "not the recorded agent"},
		} {
			t.Run(name, func(t *testing.T) {
				options, _, ex, task, gate := seed(t)
				tc.arrange(t, ex, task)
				resumed, err := resumeLoopReadyTask(ctx, ex, options, 42, prReady, gate, nil, &bytes.Buffer{})
				if resumed != nil || err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "--retry") {
					t.Fatalf("resume = %+v, %v; want error containing %q and the retry command", resumed, err, tc.want)
				}
			})
		}
	})
	t.Run("a merged PR does not adopt a pane whose agent exited", func(t *testing.T) {
		options, saved, ex, task, gate := seed(t)
		saved.Ready.Session, saved.Ready.Checkout = "$3", t.TempDir()
		ex.ExecResult[stateQuery] = "0|0||bash"
		managed := &managedPRAgents{executor: ex}
		resumed, err := resumeLoopReadyTask(ctx, ex, options, 42, prMerged, gate, managed, &bytes.Buffer{})
		if err != nil || resumed == nil || resumed.dir != task.dir || resumed.pane != "" || managed.activePane != "" || managed.panes != nil {
			t.Fatalf("resume = %+v, %v, managed %+v; want the reports without the pane", resumed, err, managed)
		}
	})
	t.Run("a merged PR still checks the reports after the agent left", func(t *testing.T) {
		options, _, ex, task, gate := seed(t)
		ex.ExecResult[identityQuery] = "/tmp/tmux/socket\t100\t999\n"
		resumed, err := resumeLoopReadyTask(ctx, ex, options, 42, prMerged, gate, &managedPRAgents{executor: ex}, &bytes.Buffer{})
		if err != nil || resumed == nil || resumed.dir != task.dir || resumed.pane != "" {
			t.Fatalf("resume = %+v, %v; want the task without its pane", resumed, err)
		}
		if err := os.RemoveAll(task.dir); err != nil {
			t.Fatal(err)
		}
		if _, err := resumeLoopReadyTask(ctx, ex, options, 42, prMerged, gate, nil, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "cannot be checked") {
			t.Fatalf("merge accepted without the saved Ready reports: %v", err)
		}
	})
	t.Run("reports when the job delivered no Ready task", func(t *testing.T) {
		options, saved, ex, _, gate := seed(t)
		for name, record := range map[string]*loopReadyTask{"none": nil, "another PR": {PR: 41, Dir: saved.Ready.Dir, Pane: "%7", Identity: identity}} {
			saved.Ready = record
			var out bytes.Buffer
			resumed, err := resumeLoopReadyTask(ctx, ex, options, 42, prReady, gate, nil, &out)
			if resumed != nil || err != nil || !strings.Contains(out.String(), "recorded no Ready task") {
				t.Fatalf("%s: resume = %+v, %v, output %q", name, resumed, err, out.String())
			}
		}
	})
	t.Run("a Draft task replaces the record", func(t *testing.T) {
		options, saved, ex, _, _ := seed(t)
		if err := recordLoopReadyTask(ctx, ex, options, &genericPRTask{number: 42, phase: prDraft}, "%8", nil); err != nil {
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
	run := func(t *testing.T, state, resume string, keepTask bool) (string, string, error) {
		t.Helper()
		t.Setenv("TMUXAI_TEST_STATE", state)
		t.Setenv("TMPDIR", t.TempDir())
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		dir := t.TempDir()
		options := testPRLoopOptions()
		options.Repo = "owner/repo"
		options.GenericPrompts, options.StablePolls = true, 1
		options.DraftPane, options.ReadyPane = "%6", "%7"
		job := loopJob{ID: id, State: jobRunning, Resume: resume, Spec: loopJobSpec{Kind: "pr-loop", Dir: dir, Numbers: []int{42},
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
		if !keepTask {
			if err := os.RemoveAll(task.dir); err != nil {
				t.Fatal(err)
			}
		}
		progress := loopProgress{Item: 42, PR: 42, Phase: "ready",
			Ready: &loopReadyTask{PR: 42, Dir: task.dir, Pane: "%7", Identity: "/tmp/tmux/socket\t100\t401", Foreground: "500 100 image agent"}}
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
		if !strings.Contains(out, "kept Ready task directory") {
			t.Fatalf("output = %q", out)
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

// A launcher can lead the foreground process group and keep running while the
// agent it started exits or execs another program. Both must count as losing
// the agent, while a helper that exits must not.
func TestLoopGroupProcessesTellAgentFromHelper(t *testing.T) {
	if _, err := os.Stat("/proc/self/auxv"); err != nil {
		t.Skip("needs Linux procfs")
	}
	for name, agent := range map[string]string{
		"the agent execs a replacement": `read line < "$0"; exec sleep 30`,
		"the agent exits":               `read line < "$0"`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			agentFifo, helperFifo, terminal := filepath.Join(dir, "agent"), filepath.Join(dir, "helper"), filepath.Join(dir, "terminal")
			for _, fifo := range []string{agentFifo, helperFifo} {
				if err := syscall.Mkfifo(fifo, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			// This file stands for the pane's terminal: the launcher and the
			// agent read it as standard input, the helper does not.
			input, err := os.Create(terminal)
			if err != nil {
				t.Fatal(err)
			}
			defer input.Close()
			launcher := exec.Command("sh", "-c", `sh -c 'read line < "$0"' "$1" < /dev/null &
sh -c "$3" "$0" < "$2" &
wait
sleep 30 < /dev/null`, agentFifo, helperFifo, terminal, agent)
			launcher.Stdin = input
			launcher.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			if err := launcher.Start(); err != nil {
				t.Fatal(err)
			}
			group := launcher.Process.Pid
			t.Cleanup(func() { _ = syscall.Kill(-group, syscall.SIGKILL); _ = launcher.Wait() })
			// Wait until the group has the wanted size and stays the same for a
			// while: a forked child changes its image when it execs its program.
			settle := func(what string, processes int) string {
				t.Helper()
				deadline := time.Now().Add(10 * time.Second)
				last, stable := "", 0
				for {
					current, err := loopGroupProcesses(group, terminal)
					if err == nil && strings.Count(current, "\n") == processes-1 && current == last {
						if stable++; stable >= 10 {
							return current
						}
					} else {
						last, stable = current, 0
					}
					if time.Now().After(deadline) {
						t.Fatalf("%s: %q, %v", what, current, err)
					}
					time.Sleep(20 * time.Millisecond)
				}
			}
			tell := func(fifo string) {
				t.Helper()
				trigger, err := os.OpenFile(fifo, os.O_WRONLY, 0)
				if err != nil {
					t.Fatal(err)
				}
				defer trigger.Close()
				if _, err := trigger.WriteString("\n"); err != nil {
					t.Fatal(err)
				}
			}
			dispatched := settle("launcher, agent and helper did not start", 3)
			_, leader, err := loopProcessIdentity(group)
			if err != nil || !strings.HasPrefix(dispatched, leader+" "+loopProcessAgent+"\n") {
				t.Fatalf("the leader %q must come first as part of the agent: %q, %v", leader, dispatched, err)
			}
			if strings.Count(dispatched, " "+loopProcessAgent) != 2 || strings.Count(dispatched, " "+loopProcessHelper) != 1 {
				t.Fatalf("want the launcher and its agent as the agent and one helper: %q", dispatched)
			}
			if !loopForegroundRetained(dispatched, dispatched) || !loopForegroundRetained(dispatched, dispatched+"\n999999 1 image helper") {
				t.Fatal("an unchanged agent, or one with a new helper, looked replaced")
			}

			tell(helperFifo)
			helperGone := settle("the helper did not exit", 2)
			if !loopForegroundRetained(dispatched, helperGone) {
				t.Fatalf("the agent looked replaced after a helper exited: %q -> %q", dispatched, helperGone)
			}

			tell(agentFifo)
			// Either the agent runs another program, or the launcher runs on
			// without it and has started something else.
			agentGone := settle("the agent did not leave", 2)
			if agentGone == helperGone || !strings.HasPrefix(agentGone, leader+" ") {
				t.Fatalf("expected the same launcher without its agent: %q -> %q", helperGone, agentGone)
			}
			if loopForegroundRetained(dispatched, agentGone) {
				t.Fatalf("the launcher alone passed for the recorded agent: %q -> %q", dispatched, agentGone)
			}

			_, withoutLeader, _ := strings.Cut(dispatched, "\n")
			if loopForegroundRetained(dispatched, withoutLeader) || loopForegroundRetained("", dispatched) {
				t.Fatal("a missing launcher or a task without a recorded agent was accepted")
			}
		})
	}
}
