package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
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
	if _, err := s.request(loopRequest{Action: "resume", ID: first, Confirm: true}); err != nil {
		t.Fatal(err)
	}
	take(first)
	if got := s.jobs[0].Resume; got != "observe" {
		t.Fatalf("resume mode = %q, want observe", got)
	}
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
	// Nothing was dispatched, so the preview can be queued again as it is.
	if _, err := s.request(loopRequest{Action: "resume", ID: preview}); err != nil {
		t.Fatal(err)
	}
	if got := s.jobs[0]; got.State != jobQueued || got.Resume != "" {
		t.Fatalf("resumed preview = %+v; want a plain queued job", got)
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
	if _, err := s.request(loopRequest{Action: "resume", ID: waiting}); err != nil {
		t.Fatalf("a job that dispatched nothing needs no confirmation: %v", err)
	}
}

// --observe restores only Draft tasks, so an observe resume continues only an
// item that was last saved in Draft. Once the item reached Ready the user
// checks the Ready agent and retries from the GitHub state.
func TestLoopWorkerObserveResumeOnlyFromDraft(t *testing.T) {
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
		phase   prPhase
		resume  string
		stopped bool
	}{
		{prDraft, "observe", false},
		{prReady, "observe", true},
		{prQueued, "observe", true},
		{prMerged, "observe", true},
		{prReady, "retry", false},
	} {
		t.Run(string(test.phase)+" "+test.resume, func(t *testing.T) {
			os.Remove(ghLog)
			const id = "0000000000000001"
			dir := t.TempDir()
			job := loopJob{ID: id, State: jobRunning, Resume: test.resume,
				Spec: loopJobSpec{Kind: "pr-loop", Dir: dir, Numbers: []int{42}, Options: testPRLoopOptions()}}
			if err := saveLoopJSON(loopJobPath(dir, id, ".job.json"), job); err != nil {
				t.Fatal(err)
			}
			if err := saveLoopJSON(loopJobPath(dir, id, ".progress.json"), loopProgress{Item: 42, PR: 42, Phase: string(test.phase)}); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			err := runLoopWorker(context.Background(), &out, dir, id)
			calls, _ := os.ReadFile(ghLog)
			stopped := err != nil && strings.Contains(err.Error(), "jobs resume --confirmed --retry")
			if stopped != test.stopped || stopped == (len(calls) > 0) {
				t.Fatalf("worker = %v, stopped = %v, GitHub calls:\n%s\noutput:\n%s", err, stopped, calls, &out)
			}
			// GitHub failed for every case, so the next resume must still see
			// the phase that the item reached.
			var saved loopProgress
			if err := readLoopJSON(loopJobPath(dir, id, ".progress.json"), &saved); err != nil || saved.Phase != string(test.phase) {
				t.Fatalf("saved progress = %+v, %v; want phase %q", saved, err, test.phase)
			}
		})
	}
}
