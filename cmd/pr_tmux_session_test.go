package cmd

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/llmore/tmux-ai/internal/tmux"
)

func useIsolatedPRTestTmux(t *testing.T) tmux.Executor {
	t.Helper()
	realTmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux is required")
	}
	dir := t.TempDir()
	// Unix sockets have a shorter path limit than test directories.
	socketDir, err := os.MkdirTemp("", "pr-tmux-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(socketDir); err != nil {
			t.Error(err)
		}
	})
	socket := filepath.Join(socketDir, "socket")
	shim := "#!/bin/sh\nexec " + shellQuote(realTmux) + " -S " + shellQuote(socket) + " -f /dev/null \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(shim), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	ex := tmux.NewExecutor()
	t.Cleanup(func() { _, _ = ex.Exec("kill-server") })
	return ex
}

func TestPRTmuxSessionName(t *testing.T) {
	if got := prSessionSlug("/", "owner/repo"); got != "repo" {
		t.Fatalf("fallback name = %q", got)
	}
	if got := prSessionSlug("/work/專案.A B", "owner/repo"); got != "專案_A_B" {
		t.Fatalf("directory name = %q", got)
	}
	dir := t.TempDir()
	useManagedPRWorkingDirectory(t, dir)
	target, err := prSessionIdentity("https://github.com/Owner/Repo/pull/17", 17)
	if err != nil {
		t.Fatal(err)
	}
	if target.name != "ai-pr-17-"+filepath.Base(dir) || len(target.hash) != 64 {
		t.Fatalf("unexpected PR session name %+v", target)
	}
	for _, test := range []struct {
		url  string
		same bool
	}{
		{"https://github.com/owner/repo/pull/17", true},
		{"https://github.com/other/repo/pull/17", false},
		{"https://github.example.com/owner/repo/pull/17", false},
	} {
		got, err := prSessionIdentity(test.url, 17)
		if err != nil || (got.hash == target.hash) != test.same {
			t.Errorf("session for %s = %+v, same as %+v wanted %v, err = %v", test.url, got, target, test.same, err)
		}
	}
}

