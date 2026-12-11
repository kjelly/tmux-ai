package cmd

import (
	"context"
	"path/filepath"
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
