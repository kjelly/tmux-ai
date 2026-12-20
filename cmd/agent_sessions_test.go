package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/llmore/tmux-ai/internal/agentsession"
	"github.com/llmore/tmux-ai/internal/tmux"
)

// fakeCodexForArchive installs a codex executable that archives like Codex,
// by moving the rollout into archived_sessions. FAKE_CODEX_FAIL makes it fail
// and FAKE_CODEX_SLEEP makes it stall.
func fakeCodexForArchive(t *testing.T) (home, calls string) {
	t.Helper()
	oldStable := archivePromptStable
	archivePromptStable = 100 * time.Millisecond
	t.Cleanup(func() { archivePromptStable = oldStable })
	home = t.TempDir()
	t.Setenv("CODEX_HOME", home)
	calls = filepath.Join(t.TempDir(), "calls")
	if err := os.MkdirAll(filepath.Join(home, "archived_sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	script := fmt.Sprintf(`#!/bin/sh
[ "$1" = --version ] && { echo "codex-cli 0.0.0-test"; exit 0; }
echo "$*" >> %q
[ -n "$FAKE_CODEX_SLEEP" ] && exec sleep "$FAKE_CODEX_SLEEP"
[ -n "$FAKE_CODEX_FAIL" ] && { echo "$FAKE_CODEX_FAIL" >&2; exit 1; }
for f in %q/sessions/*/*/*/rollout-*-"$2".jsonl; do mv "$f" %q/archived_sessions/; done
`, calls, home, home)
	if err := os.WriteFile(filepath.Join(bin, "codex"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_CODEX_FAIL", "")
	t.Setenv("FAKE_CODEX_SLEEP", "")
	return home, calls
}

func writeCodexRollout(t *testing.T, home, id, cwd string, created time.Time) {
	t.Helper()
	dir := filepath.Join(home, "sessions", "2026", "12", "09")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	meta := fmt.Sprintf(`{"type":"session_meta","payload":{"source":"cli","id":%q,"timestamp":%q,"cwd":%q}}`+"\n", id, created.UTC().Format(time.RFC3339Nano), cwd) +
		fmt.Sprintf(`{"type":"event_msg","payload":{"type":"task_started","turn_id":%q}}`+"\n", "turn-"+id)
	if err := os.WriteFile(filepath.Join(dir, "rollout-2026-12-09T00-00-00-"+id+".jsonl"), []byte(meta), 0o600); err != nil {
		t.Fatal(err)
	}
}

// ownedCheckoutFixture makes a dedicated clone whose work is all pushed, so
// that checkout cleanup would remove it.
func ownedCheckoutFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	bare := filepath.Join(root, "origin.git")
	checkoutGit(t, root, "init", "-q", "--bare", "-b", "main", bare)
	work := initPRCheckoutRepository(t, filepath.Join(root, "work"))
	checkoutGit(t, work, "branch", "-D", "pr-333")
	checkoutGit(t, work, "remote", "add", "origin", bare)
	checkoutGit(t, work, "push", "-q", "-u", "origin", "main")
	resolved, err := filepath.EvalSymlinks(work)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

// testTmuxSocket names the fake tmux server that agentPaneExecutor serves.
const testTmuxSocket = "/nonexistent/tmux-ai-test/default"

// testTmuxStarted is the start time of the fake tmux server.
const testTmuxStarted = "1796700000"

// agentPaneExecutor serves a pane whose agent sits at its prompt until the
// runner submits a command, after which the pane is dead.
func agentPaneExecutor(pane string, launch *string) (*tmux.FakeExecutor, *bool) {
	ex := tmux.NewFakeExecutor()
	ex.Captures[pane] = "OpenAI Codex\n› Ask Codex to do anything\n──────────────────"
	exited, closed := false, false
	ex.ExecHook = func(args []string) (string, bool, error) {
		switch {
		case len(args) == 5 && args[0] == "display-message" && args[3] == pane && args[4] == paneStateFormat:
			if exited {
				return "0|1||codex", true, nil
			}
			return "0|0||codex", true, nil
		case len(args) == 5 && args[0] == "display-message" && args[4] == "#{"+agentSessionPaneOption+"}":
			return *launch + "\n", true, nil
		case len(args) == 5 && args[0] == "display-message" && args[4] == tmuxServerFormat:
			return testTmuxSocket + "\t" + testTmuxStarted + "\n", true, nil
		case len(args) == 4 && args[0] == "list-panes" && args[3] == launchPanesFormat:
			list := testTmuxSocket + "\t" + testTmuxStarted + "\t%0\t\n"
			if !closed {
				list += testTmuxSocket + "\t" + testTmuxStarted + "\t" + pane + "\t" + *launch + "\n"
			}
			return list, true, nil
		case len(args) == 4 && args[0] == "send-keys" && args[3] == "Enter":
			exited = true
		case len(args) == 3 && args[0] == "kill-pane" && args[2] == pane:
			closed = true
		}
		return "", false, nil
	}
	return ex, &exited
}

func countCalls(ex *tmux.FakeExecutor, name, target string) int {
	count := 0
	for _, call := range ex.ExecCalls {
		if len(call) >= 3 && call[0] == name && call[2] == target {
			count++
		}
	}
	return count
}

func deadPID(t *testing.T) int {
	t.Helper()
	command := exec.Command("true")
	if err := command.Run(); err != nil {
		t.Fatal(err)
	}
	return command.Process.Pid
}

func TestFinishPRKeepsPaneAndCheckoutUntilArchiveRetry(t *testing.T) {
	for _, tc := range []struct {
		name, fail, sleep, want string
	}{
		{name: "archive failure", fail: "failed to archive session", want: "failed to archive session"},
		{name: "archive timeout", sleep: "5", want: "timed out after"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			home, calls := fakeCodexForArchive(t)
			checkout := ownedCheckoutFixture(t)
			previous := agentSessionArchiveTimeout
			agentSessionArchiveTimeout = time.Second
			t.Cleanup(func() { agentSessionArchiveTimeout = previous })

			ctx := context.Background()
			rec, args, err := prepareAgentSession(ctx, "codex --yolo", checkout, true, "Issue #41 issue agent")
			if err != nil {
				t.Fatal(err)
			}
			if rec.Agent != "codex" || rec.AgentVersion != "codex-cli 0.0.0-test" || len(args) != 2 || !strings.HasPrefix(args[1], "notify=[") {
				t.Fatalf("record %+v, args %q", rec, args)
			}
			command, err := managedAgentCommand("codex --yolo", args...)
			if err != nil || command != "codex --yolo '-c' "+shellQuote(args[1]) {
				t.Fatalf("command = %q, %v", command, err)
			}
			launch := rec.ID
			ex, exited := agentPaneExecutor("%5", &launch)
			var out bytes.Buffer
			options := testPRLoopOptions()
			options.ArchiveSessions = true
			agents := &managedPRAgents{executor: ex, options: options, out: &out, checkout: checkout, ownedCheckout: true,
				panes: map[prPhase]string{issueImplementation: "%5"}}
			if err := agents.bindAgentSession(ctx, rec, "tmux-ai-issue-41-1", "%5"); err != nil {
				t.Fatal(err)
			}
			const thread = "019b0000-0000-7000-8000-000000000041"
			writeCodexRollout(t, home, thread, checkout, time.Now())
			if err := agentsession.RecordEvent(rec.BindingPath(), []byte(`{"type":"agent-turn-complete","thread-id":"`+thread+`","turn-id":"turn-`+thread+`"}`)); err != nil {
				t.Fatal(err)
			}

			t.Setenv("FAKE_CODEX_FAIL", tc.fail)
			t.Setenv("FAKE_CODEX_SLEEP", tc.sleep)
			// The task finished; an archive failure is reported separately.
			if err := agents.finishPR(ctx); err != nil {
				t.Fatalf("finishPR = %v", err)
			}
			if !*exited || countCalls(ex, "kill-pane", "%5") != 0 {
				t.Fatalf("agent exited %t, kill-pane calls %d", *exited, countCalls(ex, "kill-pane", "%5"))
			}
			for _, want := range []string{"Session archive failed for Issue #41 issue agent, codex", tc.want, "Kept pane %5", "Retry: tmux-ai agent-sessions archive " + rec.ID} {
				if !strings.Contains(out.String(), want) {
					t.Fatalf("output lacks %q:\n%s", want, out.String())
				}
			}
			agents.cleanupCheckout(ctx)
			if _, err := os.Stat(checkout); err != nil || !strings.Contains(out.String(), "session archive failed for launch "+rec.ID) {
				t.Fatalf("checkout not retained (%v):\n%s", err, out.String())
			}
			saved, err := agentsession.Load(rec.ID)
			if err != nil || saved.Status != agentsession.StatusFailed || !strings.Contains(saved.Error, tc.want) {
				t.Fatalf("saved record %+v, %v", saved, err)
			}

			// After a runner restart, the retry archives once and closes the
			// kept pane. It keeps the checkout and tells how to remove it.
			saved.RunnerPID = deadPID(t)
			if err := saved.Save(); err != nil {
				t.Fatal(err)
			}
			t.Setenv("FAKE_CODEX_FAIL", "")
			t.Setenv("FAKE_CODEX_SLEEP", "")
			out.Reset()
			if err := retryAgentSessionArchive(ctx, ex, &out, rec.ID, false); err != nil {
				t.Fatalf("retry = %v\n%s", err, out.String())
			}
			if countCalls(ex, "kill-pane", "%5") != 1 {
				t.Fatalf("kill-pane calls = %d", countCalls(ex, "kill-pane", "%5"))
			}
			if _, err := os.Stat(checkout); err != nil {
				t.Fatalf("retry removed the checkout (%v):\n%s", err, out.String())
			}
			for _, want := range []string{"Archived Issue #41 issue agent, codex", "native archive", "Resume: tmux-ai agent-sessions resume " + rec.ID, "Closed pane %5",
				"Kept managed checkout " + checkout + ": archive retries do not remove checkouts", "agent-sessions checkouts (" + shellQuote(checkout) + ")"} {
				if !strings.Contains(out.String(), want) {
					t.Fatalf("retry output lacks %q:\n%s", want, out.String())
				}
			}
			data, _ := os.ReadFile(calls)
			archives := strings.Count(string(data), "archive "+thread)
			out.Reset()
			if err := retryAgentSessionArchive(ctx, ex, &out, rec.ID, false); err != nil || !strings.Contains(out.String(), "already archived") {
				t.Fatalf("second retry = %v\n%s", err, out.String())
			}
			data, _ = os.ReadFile(calls)
			if strings.Count(string(data), "archive "+thread) != archives {
				t.Fatalf("second retry archived again:\n%s", data)
			}
		})
	}
}

func TestFinishPRArchivesBeforeClosingPane(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	home, _ := fakeCodexForArchive(t)
	work := t.TempDir()
	ctx := context.Background()
	rec, _, err := prepareAgentSession(ctx, "codex", work, false, "PR #7 draft agent")
	if err != nil {
		t.Fatal(err)
	}
	launch := rec.ID
	ex, exited := agentPaneExecutor("%3", &launch)
	var out bytes.Buffer
	options := testPRLoopOptions()
	options.ArchiveSessions = true
	agents := &managedPRAgents{executor: ex, options: options, out: &out, checkout: work, panes: map[prPhase]string{prDraft: "%3"}}
	if err := agents.bindAgentSession(ctx, rec, "tmux-ai-pr-7-1", "%3"); err != nil {
		t.Fatal(err)
	}
	if want := "set-option -p -t %3 " + agentSessionPaneOption + " " + rec.ID; len(ex.ExecCalls) != 2 || strings.Join(ex.ExecCalls[1], " ") != want {
		t.Fatalf("pane was not marked with its launch: %v", ex.ExecCalls)
	}
	if saved, err := agentsession.Load(rec.ID); err != nil || saved.TmuxSocket != testTmuxSocket || saved.TmuxStarted != testTmuxStarted || saved.Pane != "%3" {
		t.Fatalf("record does not locate the pane: %+v, %v", saved, err)
	}
	const thread = "019b0000-0000-7000-8000-000000000007"
	writeCodexRollout(t, home, thread, work, time.Now())
	if err := agentsession.RecordEvent(rec.BindingPath(), []byte(`{"type":"agent-turn-complete","thread-id":"`+thread+`","turn-id":"turn-`+thread+`"}`)); err != nil {
		t.Fatal(err)
	}
	if err := agents.finishPR(ctx); err != nil {
		t.Fatal(err)
	}
	if !*exited || countCalls(ex, "kill-pane", "%3") != 1 {
		t.Fatalf("exited %t, kill-pane calls %d", *exited, countCalls(ex, "kill-pane", "%3"))
	}
	var typed []string
	for _, call := range ex.ExecCalls {
		if call[0] == "send-keys" {
			typed = append(typed, call[len(call)-1])
		}
	}
	if strings.Join(typed, ",") != "/exit,Enter" {
		t.Fatalf("typed %q", typed)
	}
	if !strings.Contains(out.String(), "Archived PR #7 draft agent, codex") || !strings.Contains(out.String(), "View: tmux-ai agent-sessions show "+rec.ID) {
		t.Fatalf("output:\n%s", out.String())
	}
	saved, err := agentsession.Load(rec.ID)
	if err != nil || saved.Status != agentsession.StatusArchived || len(saved.Sessions) != 1 || saved.Sessions[0].ID != thread {
		t.Fatalf("saved %+v, %v", saved, err)
	}
}

// A busy agent keeps its pane for a retry. An agent without a session adapter
// has nothing to archive, so its pane closes as it did before archiving.
func TestFinishPRKeepsBusyPaneAndClosesUnsupportedAgent(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	fakeCodexForArchive(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name, program, screen, want string
		closed                      bool
	}{
		{name: "unsupported agent", program: "agy --dangerously-skip-permissions", want: `Session archive skipped for PR #8 ready agent`, closed: true},
		{name: "busy agent", program: "codex", screen: "• Working (3s • esc to interrupt)\n", want: "not at its input prompt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work := t.TempDir()
			rec, args, err := prepareAgentSession(ctx, tc.program, work, false, "PR #8 ready agent")
			if err != nil {
				t.Fatal(err)
			}
			if tc.program != "codex" && (args != nil || rec.Unsupported == "") {
				t.Fatalf("unsupported agent got args %q, record %+v", args, rec)
			}
			launch := rec.ID
			ex, exited := agentPaneExecutor("%4", &launch)
			if tc.screen != "" {
				old := agentSessionArchiveTimeout
				// Expire between the 200ms polls. At exactly two polls the
				// deadline can cancel CaptureScreenCleanContext itself, masking
				// the busy-pane diagnostic this case is testing.
				agentSessionArchiveTimeout = 300 * time.Millisecond
				t.Cleanup(func() { agentSessionArchiveTimeout = old })
				ex.Captures["%4"] = tc.screen
			}
			var out bytes.Buffer
			options := testPRLoopOptions()
			options.ArchiveSessions = true
			agents := &managedPRAgents{executor: ex, options: options, out: &out, checkout: work, panes: map[prPhase]string{prReady: "%4"}}
			if err := agents.bindAgentSession(ctx, rec, "s", "%4"); err != nil {
				t.Fatal(err)
			}
			if err := agents.finishPR(ctx); err != nil {
				t.Fatal(err)
			}
			kills := 0
			if tc.closed {
				kills = 1
			}
			if *exited || countCalls(ex, "kill-pane", "%4") != kills || !strings.Contains(out.String(), tc.want) {
				t.Fatalf("exited %t, kill-pane %d, output:\n%s", *exited, countCalls(ex, "kill-pane", "%4"), out.String())
			}
		})
	}
}

