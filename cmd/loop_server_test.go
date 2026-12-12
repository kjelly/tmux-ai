package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/llmore/tmux-ai/internal/tmux"
)

func TestLoopServerHoldsQueueAfterInterruptedDispatch(t *testing.T) {
	dir := t.TempDir()
	s := &loopServer{dir: dir, wake: make(chan struct{}, 1)}
	submit := func() string {
		t.Helper()
		r, err := s.request(loopRequest{Action: "submit", Spec: &loopJobSpec{Kind: "pr-loop", Dir: dir, Numbers: []int{10, 11}}})
		if err != nil {
			t.Fatal(err)
		}
		return r.ID
	}
	first, second := submit(), submit()
	take := func(want string) {
		t.Helper()
		job, _, cancel, err := s.take(context.Background())
		if cancel != nil {
			t.Cleanup(cancel)
		}
		if err != nil || job.ID != want {
			t.Fatalf("take = %q, %v; want %q", job.ID, err, want)
		}
	}
	take(first)
	if err := saveLoopJSON(loopJobPath(dir, first, ".progress.json"), loopProgress{Index: 1, Item: 11}); err != nil {
		t.Fatal(err)
	}

	// Load the saved Running record as a fresh server would after a crash.
	s = &loopServer{dir: dir, wake: make(chan struct{}, 1)}
	if err := s.load(); err != nil {
		t.Fatal(err)
	}
	take("")
	r, err := s.request(loopRequest{Action: "list"})
	if err != nil || len(r.Jobs) != 2 || r.Jobs[0].State != jobInterrupted || r.Jobs[0].Progress.Item != 11 {
		t.Fatalf("list after restart = %+v, %v", r, err)
	}
	if _, err := s.request(loopRequest{Action: "resume", ID: first}); err == nil {
		t.Fatal("resumed without inspecting retained work")
	}
	if _, err := s.request(loopRequest{Action: "resume", ID: first, Confirm: true, Retry: true}); err != nil {
		t.Fatal(err)
	}
	take(first)
	if _, err := s.request(loopRequest{Action: "stop", ID: first}); err != nil {
		t.Fatal(err)
	}
	if err := s.finish(first, false, context.Canceled); err != nil {
		t.Fatal(err)
	}
	take("")
	if _, err := s.request(loopRequest{Action: "release", ID: first, Confirm: true}); err != nil {
		t.Fatal(err)
	}
	take(second)
}

func TestForegroundLoopRejectsHeldJob(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir, err := loopStateDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := prepareLoopDir(dir); err != nil {
		t.Fatal(err)
	}
	id := "0000000000000001"
	path := loopJobPath(dir, id, ".job.json")
	if err := saveLoopJSON(path, loopJob{ID: id, State: jobStopped, Hold: true}); err != nil {
		t.Fatal(err)
	}
	if lock, err := lockForegroundLoop(); err == nil {
		lock.Close()
		t.Fatal("foreground runner acquired the lock while a job held the queue")
	}
	if err := saveLoopJSON(path, loopJob{ID: id, State: jobStopped}); err != nil {
		t.Fatal(err)
	}
	lock, err := lockForegroundLoop()
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	second, err := lockForegroundLoop()
	if err != nil {
		t.Fatalf("another foreground loop should be allowed: %v", err)
	}
	defer second.Close()
	if other, err := lockLoopFile(filepath.Join(dir, "runner.lock"), syscall.LOCK_EX); err == nil {
		other.Close()
		t.Fatal("another runner acquired the foreground runner's lock")
	}
}

