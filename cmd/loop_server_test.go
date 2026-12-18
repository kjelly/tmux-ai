package cmd

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/llmore/tmux-ai/internal/tmux"
)

func TestLoopServerDeferredBatchReleasesQueue(t *testing.T) {
	for _, restart := range []bool{false, true} {
		dir := t.TempDir()
		id := "0000000000000001"
		job := &loopJob{ID: id, State: jobRunning, Spec: loopJobSpec{Kind: "issue-loop", Numbers: []int{136, 130}}}
		if err := saveLoopJSON(loopJobPath(dir, id, ".job.json"), job); err != nil {
			t.Fatal(err)
		}
		if err := saveLoopJSON(loopJobPath(dir, id, ".progress.json"), loopProgress{
			Index: 1, Item: 130, Phase: loopPhaseBatchDeferred, DeferredIssues: []int{136},
		}); err != nil {
			t.Fatal(err)
		}
		s := &loopServer{dir: dir}
		if restart {
			if err := s.load(); err != nil {
				t.Fatal(err)
			}
		} else {
			s.jobs = []*loopJob{job}
			if err := s.finish(id, false, errors.New("exit status 1")); err != nil {
				t.Fatal(err)
			}
		}
		if got := s.jobs[0]; got.Hold || got.State != jobFailed || !strings.Contains(got.Detail, "#136") {
			t.Fatalf("restart=%v: unexpected job %+v", restart, got)
		}
	}
}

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
			// There is no server to exclude, but admission control cannot count
			// capacity there, so a loop that would dispatch an agent refuses
			// instead of running unchecked.
			dir, err := loopStateDir()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := newLoopAdmission(dir, admissionRepo("r"), 0, ""); err == nil {
				t.Fatal("admission control accepted an unusable state directory")
			}
		})
	}
}

// Pane IDs are unique within one tmux server's lifetime, so a job checks that
// the tmux server it was submitted with still runs before it uses a pane or
// launches an agent. A replaced or missing server rejects the job before any
// key is sent. A job submitted without a server names no pane of its own, so
// its managed agents start in whichever server runs.
func TestLoopJobRejectsReplacedTmuxServer(t *testing.T) {
	bin := t.TempDir()
	const gh = `#!/bin/sh
case "$*" in
  *'repo view'*) printf '%s' '{"id":"repo-id","url":"https://github.com/owner/repo","defaultBranchRef":{"name":"main"}}'; exit 0 ;;
  *'--json number,state,isDraft,labels'*) printf '{"number":42,"state":"OPEN","isDraft":false,"labels":[]}';;
  *) exit 42;;
esac
`
	const tmuxShim = `#!/bin/sh
printf '%s\n' "$*" >> "$TMUXAI_TEST_TMUX_LOG"
case "$*" in
  'display-message -p #{socket_path}'*) [ -n "$TMUXAI_TEST_SERVER" ] || exit 1; printf '%s\n' "$TMUXAI_TEST_SERVER";;
  *) exit 1;;
esac
`
	for name, script := range map[string]string{"gh": gh, "tmux": tmuxShim} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	previousModel, previousHost := model, ollamaHost
	t.Cleanup(func() { model, ollamaHost = previousModel, previousHost })
	const submitted = "/tmp/tmux/socket\t100"
	for _, test := range []struct {
		name string
		// managed: an issue-loop job with managed agents; its Draft agent
		// is launched. Otherwise a pr-loop job with explicit panes runs.
		managed bool
		// submitted is the server saved with the job, server the one that
		// runs now ("" for none).
		submitted, server string
		rejected          bool
	}{
		{"explicit panes on the submitted server are used", false, submitted, submitted, false},
		{"explicit panes on a restarted server are rejected", false, submitted, "/tmp/tmux/socket\t200", true},
		{"explicit panes without a server are rejected", false, submitted, "", true},
		// The job was submitted with no tmux server running. Its managed
		// issue pane created the Draft PR and closed, which shut down the
		// server that pane started; the Draft agent starts in a new one.
		{"a managed job submitted without a server launches in a new one", true, "", "/tmp/tmux/socket\t200", false},
		{"a managed job on a restarted server is rejected", true, submitted, "/tmp/tmux/socket\t200", true},
		{"a managed job without its server is rejected", true, submitted, "", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			log := filepath.Join(t.TempDir(), "tmux.log")
			t.Setenv("TMUXAI_TEST_TMUX_LOG", log)
			t.Setenv("TMUXAI_TEST_SERVER", test.server)
			const id = "0000000000000001"
			dir := t.TempDir()
			options := testPRLoopOptions()
			job := loopJob{ID: id, State: jobRunning, Spec: loopJobSpec{Kind: "pr-loop", Dir: dir, Numbers: []int{42},
				Options: options, Server: test.submitted}}
			var err error
			var out bytes.Buffer
			if test.managed {
				job.Spec.Kind, job.Spec.Numbers = "issue-loop", []int{7}
				options.verifyJobTargets = loopJobServer(job)
				agents := &managedPRAgents{executor: tmux.NewExecutor(), options: options, out: &out, checkout: dir}
				_, err = agents.launchAgent(context.Background(), 42, prDraft, "claude")
			} else {
				job.Spec.Options.DraftPane, job.Spec.Options.ReadyPane = "%6", "%7"
				if err := saveLoopJSON(loopJobPath(dir, id, ".job.json"), job); err != nil {
					t.Fatal(err)
				}
				err = runLoopWorker(context.Background(), &out, dir, id)
			}
			calls, _ := os.ReadFile(log)
			rejected := err != nil && strings.Contains(err.Error(), "saved tmux server is unavailable or was replaced")
			keys := strings.Contains(string(calls), "send-keys") || strings.Contains(string(calls), "paste-buffer")
			// A job that passes the check goes on to use its panes or to
			// start its agent.
			used := strings.Contains(string(calls), "%6") || strings.Contains(string(calls), "%7") || strings.Contains(string(calls), "new-session")
			if rejected != test.rejected || keys || used == test.rejected {
				t.Fatalf("job = %v, keys sent = %v; tmux calls:\n%s\noutput:\n%s", err, keys, calls, &out)
			}
		})
	}
}