func TestFinishPRWithoutArchiveClosesPanes(t *testing.T) {
	ex := tmux.NewFakeExecutor()
	agents := &managedPRAgents{executor: ex, options: testPRLoopOptions(), out: &bytes.Buffer{}, panes: map[prPhase]string{prDraft: "%1"}}
	if err := agents.finishPR(context.Background()); err != nil || countCalls(ex, "kill-pane", "%1") != 1 {
		t.Fatalf("finishPR = %v, calls %v", err, ex.ExecCalls)
	}
}

// A runner restarted with --observe resumes the Draft pane; its launch record
// comes along so the pane is still archived, and the record names the new
// runner so a retry does not run while the runner still manages it.
func TestObservedDraftPaneKeepsItsLaunchRecord(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ctx := context.Background()
	rec, _, err := prepareAgentSession(ctx, "agy", t.TempDir(), false, "PR #9 draft agent")
	if err != nil {
		t.Fatal(err)
	}
	rec.Pane, rec.RunnerPID = "%9", deadPID(t)
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	launch := rec.ID
	for _, tc := range []struct {
		pane    string
		adopted bool
	}{{pane: "%9", adopted: true}, {pane: "%10"}} {
		ex, _ := agentPaneExecutor(tc.pane, &launch)
		agents := &managedPRAgents{executor: ex, options: testPRLoopOptions(), out: &bytes.Buffer{}}
		agents.adoptAgentSession(ctx, tc.pane)
		if got := agents.launches[tc.pane] != nil; got != tc.adopted {
			t.Fatalf("pane %s adopted = %t, want %t", tc.pane, got, tc.adopted)
		}
	}
	saved, err := agentsession.Load(rec.ID)
	if err != nil || saved.RunnerPID != os.Getpid() {
		t.Fatalf("saved runner PID = %+v, %v", saved, err)
	}
	if err := retryAgentSessionArchive(ctx, tmux.NewFakeExecutor(), &bytes.Buffer{}, rec.ID, false); err == nil || !strings.Contains(err.Error(), "still managed by runner") {
		t.Fatalf("retry while the runner manages the launch = %v", err)
	}
}