func TestLoopServerRestartDoesNotHoldInterruptedDryRun(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir, err := loopStateDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := prepareLoopDir(dir); err != nil {
		t.Fatal(err)
	}
	s := &loopServer{dir: dir, wake: make(chan struct{}, 1)}
	submit := func(dryRun bool) string {
		t.Helper()
		r, err := s.request(loopRequest{Action: "submit", Spec: &loopJobSpec{Kind: "pr-loop", Dir: dir, Numbers: []int{10},
			Options: prLoopOptions{DryRun: dryRun}}})
		if err != nil {
			t.Fatal(err)
		}
		return r.ID
	}
	preview, queued := submit(true), submit(false)
	job, _, cancel, err := s.take(context.Background())
	if cancel != nil {
		defer cancel()
	}
	if err != nil || job.ID != preview {
		t.Fatalf("take = %q, %v; want %q", job.ID, err, preview)
	}
	if err := saveLoopJSON(loopJobPath(dir, preview, ".progress.json"), loopProgress{Item: 10}); err != nil {
		t.Fatal(err)
	}

	// The server is killed while the preview runs and a new one loads its record.
	s = &loopServer{dir: dir, wake: make(chan struct{}, 1)}
	if err := s.load(); err != nil {
		t.Fatal(err)
	}
	if got := s.jobs[0]; got.ID != preview || got.State != jobInterrupted || got.Hold {
		t.Fatalf("interrupted preview = %+v; want interrupted without holding the queue", got)
	}
	lock, err := lockForegroundLoop()
	if err != nil {
		t.Fatalf("interrupted preview blocks foreground loops: %v", err)
	}
	lock.Close()
	job, _, cancel, err = s.take(context.Background())
	if cancel != nil {
		defer cancel()
	}
	if err != nil || job.ID != queued {
		t.Fatalf("take after restart = %q, %v; want queued job %q", job.ID, err, queued)
	}
	if _, err := s.request(loopRequest{Action: "resume", ID: preview, Confirm: true, Retry: true}); err != nil {
		t.Fatal(err)
	}
	if got := s.jobs[0]; got.State != jobQueued {
		t.Fatalf("resumed preview = %+v; want a queued job", got)
	}
}

// A server that is killed leaves its job record Running until the next start.
func TestForegroundLoopCountsStaleRunningRecords(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir, err := loopStateDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := prepareLoopDir(dir); err != nil {
		t.Fatal(err)
	}
	id := "0000000000000001"
	path := loopJobPath(dir, id, ".job.json")
	allowed := func(t *testing.T, want bool, what string) {
		t.Helper()
		lock, err := lockForegroundLoop()
		if err == nil {
			lock.Close()
		}
		if (err == nil) != want {
			t.Fatalf("%s: foreground loop allowed = %v (%v), want %v", what, err == nil, err, want)
		}
	}
	for _, state := range []string{jobRunning, jobStopping} {
		if err := os.Remove(loopJobPath(dir, id, ".progress.json")); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		job := loopJob{ID: id, State: state, Spec: loopJobSpec{Options: prLoopOptions{DryRun: true}}}
		if err := saveLoopJSON(path, job); err != nil {
			t.Fatal(err)
		}
		allowed(t, true, state+" preview")
		job.Spec.Options.DryRun = false
		if err := saveLoopJSON(path, job); err != nil {
			t.Fatal(err)
		}
		// The runner was still waiting for its turn when the server died.
		allowed(t, true, state+" job without item progress and without a server")
		server, err := lockLoopFile(filepath.Join(dir, "server.lock"), syscall.LOCK_EX)
		if err != nil {
			t.Fatal(err)
		}
		allowed(t, false, state+" job of a running server")
		server.Close()
		if err := saveLoopJSON(loopJobPath(dir, id, ".progress.json"), loopProgress{Item: 10}); err != nil {
			t.Fatal(err)
		}
		allowed(t, false, state+" job that saved item progress")
	}
}

// The worker was waiting for a foreground loop to release the runner lock when
// the server died. It dispatched nothing, so the restart must not hold the queue.
func TestLoopServerRestartDoesNotHoldJobWithoutItemProgress(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir, err := loopStateDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := prepareLoopDir(dir); err != nil {
		t.Fatal(err)
	}
	foreground, err := lockForegroundLoop()
	if err != nil {
		t.Fatal(err)
	}
	defer foreground.Close()
	s := &loopServer{dir: dir, wake: make(chan struct{}, 1)}
	submit := func() string {
		t.Helper()
		r, err := s.request(loopRequest{Action: "submit", Spec: &loopJobSpec{Kind: "pr-loop", Dir: dir, Numbers: []int{10}}})
		if err != nil {
			t.Fatal(err)
		}
		return r.ID
	}
	waiting, queued := submit(), submit()
	job, _, cancel, err := s.take(context.Background())
	if cancel != nil {
		defer cancel()
	}
	if err != nil || job.ID != waiting {
		t.Fatalf("take = %q, %v; want %q", job.ID, err, waiting)
	}

	s = &loopServer{dir: dir, wake: make(chan struct{}, 1)}
	if err := s.load(); err != nil {
		t.Fatal(err)
	}
	if got := s.jobs[0]; got.ID != waiting || got.State != jobInterrupted || got.Hold {
		t.Fatalf("interrupted job = %+v; want interrupted without holding the queue", got)
	}
	if lock, err := lockForegroundLoop(); err != nil {
		t.Fatalf("a job that dispatched nothing blocks foreground loops: %v", err)
	} else {
		lock.Close()
	}
	job, _, cancel, err = s.take(context.Background())
	if cancel != nil {
		defer cancel()
	}
	if err != nil || job.ID != queued {
		t.Fatalf("take after restart = %q, %v; want queued job %q", job.ID, err, queued)
	}
	if _, err := s.request(loopRequest{Action: "resume", ID: waiting, Confirm: true, Retry: true}); err != nil {
		t.Fatalf("a job that dispatched nothing can be retried: %v", err)
	}
}

