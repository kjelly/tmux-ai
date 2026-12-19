package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/llmore/tmux-ai/internal/agentsession"
	"github.com/llmore/tmux-ai/internal/tmux"
)

// TestLiveAgentSessionArchive runs real coding agents in tmux. It is skipped
// unless TMUX_AI_LIVE_AGENTS names them, for example "claude,codex". Each
// agent costs a few short model turns.
//
//	TMUX_AI_LIVE_AGENTS=claude,codex TMUX_AI_LIVE_WORKDIR=$PWD \
//	  go test ./cmd -run TestLiveAgentSessionArchive -v -timeout 30m
//
// TMUX_AI_LIVE_WORKDIR must be a checkout the agents already trust. The
// isolated scenario clones it under TMUX_AI_LIVE_ISOLATED_PARENT (default: the
// parent of the workdir) and accepts Codex's trust prompt for that clone.
func TestLiveAgentSessionArchive(t *testing.T) {
	agents := strings.FieldsFunc(os.Getenv("TMUX_AI_LIVE_AGENTS"), func(r rune) bool { return r == ',' || r == ' ' })
	if len(agents) == 0 {
		t.Skip("set TMUX_AI_LIVE_AGENTS to run real agents")
	}
	workdir := os.Getenv("TMUX_AI_LIVE_WORKDIR")
	if workdir == "" {
		t.Fatal("set TMUX_AI_LIVE_WORKDIR to a checkout the agents trust")
	}
	binary := filepath.Join(t.TempDir(), "tmux-ai")
	build := exec.Command("go", "build", "-o", binary, "..")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build tmux-ai: %v\n%s", err, out)
	}
	previous := agentSessionRecorder
	agentSessionRecorder = func() (string, error) { return binary, nil }
	t.Cleanup(func() { agentSessionRecorder = previous })
	state := os.Getenv("TMUX_AI_LIVE_STATE")
	if state == "" {
		state = t.TempDir()
	}
	t.Setenv("XDG_STATE_HOME", state)
	for _, agent := range agents {
		t.Run(agent+"/parallel", func(t *testing.T) { liveParallelArchive(t, agent, workdir) })
		t.Run(agent+"/isolated", func(t *testing.T) { liveIsolatedArchive(t, agent, workdir, binary) })
	}
}

func liveOptions() prLoopOptions {
	options := testPRLoopOptions()
	options.ArchiveSessions, options.GenericPrompts = true, true
	options.AgentStartTimeout, options.PhaseTimeout = 2*time.Minute, 5*time.Minute
	return options
}

// liveReply matches the agent's reply to livePrompt. Models sometimes put a
// space between the word and the token despite the prompt.
func liveReply(token string) *regexp.Regexp {
	return regexp.MustCompile(`PONG\s?` + regexp.QuoteMeta(token))
}

func livePrompt(token string) string {
	return fmt.Sprintf("Reply with exactly the word PONG followed by %s, with no space, and do not run any tools.", token)
}