// A pane kept because it has no launch record cannot be archived by a retry,
// so its dedicated checkout stays until the pane is closed by hand.
func TestFinishPRKeepsCheckoutForPaneWithoutLaunchRecord(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	checkout := ownedCheckoutFixture(t)
	ex := tmux.NewFakeExecutor()
	var out bytes.Buffer
	options := testPRLoopOptions()
	options.ArchiveSessions = true
	agents := &managedPRAgents{executor: ex, options: options, out: &out, checkout: checkout, ownedCheckout: true,
		panes: map[prPhase]string{prDraft: "%6"}}
	ctx := context.Background()
	if err := agents.finishPR(ctx); err != nil {
		t.Fatal(err)
	}
	if countCalls(ex, "kill-pane", "%6") != 0 || !strings.Contains(out.String(), "no launch record; kept the pane and its checkout") {
		t.Fatalf("kill-pane calls %d, output:\n%s", countCalls(ex, "kill-pane", "%6"), out.String())
	}
	agents.cleanupCheckout(ctx)
	if _, err := os.Stat(checkout); err != nil || !strings.Contains(out.String(), "kept pane %6 has no launch record") {
		t.Fatalf("checkout not retained (%v):\n%s", err, out.String())
	}
}

// fakeTmuxSocket stands for a tmux server socket without creating one, so
// these tests also run where Unix sockets are not allowed. listening says
// whether a server answers on it; a socket nobody answers on is stale.
func fakeTmuxSocket(t *testing.T, listening bool) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "default")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	previous := dialTmuxSocket
	dialTmuxSocket = func(socket string) error {
		if socket != path {
			return previous(socket)
		}
		if listening {
			return nil
		}
		return &net.OpError{Op: "dial", Net: "unix", Err: syscall.ECONNREFUSED}
	}
	t.Cleanup(func() { dialTmuxSocket = previous })
	return path
}