func TestLiveIndependentPRRunnersShareTmuxSession(t *testing.T) {
	if os.Getenv("TMUXAI_LIVE_TMUX") != "1" {
		t.Skip("set TMUXAI_LIVE_TMUX=1 to test with real tmux")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is required for the fake agent TUI")
	}
	ex := useIsolatedPRTestTmux(t)
	checkout := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	const prURL = "https://github.com/owner/repo/pull/17"
	const program = `python3 -c "input('> ')"`
	newRunner := func() *managedPRAgents {
		return &managedPRAgents{executor: ex, out: io.Discard, checkout: checkout, prURL: prURL,
			options: prLoopOptions{AgentStartTimeout: 4 * time.Second, PollInterval: 20 * time.Millisecond}}
	}
	draft, ready := newRunner(), newRunner()
	results := make(chan error, 2)
	go func() {
		_, err := draft.launchAgent(ctx, 17, prDraft, program)
		results <- err
	}()
	go func() {
		_, err := ready.launchAgent(ctx, 17, prReady, program)
		results <- err
	}()
	for i := 0; i < 2; i++ {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	if t.Failed() {
		return
	}
	if draft.session == "" || draft.session != ready.session {
		t.Fatalf("independent runners used different sessions: %q and %q", draft.session, ready.session)
	}
	session := ready.session
	if err := draft.finishPR(ctx); err != nil {
		t.Fatal(err)
	}
	output, err := ex.ExecContext(ctx, "list-panes", "-s", "-t", session, "-F", "#{pane_id}")
	if err != nil || strings.TrimSpace(output) != ready.panes[prReady] {
		t.Fatalf("finishing the Draft runner changed the Ready runner's panes: %q, %v", output, err)
	}

	legacy := newRunner()
	legacy.prURL = ""
	pane, err := legacy.launchAgent(ctx, 17, prDraft, program)
	if err != nil {
		t.Fatal(err)
	}
	resumed := newRunner()
	if err := resumed.adoptPRSession(ctx, prURL, 17, pane); err != nil {
		t.Fatal(err)
	}
	output, err = ex.ExecContext(ctx, "display-message", "-p", "-t", pane, "#{session_id}")
	if err != nil || strings.TrimSpace(output) != session {
		t.Fatalf("resumed Draft pane session = %q, want %q, err = %v", output, session, err)
	}

	// A grouped sibling session can be what the pane reports; the pane is
	// still in the canonical session and must not be moved.
	target, err := prSessionIdentity(prURL, 17)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ex.ExecContext(ctx, "new-session", "-d", "-s", target.name+"-eink", "-t", session); err != nil {
		t.Fatal(err)
	}
	grouped := newRunner()
	if err := grouped.adoptPRSession(ctx, prURL, 17, pane); err != nil {
		t.Fatalf("adopt pane in grouped session: %v", err)
	}
	if grouped.session != session {
		t.Fatalf("grouped adoption session = %q, want %q", grouped.session, session)
	}
}

// Pause each runner after its first server snapshot so both try to create a session.
type firstSessionListBarrier struct {
	tmux.Executor
	arrived chan<- struct{}
	resume  <-chan struct{}
	listed  bool
}

func (ex *firstSessionListBarrier) ExecContext(ctx context.Context, args ...string) (string, error) {
	out, err := ex.Executor.ExecContext(ctx, args...)
	if args[0] == "list-sessions" && !ex.listed {
		ex.listed = true
		ex.arrived <- struct{}{}
		select {
		case <-ex.resume:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	return out, err
}

func TestLiveConcurrentPRSessionFromDifferentDirectories(t *testing.T) {
	if os.Getenv("TMUXAI_LIVE_TMUX") != "1" {
		t.Skip("set TMUXAI_LIVE_TMUX=1 to test with real tmux")
	}
	ex := useIsolatedPRTestTmux(t)
	root := t.TempDir()
	type launch struct {
		dir    string
		target prSessionTarget
	}
	var launches []launch
	for _, basename := range []string{"first 'worktree'", "second $worktree"} {
		dir := filepath.Join(root, basename)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		useManagedPRWorkingDirectory(t, dir)
		target, err := prSessionIdentity("https://github.com/owner/repo/pull/17", 17)
		if err != nil {
			t.Fatal(err)
		}
		launches = append(launches, launch{dir, target})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	arrived, resume := make(chan struct{}, 2), make(chan struct{})
	type result struct {
		ids, dir string
		err      error
	}
	results := make(chan result, 2)
	for _, l := range launches {
		go func(l launch) {
			barrier := &firstSessionListBarrier{Executor: ex, arrived: arrived, resume: resume}
			a := &managedPRAgents{executor: barrier}
			ids, err := a.startSessionWindow(ctx, &l.target, "agent", l.dir, "", "exec cat")
			results <- result{ids, l.dir, err}
		}(l)
	}
	for range launches {
		select {
		case <-arrived:
		case <-ctx.Done():
			t.Fatal("runners did not reach session discovery")
		}
	}
	close(resume)
	want := ""
	for range launches {
		r := <-results
		if r.err != nil {
			t.Fatal(r.err)
		}
		id, pane, err := tmuxSessionPaneIDs(r.ids)
		if err != nil {
			t.Fatal(err)
		}
		if want != "" && id != want {
			t.Fatalf("runners created two sessions: %s and %s", want, id)
		}
		want = id
		if dir, err := ex.Exec("display-message", "-p", "-t", pane, "#{pane_current_path}"); err != nil || strings.TrimSpace(dir) != r.dir {
			t.Fatalf("pane directory = %q, want %q, err = %v", dir, r.dir, err)
		}
	}
	if sessions, err := ex.Exec("list-sessions", "-F", "#{session_id} #{session_windows}"); err != nil || strings.TrimSpace(sessions) != want+" 2" {
		t.Fatalf("expected one session with two windows, got %q, err = %v", sessions, err)
	}
}

func TestLiveReuseLegacyPRSession(t *testing.T) {
	if os.Getenv("TMUXAI_LIVE_TMUX") != "1" {
		t.Skip("set TMUXAI_LIVE_TMUX=1 to test with real tmux")
	}
	ex := useIsolatedPRTestTmux(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dir := t.TempDir()
	useManagedPRWorkingDirectory(t, dir)
	target, err := prSessionIdentity("https://github.com/Owner/Repo/pull/17", 17)
	if err != nil {
		t.Fatal(err)
	}
	// Live-base name for owner/repo#17, without any new session metadata.
	const legacy = "tmux-ai-pr-17-repo-65e817eec8cd71edae741f73"
	out, err := ex.Exec("new-session", "-d", "-P", "-F", "#{session_id}", "-s", legacy, "exec cat")
	if err != nil {
		t.Fatal(err)
	}
	legacyID := strings.TrimSpace(out)
	a := &managedPRAgents{executor: ex}
	t.Run("server rechecks stale discovery", func(t *testing.T) {
		out, err := a.publishPRSession(ctx, target, []string{"display-message", "-p", "would-create"})
		if err != nil || strings.TrimSpace(out) != retryPRSessionDiscovery {
			t.Fatalf("guard did not ask runner to rediscover legacy session: %q, %v", out, err)
		}
	})
	t.Run("joins without renaming", func(t *testing.T) {
		out, err := a.startSessionWindow(ctx, &target, "agent", dir, "", "exec cat")
		if err != nil {
			t.Fatal(err)
		}
		if id, _, err := tmuxSessionPaneIDs(out); err != nil || id != legacyID || target.name != legacy {
			t.Fatalf("joined %q (%s), want %q (%s): %v", id, target.name, legacyID, legacy, err)
		}
		out, err = ex.Exec("list-sessions", "-F", "#{session_id} #{session_name} #{session_windows}")
		if want := legacyID + " " + legacy + " 2"; err != nil || strings.TrimSpace(out) != want {
			t.Fatalf("sessions = %q, want %q: %v", out, want, err)
		}
	})
}

func TestLivePRSessionRepoCollision(t *testing.T) {
	if os.Getenv("TMUXAI_LIVE_TMUX") != "1" {
		t.Skip("set TMUXAI_LIVE_TMUX=1 to test with real tmux")
	}
	ex := useIsolatedPRTestTmux(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dir := filepath.Join(t.TempDir(), "my.dir")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	useManagedPRWorkingDirectory(t, dir)
	hold := func(owner string) *managedPRAgents {
		t.Helper()
		a := &managedPRAgents{executor: ex, out: io.Discard}
		if err := a.holdPRSession(ctx, "https://github.com/"+owner+"/my.repo/pull/17", 17, ""); err != nil {
			t.Fatal(err)
		}
		return a
	}
	if _, err := ex.Exec("new-session", "-d", "-s", "ai-pr-17-my_dir", "exec cat"); err != nil {
		t.Fatal(err)
	}
	first, second := hold("one"), hold("two")
	if first.sessionName != "ai-pr-17-2-my_dir" || second.sessionName != "ai-pr-17-3-my_dir" || first.session == second.session {
		t.Fatalf("unexpected sessions %s and %s", first.sessionName, second.sessionName)
	}
	if _, err := ex.Exec("kill-session", "-t", "=ai-pr-17-my_dir"); err != nil {
		t.Fatal(err)
	}
	useManagedPRWorkingDirectory(t, t.TempDir())
	if again := hold("TWO"); again.session != second.session {
		t.Fatalf("reopened %s instead of %s", again.sessionName, second.sessionName)
	}
}

func TestLiveIssueSessionRetry(t *testing.T) {
	if os.Getenv("TMUXAI_LIVE_TMUX") != "1" {
		t.Skip("set TMUXAI_LIVE_TMUX=1 to test with real tmux")
	}
	ex := useIsolatedPRTestTmux(t)
	dir := t.TempDir()
	useManagedPRWorkingDirectory(t, dir)
	shortenPRStartupStable(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, prefix := range []string{"ai-issue-12-", "ai-issue-12-2-"} {
		a := &managedPRAgents{executor: ex, out: io.Discard, checkout: dir,
			options: prLoopOptions{Repo: "owner/repo", AgentStartTimeout: 4 * time.Second, PollInterval: 20 * time.Millisecond}}
		pane, err := a.launchAgent(ctx, 12, issueImplementation, `python3 -c "input('> ')"`)
		if err != nil {
			t.Fatal(err)
		}
		got, err := ex.Exec("display-message", "-p", "-t", pane, "#{session_name} #{@tmux-ai-runner-pid}")
		want := prefix + filepath.Base(dir) + " " + strconv.Itoa(os.Getpid())
		if err != nil || strings.TrimSpace(got) != want {
			t.Fatalf("session and PID = %q, want %q, err = %v", got, want, err)
		}
	}
}