// liveAsk types a prompt and waits until the agent replies and returns to
// its prompt.
func liveAsk(t *testing.T, ex tmux.Executor, pane, token string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	send := func() {
		if _, err := ex.ExecContext(ctx, "send-keys", "-t", pane, "-l", livePrompt(token)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		if _, err := ex.ExecContext(ctx, "send-keys", "-t", pane, "Enter"); err != nil {
			t.Fatal(err)
		}
	}
	send()
	reply := liveReply(token)
	for polls := 0; ctx.Err() == nil; polls++ {
		screen, _ := ex.CaptureScreenCleanContext(ctx, pane)
		if len(reply.FindAllString(screen, -1)) > len(reply.FindAllString(livePrompt(token), -1)) && managedPRStartupReady(screen) {
			return
		}
		// An agent that was still starting can drop the typed prompt, or keep
		// it in the input box and drop the Enter. Enter on an empty input box
		// does nothing, so it is safe to repeat while the agent is idle.
		if polls%15 == 14 {
			switch {
			case !strings.Contains(screen, token):
				send()
			case !strings.Contains(screen, "esc to interrupt"):
				if _, err := ex.ExecContext(ctx, "send-keys", "-t", pane, "Enter"); err != nil {
					t.Fatal(err)
				}
			}
		}
		time.Sleep(time.Second)
	}
	screen, _ := ex.CaptureScreenCleanContext(context.Background(), pane)
	t.Fatalf("no reply %s in pane %s:\n%s", reply, pane, screen)
}

func liveLaunch(t *testing.T, agent, checkout string, owned bool, number int, out *bytes.Buffer) (*managedPRAgents, string) {
	t.Helper()
	a := &managedPRAgents{executor: tmux.NewExecutor(), options: liveOptions(), out: out, checkout: checkout, ownedCheckout: owned}
	pane, err := a.launchAgent(context.Background(), number, issueImplementation, agent)
	if err != nil {
		t.Fatalf("launch %s: %v\n%s", agent, err, out.String())
	}
	t.Cleanup(func() {
		if a.panes != nil {
			_ = killPRPane(context.Background(), a.executor, pane)
		}
	})
	return a, pane
}

func liveCheckArchived(t *testing.T, rec *agentsession.Record, token string) {
	t.Helper()
	if rec.Status != agentsession.StatusArchived || len(rec.Sessions) != 1 || rec.Sessions[0].Archive == nil {
		t.Fatalf("record %s = %+v", rec.ID, rec)
	}
	turn, err := agentsession.LastTurn(rec.Agent, rec.Sessions[0].Archive.Location)
	if err != nil || !strings.Contains(turn.User, token) || !liveReply(token).MatchString(turn.Assistant) {
		t.Fatalf("last turn of %s = %+v, %v", rec.ID, turn, err)
	}
}

// liveUserSessionKept reports whether the user's own session, found by its
// token, is still in the agent's active storage.
func liveUserSessionKept(t *testing.T, agent, token string) bool {
	t.Helper()
	var pattern string
	switch agent {
	case "opencode":
		// OpenCode keeps sessions in its own database; ask it.
		list, err := exec.Command("opencode", "session", "list").Output()
		if err != nil {
			t.Fatalf("opencode session list: %v", err)
		}
		for _, line := range strings.Split(string(list), "\n") {
			id, _, _ := strings.Cut(line, "\t")
			if data, err := exec.Command("opencode", "session", "export", strings.TrimSpace(id)).Output(); err == nil && liveReply(token).Match(data) {
				return true
			}
		}
		return false
	case "claude":
		home, _ := os.UserHomeDir()
		pattern = filepath.Join(home, ".claude", "projects", "*", "*.jsonl")
	case "codex":
		home, _ := os.UserHomeDir()
		pattern = filepath.Join(home, ".codex", "sessions", "*", "*", "*", "rollout-*.jsonl")
	case "pi":
		// Pi's default store; the launches under test use their own directory.
		home, _ := os.UserHomeDir()
		pattern = filepath.Join(home, ".pi", "agent", "sessions", "*", "*.jsonl")
	}
	matches, _ := filepath.Glob(pattern)
	cutoff := time.Now().Add(-30 * time.Minute)
	for _, path := range matches {
		if info, err := os.Stat(path); err != nil || info.ModTime().Before(cutoff) {
			continue
		}
		if data, err := os.ReadFile(path); err == nil && liveReply(token).Match(data) {
			return true
		}
	}
	return false
}

func liveParallelArchive(t *testing.T, agent, workdir string) {
	ex := tmux.NewExecutor()
	suffix := fmt.Sprintf("%d", time.Now().UnixNano()%1_000_000)
	// A session the user opened, in the same directory, with the same agent.
	user := "tmux-ai-live-user-" + suffix
	if _, err := ex.Exec("new-session", "-d", "-s", user, "-x", "200", "-y", "50", "-c", workdir, "--", agent); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = ex.Exec("kill-session", "-t", "="+user) })
	userPane, err := ex.Exec("display-message", "-p", "-t", "="+user+":", "#{pane_id}")
	if err != nil {
		t.Fatal(err)
	}
	userPane = strings.TrimSpace(userPane)

	var outs [2]bytes.Buffer
	var managed [2]*managedPRAgents
	var panes [2]string
	var wg sync.WaitGroup
	for i := range managed {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			managed[i], panes[i] = liveLaunch(t, agent, workdir, false, 9000+i, &outs[i])
		}(i)
	}
	wg.Wait()
	if t.Failed() {
		return
	}
	waitStartup(t, ex, userPane)
	// Digits only: models tend to drop a letter prefix glued to PONG.
	tokens := [2]string{suffix + "1", suffix + "2"}
	userToken := suffix + "3"
	var asks sync.WaitGroup
	for i := range managed {
		asks.Add(1)
		go func(i int) { defer asks.Done(); liveAsk(t, ex, panes[i], tokens[i]) }(i)
	}
	asks.Add(1)
	go func() { defer asks.Done(); liveAsk(t, ex, userPane, userToken) }()
	asks.Wait()
	if t.Failed() {
		return
	}
	for i := range managed {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			managed[i].activePane = panes[i]
			if err := managed[i].finishPR(context.Background()); err != nil {
				t.Errorf("finishPR: %v", err)
			}
		}(i)
	}
	wg.Wait()
	ids := map[string]bool{}
	for i := range managed {
		t.Logf("runner %d output:\n%s", i, outs[i].String())
		if livePaneExists(ex, panes[i]) {
			t.Errorf("pane %s still open after archive", panes[i])
		}
		rec, err := agentsession.Load(liveLaunchID(t, &outs[i]))
		if err != nil {
			t.Fatal(err)
		}
		liveCheckArchived(t, rec, tokens[i])
		ids[rec.Sessions[0].ID] = true
	}
	if len(ids) != 2 {
		t.Fatalf("parallel launches archived the same session: %v", ids)
	}
	if !livePaneExists(ex, userPane) {
		t.Fatalf("user's pane %s was closed", userPane)
	}
	if !liveUserSessionKept(t, agent, userToken) {
		t.Fatalf("user's %s session was archived or moved", agent)
	}
}