// runningTmuxSocket stands for the socket of a running tmux server.
func runningTmuxSocket(t *testing.T) string { return fakeTmuxSocket(t, true) }

// tmuxServerGone tells a running server from a stale or removed socket on
// real Unix sockets. It is skipped where they cannot be created.
func TestTmuxServerGoneOnRealSockets(t *testing.T) {
	dir, err := os.MkdirTemp("", "tmux-ai-sock")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "default")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Skipf("cannot create a Unix socket here: %v", err)
	}
	if tmuxServerGone(path) {
		t.Fatal("a listening socket counts as gone")
	}
	listener.SetUnlinkOnClose(false)
	listener.Close()
	if !tmuxServerGone(path) {
		t.Fatal("a stale socket counts as running")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if !tmuxServerGone(path) {
		t.Fatal("a removed socket counts as running")
	}
	if tmuxServerGone("") {
		t.Fatal("an unknown socket counts as gone")
	}
}

// A retry archives without stopping the agent only when tmux shows that its
// pane is gone. When tmux cannot tell, the agent may still be writing the
// session, so the retry refuses and leaves everything as it was.
func TestRetryArchiveNeedsAKnownPaneState(t *testing.T) {
	lookupFailed := errors.New("tmux list-panes: exit status 1, output: lost server")
	for _, tc := range []struct {
		name     string
		socket   func(t *testing.T) string
		list     string
		listErr  error
		want     string
		archived bool
	}{
		{name: "lookup error on a running server", socket: runningTmuxSocket,
			listErr: lookupFailed, want: "cannot check whether pane %5"},
		{name: "retry from another server", socket: runningTmuxSocket,
			list: "/tmp/other-tmux/default\tSTARTED\t%5\t\n", want: "run the retry from that server"},
		{name: "unexpected pane list", socket: runningTmuxSocket,
			list: "garbage\n", want: "unexpected tmux pane list"},
		{name: "server socket removed", socket: func(t *testing.T) string { return filepath.Join(t.TempDir(), "default") },
			listErr: lookupFailed, archived: true},
		{name: "stale server socket", socket: func(t *testing.T) string { return fakeTmuxSocket(t, false) },
			listErr: lookupFailed, archived: true},
		{name: "pane closed", socket: runningTmuxSocket,
			list: "SOCKET\tSTARTED\t%7\t\n", archived: true},
		// The same server never reuses a pane ID, so an open pane without
		// the launch's mark may still run its agent.
		{name: "open pane lost its launch mark", socket: runningTmuxSocket,
			list: "SOCKET\tSTARTED\t%5\t\n", want: "still open but no longer marked with the launch"},
		{name: "open pane marked with another launch", socket: runningTmuxSocket,
			list: "SOCKET\tSTARTED\t%5\t20261209T000000-00000000\n", want: "still open but marked with launch 20261209T000000-00000000"},
		// A server started again on the same socket can reuse the pane ID.
		{name: "pane ID reused by a restarted server", socket: runningTmuxSocket,
			list: "SOCKET\t1796799999\t%5\t\n", archived: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			home, calls := fakeCodexForArchive(t)
			work := t.TempDir()
			ctx := context.Background()
			rec, _, err := prepareAgentSession(ctx, "codex", work, false, "PR #11 draft agent")
			if err != nil {
				t.Fatal(err)
			}
			socket := tc.socket(t)
			rec.Pane, rec.TmuxSocket, rec.TmuxStarted, rec.RunnerPID = "%5", socket, testTmuxStarted, deadPID(t)
			if err := rec.Save(); err != nil {
				t.Fatal(err)
			}
			const thread = "019b0000-0000-7000-8000-000000000011"
			writeCodexRollout(t, home, thread, work, time.Now())
			if err := agentsession.RecordEvent(rec.BindingPath(), []byte(`{"type":"agent-turn-complete","thread-id":"`+thread+`","turn-id":"turn-`+thread+`"}`)); err != nil {
				t.Fatal(err)
			}
			ex := tmux.NewFakeExecutor()
			ex.ExecHook = func(args []string) (string, bool, error) {
				if args[0] == "list-panes" {
					return strings.NewReplacer("SOCKET", socket, "STARTED", testTmuxStarted).Replace(tc.list), true, tc.listErr
				}
				return "", false, nil
			}
			var out bytes.Buffer
			err = retryAgentSessionArchive(ctx, ex, &out, rec.ID, false)
			data, _ := os.ReadFile(calls)
			saved, loadErr := agentsession.Load(rec.ID)
			if loadErr != nil {
				t.Fatal(loadErr)
			}
			for _, call := range ex.ExecCalls {
				if call[0] == "send-keys" || call[0] == "kill-pane" {
					t.Fatalf("retry touched a pane it does not own: %v", ex.ExecCalls)
				}
			}
			if !tc.archived {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("retry = %v, want %q", err, tc.want)
				}
				if len(data) != 0 || saved.Status != agentsession.StatusRunning {
					t.Fatalf("retry archived while the pane state was unknown: calls %q, status %s", data, saved.Status)
				}
				return
			}
			if err != nil || saved.Status != agentsession.StatusArchived || !strings.Contains(string(data), "archive "+thread) {
				t.Fatalf("retry = %v, status %s, calls %q\n%s", err, saved.Status, data, out.String())
			}
		})
	}
}

