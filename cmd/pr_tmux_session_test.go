package cmd

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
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
	name, err := prTmuxSessionName("https://github.com/Owner/Repo/pull/17", 17)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		url  string
		same bool
	}{
		{"https://github.com/owner/repo/pull/17", true},
		{"https://github.com/other/repo/pull/17", false},
		{"https://github.example.com/owner/repo/pull/17", false},
	} {
		got, err := prTmuxSessionName(test.url, 17)
		if err != nil || (got == name) != test.same {
			t.Errorf("session for %s = %q, same as %q wanted %v, err = %v", test.url, got, name, test.same, err)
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
	name, err := prTmuxSessionName(prURL, 17)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ex.ExecContext(ctx, "new-session", "-d", "-s", name+"-eink", "-t", session); err != nil {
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