func livePaneExists(ex tmux.Executor, pane string) bool {
	id, err := ex.Exec("display-message", "-p", "-t", pane, "#{pane_id}")
	return err == nil && strings.TrimSpace(id) == pane
}

func waitStartup(t *testing.T, ex tmux.Executor, pane string) {
	t.Helper()
	a := &managedPRAgents{executor: ex, options: liveOptions()}
	if err := a.waitForStartup(context.Background(), pane); err != nil {
		t.Fatal(err)
	}
}

func liveLaunchID(t *testing.T, out *bytes.Buffer) string {
	t.Helper()
	const marker = "tmux-ai agent-sessions resume "
	text := out.String()
	i := strings.Index(text, marker)
	if i < 0 {
		t.Fatalf("no resume entry in output:\n%s", text)
	}
	id, _, _ := strings.Cut(text[i+len(marker):], "\n")
	return strings.TrimSpace(id)
}

// acceptCloneTrust answers the agent's folder trust prompt for panes running
// in the test's own clone.
func acceptCloneTrust(ctx context.Context, ex tmux.Executor, clone string) {
	for ctx.Err() == nil {
		list, _ := ex.ExecContext(ctx, "list-panes", "-a", "-F", "#{pane_id}\t#{pane_current_path}")
		for _, line := range strings.Split(list, "\n") {
			pane, path, ok := strings.Cut(line, "\t")
			if !ok || path != clone {
				continue
			}
			screen, _ := ex.CaptureScreenCleanContext(ctx, pane)
			switch {
			case strings.Contains(screen, "Trust this folder?") && strings.Contains(screen, "Trust and continue"):
				_, _ = ex.ExecContext(ctx, "send-keys", "-t", pane, "Enter") // Codex
			case strings.Contains(screen, "Trust project folder?") && strings.Contains(screen, "Trust (this session only)"):
				// Pi: choose "Trust (this session only)", two rows below the
				// default, so the clone is not trusted for later runs.
				key := "Down"
				for _, line := range strings.Split(screen, "\n") {
					if strings.Contains(line, "→") && strings.Contains(line, "this session only") {
						key = "Enter"
					}
				}
				_, _ = ex.ExecContext(ctx, "send-keys", "-t", pane, key)
			case strings.Contains(screen, "Yes, I trust this folder"):
				// Claude Code: move the selection to the Yes choice first.
				key := "Down"
				for _, line := range strings.Split(screen, "\n") {
					if strings.Contains(line, "❯") && strings.Contains(line, "Yes, I trust") {
						key = "Enter"
					}
				}
				_, _ = ex.ExecContext(ctx, "send-keys", "-t", pane, key)
			}
		}
		time.Sleep(time.Second)
	}
}