// After the runner types /exit, only positive evidence counts as an exit: a
// dead pane, a shell in the foreground, or a pane list from the pane's server
// without the pane. An unreadable pane state alone keeps the session
// unarchived and the pane open.
func TestArchiveNeedsEvidenceThatTheAgentExited(t *testing.T) {
	lookupFailed := errors.New("tmux: exit status 1, output: server not responding")
	alive := runningTmuxSocket
	for _, tc := range []struct {
		name     string
		socket   func(t *testing.T) string
		state    string // pane state after /exit; "" when it cannot be read
		list     string // pane list after /exit; "" when it cannot be read
		want     string
		archived bool
	}{
		{name: "state and pane list unreadable", socket: alive, want: "did not show that it exited"},
		{name: "pane listed but state unreadable", socket: alive, list: "SOCKET\tSTARTED\t%3\tLAUNCH\n", want: "lists pane %3 but cannot read its state"},
		{name: "empty fields for a listed pane", socket: alive, state: "|||", list: "SOCKET\tSTARTED\t%3\tLAUNCH\n", want: "lists pane %3 but cannot read its state"},
		{name: "empty fields for a closed pane", socket: alive, state: "|||", list: "SOCKET\tSTARTED\t%0\t\n", archived: true},
		{name: "agent still in the foreground", socket: alive, state: "0|0||codex", list: "SOCKET\tSTARTED\t%3\tLAUNCH\n", want: "did not exit after /exit"},
		{name: "server restarted with the pane ID", socket: alive, state: "|||", list: "SOCKET\t1796799999\t%3\t\n", archived: true},
		{name: "pane dead", socket: alive, state: "0|1||codex", archived: true},
		{name: "shell in the foreground", socket: alive, state: "0|0||zsh", archived: true},
		{name: "pane missing from its server", socket: alive, list: "SOCKET\tSTARTED\t%0\t\n", archived: true},
		{name: "server exited", socket: func(t *testing.T) string { return filepath.Join(t.TempDir(), "default") }, archived: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			home, calls := fakeCodexForArchive(t)
			previous := agentSessionExitTimeout
			agentSessionExitTimeout = 300 * time.Millisecond
			t.Cleanup(func() { agentSessionExitTimeout = previous })
			work := t.TempDir()
			ctx := context.Background()
			rec, _, err := prepareAgentSession(ctx, "codex", work, false, "PR #12 draft agent")
			if err != nil {
				t.Fatal(err)
			}
			socket := tc.socket(t)
			ex := tmux.NewFakeExecutor()
			ex.Captures["%3"] = "OpenAI Codex\n› Ask Codex to do anything\n──────────────────"
			exited := false
			ex.ExecHook = func(args []string) (string, bool, error) {
				switch {
				case args[0] == "display-message" && args[4] == tmuxServerFormat:
					return socket + "\t" + testTmuxStarted + "\n", true, nil
				case args[0] == "display-message" && args[4] == paneStateFormat:
					if !exited {
						return "0|0||codex", true, nil
					}
					if tc.state == "" {
						return "", true, lookupFailed
					}
					return tc.state, true, nil
				case args[0] == "list-panes":
					if tc.list == "" {
						return "", true, lookupFailed
					}
					return strings.NewReplacer("SOCKET", socket, "STARTED", testTmuxStarted, "LAUNCH", rec.ID).Replace(tc.list), true, nil
				case args[0] == "send-keys" && args[len(args)-1] == "Enter":
					exited = true
				}
				return "", false, nil
			}
			var out bytes.Buffer
			options := testPRLoopOptions()
			options.ArchiveSessions = true
			agents := &managedPRAgents{executor: ex, options: options, out: &out, checkout: work, panes: map[prPhase]string{prDraft: "%3"}}
			if err := agents.bindAgentSession(ctx, rec, "tmux-ai-pr-12-1", "%3"); err != nil {
				t.Fatal(err)
			}
			const thread = "019b0000-0000-7000-8000-000000000012"
			writeCodexRollout(t, home, thread, work, time.Now())
			if err := agentsession.RecordEvent(rec.BindingPath(), []byte(`{"type":"agent-turn-complete","thread-id":"`+thread+`","turn-id":"turn-`+thread+`"}`)); err != nil {
				t.Fatal(err)
			}
			if err := agents.finishPR(ctx); err != nil {
				t.Fatal(err)
			}
			data, _ := os.ReadFile(calls)
			saved, err := agentsession.Load(rec.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !exited {
				t.Fatalf("/exit was not submitted:\n%s", out.String())
			}
			if !tc.archived {
				if len(data) != 0 || saved.Status == agentsession.StatusArchived || countCalls(ex, "kill-pane", "%3") != 0 {
					t.Fatalf("archived without exit evidence: calls %q, status %s, kill-pane %d", data, saved.Status, countCalls(ex, "kill-pane", "%3"))
				}
				if !strings.Contains(out.String(), tc.want) || !strings.Contains(out.String(), "Retry: tmux-ai agent-sessions archive "+rec.ID) {
					t.Fatalf("output lacks %q:\n%s", tc.want, out.String())
				}
				return
			}
			if saved.Status != agentsession.StatusArchived || !strings.Contains(string(data), "archive "+thread) || countCalls(ex, "kill-pane", "%3") != 1 {
				t.Fatalf("status %s, calls %q, kill-pane %d\n%s", saved.Status, data, countCalls(ex, "kill-pane", "%3"), out.String())
			}
		})
	}
}

