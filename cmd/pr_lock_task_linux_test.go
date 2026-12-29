package cmd

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/llmore/tmux-ai/internal/tmux"
)

func TestPaneFlockRelatedTask(t *testing.T) {
	for _, phase := range []prPhase{issueImplementation, prDraft} {
		t.Run(string(phase), func(t *testing.T) {
			dir := taskTestState(t)
			checkout := filepath.Join(t.TempDir(), "hufu2")
			if err := os.Mkdir(checkout, 0700); err != nil {
				t.Fatal(err)
			}
			t.Chdir(checkout)
			a, err := newLoopAdmission(dir, issueLoopRepository{ID: "R", host: "github.com", path: "kjelly/hufu"}, 2, "")
			if err != nil {
				t.Fatal(err)
			}
			if err := a.create([]string{"issue#319"}, nil); err != nil {
				t.Fatal(err)
			}
			defer a.release()
			a.record.Started = time.Now().Add(-time.Minute)
			history := a.startHistory("run", 319, true)
			// A separate runner owns the lease for the duration of the replay.
			a.lock.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			runner := exec.CommandContext(ctx, "python3", "-c", `import fcntl,sys
f=open(sys.argv[1])
fcntl.flock(f,fcntl.LOCK_EX)
print("L",flush=True)
sys.stdin.read()`, a.lock.Name())
			in, err := runner.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			ready, err := runner.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := runner.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if runner.ProcessState == nil {
					in.Close()
					runner.Wait()
				}
			}()
			if _, err := io.ReadFull(ready, make([]byte, 1)); err != nil {
				t.Fatal(err)
			}
			const identity = "/private/socket\t123\t200"
			a.record.PID = runner.Process.Pid
			a.record.Dispatched = true
			a.record.Panes = []admissionPane{{"%613", identity}}
			save := func() {
				t.Helper()
				if err := a.save(); err != nil {
					t.Fatal(err)
				}
			}
			save()
			ex := tmux.NewFakeExecutor()
			ex.ExecResult["display-message -p -t %1 "+paneStateFormat] = "0|0||claude\t1\t995\t0\t0\t120\t40\t0\t100"
			ex.Captures["%1"] = "still"
			const query = "-S /private/socket display-message -p -t %613 " + loopPaneIdentity + "\t#{pane_dead}\t#{pane_current_command}"
			ex.ExecResult[query] = identity + "\t0\tclaude"
			proc := fstest.MapFS{
				"uptime":                {Data: []byte("10.00 20.00\n")},
				"locks":                 {Data: []byte(flockPair)},
				"100/task/100/children": {Data: []byte("2907016")},
				"200/task/200/children": {Data: []byte("2849894 201")},
				"2849894/fdinfo/3":      {Data: []byte("lock:\t1: FLOCK ADVISORY WRITE 2849894 00:2e:24115336 0 EOF\n")},
			}
			fakeLockProcess(proc, 100, 1, "claude", 1, 0)
			fakeLockProcess(proc, 2907016, 100, "private", 2, 0)
			fakeLockProcess(proc, 200, 1, "claude", 3, 0)
			fakeLockProcess(proc, 2849894, 200, "private", 995, 0)
			fakeLockProcess(proc, 201, 200, "private.test", 5, 0)
			var out strings.Builder
			w := prPaneWatch{number: 430, executor: ex, out: &out, proc: proc, quiet: true, alertInput: phase == issueImplementation, diagnoseAfter: time.Second}
			poll := func(sec int64, want string) {
				t.Helper()
				out.Reset()
				if err := w.poll(ctx, phase, "%1", time.Unix(sec, 0)); err != nil {
					t.Fatal(err)
				}
				got := out.String()
				if !strings.Contains(got, want) || want == "" && got != "" || strings.Contains(got, "private") || strings.Contains(got, "unknown") && strings.Contains(got, "CPU activity") || sec == 1 && strings.Contains(got, "PR #429") || sec == 5 && strings.Contains(got, "CPU activity") {
					t.Fatalf("at %d want %q got %q", sec, want, got)
				}
			}
			poll(0, "")
			poll(1, "kjelly/hufu Issue #319, hufu2, pane %613")
			a.record.Claims = append(a.record.Claims, "pr#429")
			save()
			history.link(429)
			poll(2, "kjelly/hufu PR #429 (Issue #319), hufu2, pane %613")
			fakeLockProcess(proc, 201, 200, "private.test", 5, 1)
			poll(3, "CPU activity observed at 00:00:03 UTC")
			poll(4, "")
			delete(proc, "201/stat")
			poll(5, "kjelly/hufu PR #429")
			ex.ExecResult[query] = "/private/socket\t456\t200\t0\tclaude"
			poll(6, "Related task: unknown")
			poll(7, "")
			ex.ExecResult[query] = identity + "\t0\tclaude"
			poll(8, "kjelly/hufu PR #429")
			fd := proc["2849894/fdinfo/3"]
			delete(proc, "2849894/fdinfo/3")
			poll(9, "Related task: unknown")
			proc["2849894/fdinfo/3"] = fd
			poll(10, "kjelly/hufu PR #429")
			w.executor = slowLockTmux{ex}
			poll(11, "Related task: unknown")
			w.executor = ex
			poll(12, "kjelly/hufu PR #429")
			fakeLockProcess(proc, 200, 1, "claude", 9999, 0)
			poll(13, "Related task: unknown")
			fakeLockProcess(proc, 200, 1, "claude", 3, 0)
			poll(14, "kjelly/hufu PR #429")

			// A server job with the same checkout basename and PR number must
			// not win by name. Even a second live claim on this pane is ambiguous.
			other := filepath.Join(t.TempDir(), "hufu2")
			if err := os.Mkdir(other, 0700); err != nil {
				t.Fatal(err)
			}
			job := loopJob{ID: newAdmissionToken(), State: jobRunning, Spec: loopJobSpec{Kind: "pr-loop", Dir: other, Numbers: []int{429}, Options: prLoopOptions{Repo: "other/hufu"}}}
			b, err := newLoopAdmission(dir, issueLoopRepository{ID: "S", host: "github.com", path: "other/hufu"}, 2, job.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err := b.create([]string{"pr#429"}, nil); err != nil {
				t.Fatal(err)
			}
			defer b.release()
			b.record.Started = a.record.Started
			b.record.Dispatched = true
			b.record.Panes = []admissionPane{{"%613", "/second/socket\t123\t300"}}
			if err := b.save(); err != nil {
				t.Fatal(err)
			}
			poll(15, "")
			b.record.Panes = a.record.Panes
			if err := b.save(); err != nil {
				t.Fatal(err)
			}
			poll(16, "Related task: unknown")
			b.release()
			poll(17, "kjelly/hufu PR #429")
			in.Close()
			if err := runner.Wait(); err != nil {
				t.Fatal(err)
			}
			poll(18, "Related task: unknown")
			a.release()
			if err := b.create([]string{"pr#429"}, nil); err != nil {
				t.Fatal(err)
			}
			b.record.Started = time.Now().Add(-time.Minute)
			b.record.Dispatched = true
			b.record.Panes = []admissionPane{{"%613", identity}}
			if err := b.save(); err != nil {
				t.Fatal(err)
			}
			if err := saveLoopJSON(loopJobPath(dir, job.ID, ".job.json"), job); err != nil {
				t.Fatal(err)
			}
			progress := loopProgress{Item: 429, Pane: "%613", Identity: identity, Phase: string(prDraft)}
			if err := saveLoopJSON(loopJobPath(dir, job.ID, ".progress.json"), progress); err != nil {
				t.Fatal(err)
			}
			poll(19, "other/hufu PR #429, hufu2, pane %613")
			progress.Item = 430
			if err := saveLoopJSON(loopJobPath(dir, job.ID, ".progress.json"), progress); err != nil {
				t.Fatal(err)
			}
			poll(20, "Related task: unknown")
			proc["locks"].Data = nil
			poll(21, "FLOCK wait ended")
		})
	}
}

type slowLockTmux struct{ tmux.Executor }

func (s slowLockTmux) ExecContext(ctx context.Context, args ...string) (string, error) {
	if args[0] == "-S" {
		<-ctx.Done()
		return "", ctx.Err()
	}
	return s.Executor.ExecContext(ctx, args...)
}