func liveIsolatedArchive(t *testing.T, agent, workdir, binary string) {
	parent := os.Getenv("TMUX_AI_LIVE_ISOLATED_PARENT")
	if parent == "" {
		parent = filepath.Dir(workdir)
	}
	clone, err := os.MkdirTemp(parent, ".tmux-ai-live-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(clone) })
	if out, err := exec.Command("git", "clone", "-q", workdir, clone).CombinedOutput(); err != nil {
		t.Fatalf("clone: %v\n%s", err, out)
	}
	ex := tmux.NewExecutor()
	ctx, stop := context.WithCancel(context.Background())
	var out bytes.Buffer
	// A first launch in a new clone shows the folder trust prompt. Startup must
	// report it for manual confirmation and keep the pane, never treat Claude
	// Code's trust menu or Codex's early input prompt as ready.
	a := &managedPRAgents{executor: ex, options: liveOptions(), out: &out, checkout: clone, ownedCheckout: true}
	pane, err := a.launchAgent(context.Background(), 9100, issueImplementation, agent)
	if err == nil {
		t.Logf("%s did not ask to trust the new clone; the manual-confirmation case was not exercised", agent)
	} else if !errors.Is(err, errPRAgentNeedsConfirmation) {
		t.Fatalf("launch %s: %v\n%s", agent, err, out.String())
	} else if pane = a.panes[issueImplementation]; !livePaneExists(ex, pane) {
		t.Fatalf("pane %s was not kept after the trust prompt", pane)
	}
	t.Cleanup(func() { _ = killPRPane(context.Background(), ex, pane) })
	go acceptCloneTrust(ctx, ex, clone)
	// After the trust prompt is answered, startup completes on a stable prompt.
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(time.Second) {
		err := a.waitForStartup(context.Background(), pane)
		if err == nil {
			break
		}
		if !errors.Is(err, errPRAgentNeedsConfirmation) || time.Now().After(deadline) {
			t.Fatalf("agent did not start in the clone: %v", err)
		}
	}
	stop()
	token := fmt.Sprintf("%d4", time.Now().UnixNano()%1_000_000)
	liveAsk(t, ex, pane, token)
	a.activePane = pane
	if err := a.finishPR(context.Background()); err != nil {
		t.Fatal(err)
	}
	a.cleanupCheckout(context.Background())
	t.Logf("runner output:\n%s", out.String())
	if _, err := os.Stat(clone); !os.IsNotExist(err) {
		t.Fatalf("isolated checkout not removed after archive: %v", err)
	}
	id := liveLaunchID(t, &out)
	rec, err := agentsession.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	liveCheckArchived(t, rec, token)

	// The removed checkout no longer blocks viewing or resuming.
	show, err := exec.Command(binary, "agent-sessions", "show", id, "--last-turn").CombinedOutput()
	if err != nil || !liveReply(token).Match(show) {
		t.Fatalf("show: %v\n%s", err, show)
	}
	resumeSession := "tmux-ai-live-resume-" + token
	if _, err := ex.Exec("new-session", "-d", "-s", resumeSession, "-x", "200", "-y", "50", "-c", workdir,
		"-e", "XDG_STATE_HOME="+os.Getenv("XDG_STATE_HOME"), "--", binary, "agent-sessions", "resume", id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = ex.Exec("kill-session", "-t", "="+resumeSession) })
	resumePane, err := ex.Exec("display-message", "-p", "-t", "="+resumeSession+":", "#{pane_id}")
	if err != nil {
		t.Fatal(err)
	}
	resumePane = strings.TrimSpace(resumePane)
	deadline := time.Now().Add(2 * time.Minute)
	for {
		screen, _ := ex.CaptureScreenClean(resumePane)
		if liveReply(token).MatchString(screen) && managedPRStartupReady(screen) {
			break
		}
		if strings.Contains(screen, "Session cwd does not exist") && strings.Contains(screen, "→ Continue in") {
			// Pi asks how to open a session whose directory is gone; the
			// default choice continues the same session in the current one.
			_, _ = ex.Exec("send-keys", "-t", resumePane, "Enter")
		}
		if time.Now().After(deadline) {
			t.Fatalf("resumed %s session does not show the last turn:\n%s", agent, screen)
		}
		time.Sleep(time.Second)
	}
	// Close the resumed agent and archive the session again.
	if err := stopManagedAgent(context.Background(), ex, resumePane, tmuxServer{}, agentsession.Lookup(agent).ExitCommand(), nil); err != nil {
		t.Fatal(err)
	}
	if agent == "codex" {
		if out, err := exec.Command("codex", "archive", rec.Sessions[0].ID).CombinedOutput(); err != nil {
			t.Fatalf("archive resumed thread: %v\n%s", err, out)
		}
	}
}