// Without the tmux server of its pane, a launch could not tell later whether
// the pane closed, so the launch fails; a record without it refuses a retry.
func TestLaunchNeedsTheTmuxServerOfItsPane(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ctx := context.Background()
	rec, _, err := prepareAgentSession(ctx, "codex", t.TempDir(), false, "PR #14 draft agent")
	if err != nil {
		t.Fatal(err)
	}
	for _, answer := range []string{"", "\t\n"} {
		ex := tmux.NewFakeExecutor()
		ex.ExecResult["display-message -p -t %4 "+tmuxServerFormat] = answer
		agents := &managedPRAgents{executor: ex, options: testPRLoopOptions(), out: &bytes.Buffer{}}
		if err := agents.bindAgentSession(ctx, rec, "s", "%4"); err == nil || !strings.Contains(err.Error(), "identify the tmux server of pane %4") {
			t.Fatalf("bind with server %q = %v", answer, err)
		}
		for _, call := range ex.ExecCalls {
			if call[0] == "set-option" {
				t.Fatalf("pane marked without its server: %v", ex.ExecCalls)
			}
		}
	}
	rec.Pane, rec.TmuxSocket, rec.TmuxStarted, rec.RunnerPID = "%4", "", "", deadPID(t)
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	ex := tmux.NewFakeExecutor()
	if err := retryAgentSessionArchive(ctx, ex, &bytes.Buffer{}, rec.ID, false); err == nil || !strings.Contains(err.Error(), "does not record the tmux server of pane %4") {
		t.Fatalf("retry without the pane's server = %v", err)
	}
	if len(ex.ExecCalls) != 0 {
		t.Fatalf("retry used tmux: %v", ex.ExecCalls)
	}
}

// Checkout cleanup keeps the checkout when tmux cannot list its panes, and
// removes it when no tmux server runs.
func TestCheckoutCleanupNeedsThePaneList(t *testing.T) {
	for _, tc := range []struct {
		name, answer string
		kept         bool
	}{
		{name: "tmux fails", answer: "tmux list-panes: exit status 1, output: lost server", kept: true},
		{name: "socket not readable", answer: "tmux list-panes: exit status 1, output: error connecting to /tmp/tmux-1000/default (Permission denied)", kept: true},
		{name: "no tmux server", answer: "tmux list-panes: exit status 1, output: error connecting to /tmp/tmux-1000/default (No such file or directory)"},
		{name: "stale tmux socket", answer: "tmux list-panes: exit status 1, output: error connecting to /tmp/tmux-1000/default (Connection refused)"},
		{name: "no tmux server, older tmux", answer: "tmux list-panes: exit status 1, output: no server running on /tmp/tmux-1000/default"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkout := ownedCheckoutFixture(t)
			ex := tmux.NewFakeExecutor()
			ex.ExecHook = func(args []string) (string, bool, error) {
				if args[0] == "list-panes" {
					return "", true, errors.New(tc.answer)
				}
				return "", false, nil
			}
			var out bytes.Buffer
			agents := &managedPRAgents{executor: ex, out: &out, checkout: checkout, ownedCheckout: true}
			agents.cleanupCheckout(context.Background())
			_, err := os.Stat(checkout)
			if kept := err == nil; kept != tc.kept {
				t.Fatalf("checkout kept = %t, want %t:\n%s", kept, tc.kept, out.String())
			}
			if tc.kept && !strings.Contains(out.String(), "cannot check for panes using it") {
				t.Fatalf("output:\n%s", out.String())
			}
		})
	}
}

// A runner restarted with --observe knows earlier launches in its checkout
// only from their saved records. An unarchived or unreadable one keeps the
// checkout, even when its pane works outside it. A launch without a session
// adapter never archives, so it does not keep the checkout.
func TestRunnerCleanupKeepsCheckoutForSavedLaunches(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	fakeCodexForArchive(t)
	checkout := ownedCheckoutFixture(t)
	ctx := context.Background()
	earlier, _, err := prepareAgentSession(ctx, "codex", checkout, true, "PR #19 ready agent")
	if err != nil {
		t.Fatal(err)
	}
	earlier.Pane, earlier.RunnerPID = "%8", deadPID(t)
	if err := earlier.Fail(errors.New("archive failed")); err != nil {
		t.Fatal(err)
	}
	unsupported, _, err := prepareAgentSession(ctx, "agy", checkout, true, "PR #19 draft agent")
	if err != nil || unsupported.Unsupported == "" {
		t.Fatalf("agy launch = %+v, %v", unsupported, err)
	}
	// A failed launch in another checkout does not keep this one.
	elsewhere, _, err := prepareAgentSession(ctx, "agy", t.TempDir(), true, "PR #20 ready agent")
	if err != nil {
		t.Fatal(err)
	}
	if err := elsewhere.Fail(errors.New("failed")); err != nil {
		t.Fatal(err)
	}
	ex := tmux.NewFakeExecutor()
	ex.ExecResult["list-panes -a -F "+checkoutPanesFormat] = "%8\t/tmp/elsewhere\n"
	cleanup := func() string {
		var out bytes.Buffer
		agents := &managedPRAgents{executor: ex, out: &out, checkout: checkout, ownedCheckout: true}
		agents.cleanupCheckout(ctx)
		return out.String()
	}
	if out := cleanup(); !strings.Contains(out, "launch "+earlier.ID+" has not archived its session") || strings.Contains(out, unsupported.ID) {
		t.Fatalf("checkout not retained for the failed launch:\n%s", out)
	}

	earlier.Status = agentsession.StatusArchived
	if err := earlier.Save(); err != nil {
		t.Fatal(err)
	}
	damaged, _, err := prepareAgentSession(ctx, "codex", t.TempDir(), true, "PR #21 draft agent")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(damaged.Dir(), "record.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out := cleanup(); !strings.Contains(out, "cannot read launch record "+damaged.ID) {
		t.Fatalf("checkout not retained for an unreadable record:\n%s", out)
	}

	if err := os.RemoveAll(damaged.Dir()); err != nil {
		t.Fatal(err)
	}
	if out := cleanup(); func() bool { _, err := os.Stat(checkout); return !os.IsNotExist(err) }() {
		t.Fatalf("checkout kept once every launch in it was archived:\n%s", out)
	}
}