// #89: a managed issue-loop closed its only pane, which ended its tmux server,
// and launched Draft in a new server that assigned the same pane ID. The job
// must record the new pane's identity, or jobs pane and monitor reject it.
func TestRecordLoopPaneRefreshesIdentity(t *testing.T) {
	for _, tc := range []struct {
		name      string
		saved     loopProgress
		pane      string
		identity  string
		phase     prPhase
		wantReady string
		wantSaves int
	}{
		{name: "first pane", pane: "%0", identity: "/tmp/a\t1\t100", wantSaves: 1},
		{name: "same pane and identity", saved: loopProgress{Pane: "%0", Identity: "/tmp/a\t1\t100"}, pane: "%0", identity: "/tmp/a\t1\t100"},
		{name: "same pane ID in a new server", saved: loopProgress{Pane: "%0", Identity: "/tmp/a\t1\t100"}, pane: "%0", identity: "/tmp/a\t2\t200", wantSaves: 1},
		{name: "another pane", saved: loopProgress{Pane: "%0", Identity: "/tmp/a\t1\t100"}, pane: "%3", identity: "/tmp/a\t1\t300", wantSaves: 1},
		{name: "a Ready agent's pane is the job's Ready agent", saved: loopProgress{Pane: "%0", Identity: "/tmp/a\t1\t100"}, pane: "%3", identity: "/tmp/a\t1\t300", phase: prReady, wantReady: "%3", wantSaves: 1},
		{name: "a Ready agent in the pane last recorded", saved: loopProgress{Pane: "%3", Identity: "/tmp/a\t1\t300"}, pane: "%3", identity: "/tmp/a\t1\t300", phase: prReady, wantReady: "%3", wantSaves: 1},
		{name: "a later Draft pane keeps the Ready agent", saved: loopProgress{Pane: "%3", Identity: "/tmp/a\t1\t300", ReadyPane: "%3", ReadyIdentity: "/tmp/a\t1\t300"}, pane: "%4", identity: "/tmp/a\t1\t400", phase: prDraft, wantReady: "%3", wantSaves: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ex := tmux.NewFakeExecutor()
			ex.ExecHook = func(args []string) (string, bool, error) {
				if len(args) > 0 && args[0] == "display-message" {
					return tc.identity + "\n", true, nil
				}
				return "", false, nil
			}
			progress := tc.saved
			saves := 0
			options := prLoopOptions{jobProgress: &progress, saveJobProgress: func() error { saves++; return nil }}
			if err := refreshLoopPane(context.Background(), ex, options, tc.pane, tc.phase); err != nil {
				t.Fatal(err)
			}
			if progress.Pane != tc.pane || progress.Identity != tc.identity {
				t.Fatalf("recorded %q %q, want %q %q", progress.Pane, progress.Identity, tc.pane, tc.identity)
			}
			if progress.ReadyPane != tc.wantReady {
				t.Fatalf("Ready agent = %q, want %q", progress.ReadyPane, tc.wantReady)
			}
			if saves != tc.wantSaves {
				t.Fatalf("saves = %d, want %d", saves, tc.wantSaves)
			}
		})
	}
}

// Polling records the pane on every query. A prestarted Ready pane can close
// after merging while GitHub still reports Ready; tmux then returns an empty
// pane PID, and the poll must go on to observe the merge.
func TestRecordLoopPaneKeepsPollingAfterRecordedPaneCloses(t *testing.T) {
	ex := tmux.NewFakeExecutor()
	lookups := 0
	ex.ExecHook = func(args []string) (string, bool, error) {
		if len(args) > 0 && args[0] == "display-message" {
			lookups++
			return "/tmp/a\t\t100\n", true, nil
		}
		return "", false, nil
	}
	progress := loopProgress{Pane: "%1", Identity: "/tmp/a\t1\t100"}
	options := prLoopOptions{jobProgress: &progress, saveJobProgress: func() error { t.Fatal("saved progress"); return nil }}
	if err := recordLoopPane(context.Background(), ex, options, "%1"); err != nil {
		t.Fatal(err)
	}
	if lookups != 0 || progress.Identity != "/tmp/a\t1\t100" {
		t.Fatalf("lookups = %d, identity %q", lookups, progress.Identity)
	}
}
