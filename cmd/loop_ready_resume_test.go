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
		resumed, err := resumeLoopReadyTask(ctx, ex, options, 42, gate, nil, &out)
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
		if _, err := resumeLoopReadyTask(ctx, ex, options, 42, gate, managed, &bytes.Buffer{}); err != nil {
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
				resumed, err := resumeLoopReadyTask(ctx, ex, options, 42, gate, nil, &bytes.Buffer{})
				if resumed != nil || err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "--retry") {
					t.Fatalf("resume = %+v, %v; want error containing %q and the retry command", resumed, err, tc.want)
				}
			})
		}
	})
	t.Run("reports when the job delivered no Ready task", func(t *testing.T) {
		options, saved, ex, _, gate := seed(t)
		for name, record := range map[string]*loopReadyTask{"none": nil, "another PR": {PR: 41, Dir: saved.Ready.Dir, Pane: "%7", Identity: identity}} {
			saved.Ready = record
			var out bytes.Buffer
			resumed, err := resumeLoopReadyTask(ctx, ex, options, 42, gate, nil, &out)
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