// A launch can fail after tmux started its agent but before its record saved
// the pane. Only the user can say that such an agent stopped.
func TestRetryNeedsConfirmationWithoutRecordedPane(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ctx := context.Background()
	rec, _, err := prepareAgentSession(ctx, "agy", t.TempDir(), false, "PR #23 draft agent")
	if err != nil {
		t.Fatal(err)
	}
	rec.RunnerPID = deadPID(t)
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	ex := tmux.NewFakeExecutor()
	var out bytes.Buffer
	err = retryAgentSessionArchive(ctx, ex, &out, rec.ID, false)
	if err == nil || !strings.Contains(err.Error(), "did not record its tmux pane") ||
		!strings.Contains(err.Error(), "tmux-ai agent-sessions archive "+rec.ID+" --pane-closed") {
		t.Fatalf("retry = %v", err)
	}
	if saved, err := agentsession.Load(rec.ID); err != nil || saved.Status != agentsession.StatusRunning || len(ex.ExecCalls) != 0 {
		t.Fatalf("retry acted without confirmation: %+v, %v, calls %v", saved, err, ex.ExecCalls)
	}
	if err := retryAgentSessionArchive(ctx, ex, &out, rec.ID, true); err != nil && strings.Contains(err.Error(), "did not record its tmux pane") {
		t.Fatalf("confirmed retry = %v", err)
	}
}

// A runner keeps a checkout it took over from an earlier runner, which may
// have kept panes in it that this runner cannot know about.
func TestAdoptedCheckoutIsKept(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	checkout := ownedCheckoutFixture(t)
	var out bytes.Buffer
	agents := &managedPRAgents{executor: tmux.NewFakeExecutor(), out: &out}
	agents.adoptCheckout(checkout, true, 24, 1)
	agents.cleanupCheckout(context.Background())
	if _, err := os.Stat(checkout); err != nil {
		t.Fatalf("adopted checkout removed: %v", err)
	}
	for _, want := range []string{"taken over from an earlier runner", "agent-sessions checkouts (" + shellQuote(checkout) + ")"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output lacks %q:\n%s", want, out.String())
		}
	}
}

// A retry from another process marks the launch archived before it closes
// the pane, and may fail to close it. The runner that kept the pane still
// keeps the checkout, even when the pane works outside it.
func TestRunnerKeepsCheckoutAfterAnotherProcessArchives(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	checkout := ownedCheckoutFixture(t)
	ctx := context.Background()
	rec, _, err := prepareAgentSession(ctx, "agy", checkout, true, "PR #25 ready agent")
	if err != nil {
		t.Fatal(err)
	}
	rec.Pane, rec.Status = "%9", agentsession.StatusArchived
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	ex := tmux.NewFakeExecutor()
	ex.ExecResult["list-panes -a -F "+checkoutPanesFormat] = "%9\t/tmp/elsewhere\n"
	var out bytes.Buffer
	agents := &managedPRAgents{executor: ex, out: &out, checkout: checkout, ownedCheckout: true, pendingArchives: []string{rec.ID}}
	agents.cleanupCheckout(ctx)
	if _, err := os.Stat(checkout); err != nil || !strings.Contains(out.String(), "session archive failed for launch "+rec.ID) ||
		!strings.Contains(out.String(), "agent-sessions checkouts ("+shellQuote(checkout)+")") {
		t.Fatalf("checkout not retained (%v):\n%s", err, out.String())
	}
}