// A stopped job resumes only through a confirmed retry, which runs the saved
// item again from the GitHub state, even when the job was submitted with
// --observe. Automatic resume is #89.
func TestLoopJobResumeRequiresConfirmedRetry(t *testing.T) {
	bin := t.TempDir()
	ghLog := filepath.Join(bin, "gh.log")
	for name, script := range map[string]string{
		"gh":   "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$TMUXAI_TEST_GH_LOG\"\nexit 42\n",
		"tmux": "#!/bin/sh\nexit 1\n",
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMUXAI_TEST_GH_LOG", ghLog)
	previousModel, previousHost := model, ollamaHost
	t.Cleanup(func() { model, ollamaHost = previousModel, previousHost })
	for _, test := range []struct {
		name           string
		confirm, retry bool
		// phase is the saved phase; empty means the job was stopped while
		// queued and saved no progress.
		phase prPhase
	}{
		{"plain resume", false, false, prDraft},
		{"confirmed without retry", true, false, prDraft},
		{"confirmed retry from Draft", true, true, prDraft},
		{"confirmed retry from Ready", true, true, prReady},
		{"confirmed retry after a merge", true, true, prMerged},
		{"confirmed retry of a job stopped while queued", true, true, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			os.Remove(ghLog)
			dir := t.TempDir()
			s := &loopServer{dir: dir, wake: make(chan struct{}, 1)}
			options := testPRLoopOptions()
			options.Observe = true
			r, err := s.request(loopRequest{Action: "submit", Spec: &loopJobSpec{Kind: "pr-loop", Dir: dir, Numbers: []int{42}, Options: options}})
			if err != nil {
				t.Fatal(err)
			}
			id := r.ID
			if test.phase != "" {
				job, _, cancel, err := s.take(context.Background())
				if cancel != nil {
					defer cancel()
				}
				if err != nil || job.ID != id {
					t.Fatalf("take = %q, %v", job.ID, err)
				}
				if err := saveLoopJSON(loopJobPath(dir, id, ".progress.json"), loopProgress{Item: 42, PR: 42, Phase: string(test.phase)}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.request(loopRequest{Action: "stop", ID: id}); err != nil {
				t.Fatal(err)
			}
			if test.phase != "" {
				if err := s.finish(id, false, context.Canceled); err != nil {
					t.Fatal(err)
				}
			}
			_, err = s.request(loopRequest{Action: "resume", ID: id, Confirm: test.confirm, Retry: test.retry})
			if !test.retry {
				if err == nil || !strings.Contains(err.Error(), "jobs resume ID --confirmed --retry") || s.jobs[0].State != jobStopped {
					t.Fatalf("resume = %v, job = %+v; want the confirmed retry instruction", err, s.jobs[0])
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			// --retry allows the dispatch that the submitted --observe skips.
			if s.jobs[0].Spec.Options.Observe {
				t.Fatal("the confirmed retry kept --observe")
			}
			if job, _, cancel, err := s.take(context.Background()); err != nil || job.ID != id {
				t.Fatalf("take after resume = %q, %v", job.ID, err)
			} else {
				defer cancel()
			}
			var out bytes.Buffer
			err = runLoopWorker(context.Background(), &out, dir, id)
			calls, _ := os.ReadFile(ghLog)
			// The retry reads GitHub and skips no initial dispatch.
			if err == nil || len(calls) == 0 || strings.Contains(out.String(), "observ") {
				t.Fatalf("worker = %v, GitHub calls:\n%s\noutput:\n%s", err, calls, &out)
			}
		})
	}
}

// A background job needs the state directory and its runner lock. When the
// foreground loop cannot use them, no job can run either, so the loop runs as
// it did before background jobs existed.
func TestForegroundLoopWithoutWritableStateDir(t *testing.T) {
	for _, test := range []struct {
		name     string
		existing bool
	}{
		{"the state directory cannot be created", false},
		{"an existing state directory is read-only", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("XDG_STATE_HOME", root)
			readOnly := root
			if test.existing {
				dir, err := loopStateDir()
				if err != nil {
					t.Fatal(err)
				}
				if err := prepareLoopDir(dir); err != nil {
					t.Fatal(err)
				}
				readOnly = dir
			}
			if err := os.Chmod(readOnly, 0o500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(readOnly, 0o700) })
			if os.WriteFile(filepath.Join(readOnly, "probe"), nil, 0o600) == nil {
				t.Skip("the directory is writable by this user")
			}
			lock, err := lockForegroundLoop()
			if err != nil || lock != nil {
				t.Fatalf("lockForegroundLoop = %v, %v; want no lock and no error", lock, err)
			}
		})
	}
}

// Every delivery checks the submitted pane right before it sends keys. A
// pane that respawned after an earlier check, for example during branch
// checkout or prompt preparation, is rejected before any key reaches it.
func TestLoopJobRechecksSubmittedPaneBeforeKeys(t *testing.T) {
	bin := t.TempDir()
	const tmuxShim = `#!/bin/sh
printf '%s\n' "$*" >> "$TMUXAI_TEST_TMUX_LOG"
case "$*" in
  'display-message -p -t %7 '*'#{socket_path}'*) printf '/tmp/tmux/socket\t100\t%s\n' "$(cat "$TMUXAI_TEST_PID")";;
  'display-message -p -t %7 '*) printf '0|0||claude\n';;
  'display-message -p '*) printf '/tmp/tmux/socket\t100\n';;
  *) exit 0;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "tmux"), []byte(tmuxShim), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, test := range []struct {
		name     string
		laterPID string
		replaced bool
	}{
		{"an unchanged pane receives the task", "401", false},
		{"a pane respawned after an earlier check gets no keys", "402", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			state := t.TempDir()
			log, pid := filepath.Join(state, "tmux.log"), filepath.Join(state, "pid")
			t.Setenv("TMUXAI_TEST_TMUX_LOG", log)
			t.Setenv("TMUXAI_TEST_PID", pid)
			if err := os.WriteFile(pid, []byte("401"), 0o600); err != nil {
				t.Fatal(err)
			}
			options := testPRLoopOptions()
			options.DraftPane, options.ReadyPane = "%6", "%7"
			job := loopJob{Spec: loopJobSpec{Options: options, Server: "/tmp/tmux/socket\t100",
				DraftIdentity: "/tmp/tmux/socket\t100\t400", ReadyIdentity: "/tmp/tmux/socket\t100\t401"}}
			options.verifyJobTargets = loopJobTargets(job, &loopProgress{})
			ctx := context.Background()
			// An earlier use of the pane passed the check.
			if err := options.verifyJobTargets(ctx, "%7"); err != nil {
				t.Fatal(err)
			}
			// The pane respawns while the branch is checked out and the
			// prompt is prepared.
			if err := os.WriteFile(pid, []byte(test.laterPID), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(log); err != nil {
				t.Fatal(err)
			}
			err := sendNativePRCommand(ctx, tmux.NewExecutor(), "%7", "$pr-review-merge 42", options)
			calls, _ := os.ReadFile(log)
			keys := strings.Contains(string(calls), "send-keys") || strings.Contains(string(calls), "paste-buffer")
			replaced := err != nil && strings.Contains(err.Error(), "submitted pane %7 was replaced")
			if replaced != test.replaced || keys == test.replaced {
				t.Fatalf("send = %v, keys sent = %v; tmux calls:\n%s", err, keys, calls)
			}
		})
	}
}
