package cmd

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/llmore/tmux-ai/internal/tmux"
)

// TestLiveDraftReminderPreservesUnsentComposerText checks, against a real tmux
// server and a repainting fake agent, that the guarded Draft reminder never
// submits text that was already waiting in the agent's composer. Run it with
// TMUXAI_LIVE_TMUX=1 go test ./cmd/ -run TestLiveDraftReminder.
func TestLiveDraftReminderPreservesUnsentComposerText(t *testing.T) {
	for _, tc := range []struct {
		name    string
		pending string
	}{
		{"empty composer receives the reminder", ""},
		{"unsent text blocks the reminder", "half typed answer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ex, pane := livePaneStaticFooter(t)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if tc.pending != "" {
				if _, err := ex.Exec("send-keys", "-t", pane, "-l", tc.pending); err != nil {
					t.Fatal(err)
				}
				time.Sleep(600 * time.Millisecond)
			}
			pidText, err := ex.Exec("display-message", "-p", "-t", pane, "#{pane_pid}")
			if err != nil {
				t.Fatal(err)
			}
			pid, err := strconv.Atoi(strings.TrimSpace(pidText))
			if err != nil {
				t.Fatal(err)
			}
			command, err := ex.Exec("display-message", "-p", "-t", pane, "#{pane_current_command}")
			if err != nil {
				t.Fatal(err)
			}
			guard := prPaneGuard{pid: pid, command: strings.TrimSpace(command)}
			original, err := ex.ExecContext(ctx, "capture-pane", "-p", "-e", "-J", "-t", pane)
			if err != nil {
				t.Fatal(err)
			}
			const reminder = "REMINDER: finish the Draft task"
			err = submitDraftReminder(ctx, ex, pane, original, reminder, 500*time.Millisecond, guard,
				func(context.Context) (prPaneGuard, error) { return guard, nil })
			time.Sleep(700 * time.Millisecond)
			screen, capErr := ex.Exec("capture-pane", "-p", "-J", "-t", pane)
			if capErr != nil {
				t.Fatal(capErr)
			}
			if tc.pending == "" {
				if err != nil {
					t.Fatalf("reminder into an empty composer failed: %v", err)
				}
				if !strings.Contains(screen, "user: "+reminder) {
					t.Fatalf("reminder was not submitted:\n%s", screen)
				}
				return
			}
			if err == nil {
				t.Fatalf("reminder was sent over unsent composer text:\n%s", screen)
			}
			if !strings.Contains(err.Error(), "composer") {
				t.Fatalf("reminder was refused for the wrong reason: %v", err)
			}
			if strings.Contains(screen, "user:") {
				t.Fatalf("composer text was submitted:\n%s", screen)
			}
			if !strings.Contains(screen, tc.pending) || strings.Contains(screen, reminder) {
				t.Fatalf("composer was altered:\n%s", screen)
			}
			inputOff, inputErr := ex.Exec("display-message", "-p", "-t", pane, "#{pane_input_off}")
			if inputErr != nil {
				t.Fatal(inputErr)
			}
			if strings.TrimSpace(inputOff) != "0" {
				t.Fatalf("pane input remained disabled after refused reminder: pane_input_off=%q", strings.TrimSpace(inputOff))
			}
		})
	}
}

// livePaneStaticFooter starts the fake agent with a constant footer and a framed composer with a faint placeholder, as Claude and Codex draw it. The
// reminder compares two styled captures byte for byte, so an elapsed-time
// footer would make an idle agent look like a changing screen.
func livePaneStaticFooter(t *testing.T) (tmux.Executor, string) {
	t.Helper()
	if os.Getenv("TMUXAI_LIVE_TMUX") != "1" {
		t.Skip("set TMUXAI_LIVE_TMUX=1 to run the live tmux delivery tests")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is required for the fake agent TUI")
	}
	script := fakeAgentScript
	for _, edit := range [][2]string{
		{`"  %ds - esc to interrupt" % int(time.time() - start)`, `"  idle"`},
		{`transcript[-4:] + ["> " + composer[-60:]]`,
			`transcript[-2:] + ["─" * 40, "❯ " + (composer[-60:] or "\x1b[2mAsk anything\x1b[0m"), "─" * 40]`},
	} {
		if !strings.Contains(script, edit[0]) {
			t.Fatalf("fake agent changed; update livePaneStaticFooter: %q", edit[0])
		}
		script = strings.Replace(script, edit[0], edit[1], 1)
	}
	path := filepath.Join(t.TempDir(), "fake_agent.py")
	if err := os.WriteFile(path, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	session := fmt.Sprintf("tmuxai-live-reminder-%d-%s", os.Getpid(), strings.ReplaceAll(t.Name(), "/", "-"))
	ex := tmux.NewExecutor()
	_, _ = ex.Exec("kill-session", "-t", "="+session)
	if _, err := ex.Exec("new-session", "-d", "-s", session, "-x", "80", "-y", "12", "python3 "+path+" submit"); err != nil {
		t.Fatalf("new-session: %v", err)
	}
	t.Cleanup(func() { _, _ = ex.Exec("kill-session", "-t", "="+session) })
	time.Sleep(time.Second)
	target, err := ex.ResolveTarget(session)
	if err != nil {
		t.Fatal(err)
	}
	return ex, target
}