// An OpenCode launch is bound by the session ID it was started with. A failed
// export keeps the pane for a retry, and the retry archives the same session.
func TestFinishPRKeepsOpencodePaneWhenExportFails(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	store := t.TempDir()
	bin := t.TempDir()
	script := fmt.Sprintf(`#!/bin/sh
[ "$1" = --version ] && { echo "opencode v0.0.0-test"; exit 0; }
[ -n "$FAKE_OPENCODE_FAIL" ] && { echo "$FAKE_OPENCODE_FAIL" >&2; exit 1; }
cat %q/"$3".json
`, store)
	if err := os.WriteFile(filepath.Join(bin, "opencode"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_OPENCODE_FAIL", "")
	work := t.TempDir()
	ctx := context.Background()
	rec, args, err := prepareAgentSession(ctx, "opencode --auto", work, false, "Issue #53 issue agent")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Agent != "opencode" || len(args) != 2 || args[0] != "--session" || args[1] != rec.ExpectedID {
		t.Fatalf("record %+v, args %q", rec, args)
	}
	command, err := managedAgentCommand("opencode --auto", args...)
	if err != nil || command != "opencode --auto '--session' "+shellQuote(rec.ExpectedID) {
		t.Fatalf("command = %q, %v", command, err)
	}
	if err := os.WriteFile(filepath.Join(store, rec.ExpectedID+".json"),
		[]byte(`{"info":{"id":"`+rec.ExpectedID+`"},"messages":[{"type":"user","text":"hi"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	launch := rec.ID
	ex, exited := agentPaneExecutor("%4", &launch)
	var out bytes.Buffer
	options := testPRLoopOptions()
	options.ArchiveSessions = true
	agents := &managedPRAgents{executor: ex, options: options, out: &out, checkout: work, panes: map[prPhase]string{issueImplementation: "%4"}}
	if err := agents.bindAgentSession(ctx, rec, "tmux-ai-issue-53-1", "%4"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_OPENCODE_FAIL", "export broke")
	if err := agents.finishPR(ctx); err != nil {
		t.Fatalf("finishPR = %v", err)
	}
	if !*exited || countCalls(ex, "kill-pane", "%4") != 0 {
		t.Fatalf("agent exited %t, kill-pane calls %d", *exited, countCalls(ex, "kill-pane", "%4"))
	}
	for _, want := range []string{"Session archive failed for Issue #53 issue agent, opencode", "export broke", "Kept pane %4", "Retry: tmux-ai agent-sessions archive " + rec.ID} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output lacks %q:\n%s", want, out.String())
		}
	}
	saved, err := agentsession.Load(rec.ID)
	if err != nil || saved.Status != agentsession.StatusFailed {
		t.Fatalf("saved record %+v, %v", saved, err)
	}
	saved.RunnerPID = deadPID(t)
	if err := saved.Save(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_OPENCODE_FAIL", "")
	out.Reset()
	if err := retryAgentSessionArchive(ctx, ex, &out, rec.ID, false); err != nil {
		t.Fatalf("retry = %v\n%s", err, out.String())
	}
	if countCalls(ex, "kill-pane", "%4") != 1 || !strings.Contains(out.String(), "Archived Issue #53 issue agent, opencode") {
		t.Fatalf("kill-pane calls %d:\n%s", countCalls(ex, "kill-pane", "%4"), out.String())
	}
}

// A Pi launch is bound by its own session directory and ID. When Pi has saved
// no session file the pane is kept, and a retry archives it once it exists.
func TestFinishPRKeepsPiPaneWhenNoSessionWasSaved(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "pi"), []byte("#!/bin/sh\n[ \"$1\" = --version ] && { echo \"1.2.3-test\"; exit 0; }\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	work := t.TempDir()
	ctx := context.Background()
	rec, args, err := prepareAgentSession(ctx, "pi --offline", work, false, "Issue #60 issue agent")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Agent != "pi" || len(args) != 4 || args[0] != "--session-dir" || args[2] != "--session-id" || args[3] != rec.ExpectedID {
		t.Fatalf("record %+v, args %q", rec, args)
	}
	launch := rec.ID
	ex, exited := agentPaneExecutor("%4", &launch)
	var out bytes.Buffer
	options := testPRLoopOptions()
	options.ArchiveSessions = true
	agents := &managedPRAgents{executor: ex, options: options, out: &out, checkout: work, panes: map[prPhase]string{issueImplementation: "%4"}}
	if err := agents.bindAgentSession(ctx, rec, "tmux-ai-issue-60-1", "%4"); err != nil {
		t.Fatal(err)
	}
	if err := agents.finishPR(ctx); err != nil {
		t.Fatalf("finishPR = %v", err)
	}
	if !*exited || countCalls(ex, "kill-pane", "%4") != 0 {
		t.Fatalf("agent exited %t, kill-pane calls %d", *exited, countCalls(ex, "kill-pane", "%4"))
	}
	for _, want := range []string{"Session archive failed for Issue #60 issue agent, pi", "saved no session", "Kept pane %4", "Retry: tmux-ai agent-sessions archive " + rec.ID} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output lacks %q:\n%s", want, out.String())
		}
	}
	saved, err := agentsession.Load(rec.ID)
	if err != nil || saved.Status != agentsession.StatusFailed {
		t.Fatalf("saved record %+v, %v", saved, err)
	}
	saved.RunnerPID = deadPID(t)
	if err := saved.Save(); err != nil {
		t.Fatal(err)
	}
	header := `{"type":"session","version":3,"id":"` + rec.ExpectedID + `","cwd":"` + work + `"}` + "\n"
	if err := os.WriteFile(filepath.Join(args[1], "2026-01-01T00-00-00-000Z_"+rec.ExpectedID+".jsonl"), []byte(header), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := retryAgentSessionArchive(ctx, ex, &out, rec.ID, false); err != nil {
		t.Fatalf("retry = %v\n%s", err, out.String())
	}
	if countCalls(ex, "kill-pane", "%4") != 1 || !strings.Contains(out.String(), "Archived Issue #60 issue agent, pi") {
		t.Fatalf("kill-pane calls %d:\n%s", countCalls(ex, "kill-pane", "%4"), out.String())
	}
}

func TestArchiveWaitsForMainTurnAndStablePrompt(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	home, _ := fakeCodexForArchive(t)
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	rec, _, err := prepareAgentSession(ctx, "codex", t.TempDir(), false, "PR #1 ready agent")
	if err != nil {
		t.Fatal(err)
	}
	const id = "019b0000-0000-7000-8000-000000000001"
	writeCodexRollout(t, home, id, rec.WorkDir, time.Now())
	notify := func(thread string) {
		if err := agentsession.RecordEvent(rec.BindingPath(), []byte(fmt.Sprintf(`{"type":"agent-turn-complete","thread-id":%q,"turn-id":"turn-%s"}`, thread, thread))); err != nil {
			t.Fatal(err)
		}
	}
	notify("internal")
	ex, exited := agentPaneExecutor("%1", &rec.ID)
	original := ex.ExecHook
	prompt := ex.Captures["%1"]
	polls := 0
	ex.ExecHook = func(args []string) (string, bool, error) {
		if args[0] == "display-message" && args[4] == paneStateFormat && !*exited {
			polls++
			switch polls {
			case 2:
				ex.Captures["%1"] = "Working (esc to interrupt)"
			case 3:
				ex.Captures["%1"] = prompt
			case 5:
				notify(id)
			}
		}
		if args[0] == "send-keys" && polls < 6 {
			t.Fatalf("premature exit at poll %d", polls)
		}
		return original(args)
	}
	if err := archiveLaunch(ctx, ex, rec, "%1"); err != nil {
		t.Fatal(err)
	}
	if !*exited || countCalls(ex, "send-keys", "%1") != 2 {
		t.Fatalf("unexpected exit sequence %v", ex.ExecCalls)
	}
}
