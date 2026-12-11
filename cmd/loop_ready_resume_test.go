package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/llmore/tmux-ai/internal/tmux"
)

func TestLoopJobResumesRetainedReadyTask(t *testing.T) {
	const identityQuery = "display-message -p -t %7 " + loopPaneIdentity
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
