package cmd

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/llmore/tmux-ai/internal/tmux"
)

// These tests check prompt delivery against a real tmux server and a real
// repainting TUI, because that is the only place the assumption underneath the
// detection can be checked: that an unsubmitted prompt is distinguishable from
// a working agent in what tmux actually captures. They are opt-in — they need a
// tmux server, python3, and about a minute — so run them with
// TMUXAI_LIVE_TMUX=1 go test ./cmd/ -run TestLiveDelivery.
//
// fakeAgentScript stands in for a coding-agent TUI: it repaints an elapsed-time
// footer forever, and its submit behaviour is selectable. In "silent" mode it
// reads input without ever displaying it, which is the one shape of pane the
// paste check cannot clear — see the test that pins that behaviour.
const fakeAgentScript = `
import os, sys, termios, time, tty

mode = sys.argv[1]
fd = sys.stdin.fileno()
old = termios.tcgetattr(fd)
tty.setraw(fd)
os.set_blocking(fd, False)

composer, transcript, submits = "", [], 0
start = time.time()
try:
    while True:
        buf = sys.stdin.buffer.read()
        if buf:
            for byte in buf:
                ch = chr(byte)
                if ch in ("\r", "\n"):
                    submits += 1
                    accept = mode == "submit" or (mode == "swallow-once" and submits > 1)
                    if accept and composer.strip():
                        transcript.append("user: " + composer.strip()[:60])
                        transcript.append("assistant: working on it")
                        composer = ""
                    continue
                if ch == "\x1b":
                    continue
                composer += ch
        if mode == "silent":
            rows = [""]
        else:
            rows = transcript[-4:] + ["> " + composer[-60:]]
        while len(rows) < 6:
            rows.insert(0, "")
        rows.append("  %ds elapsed" % int(time.time() - start))
        sys.stdout.write("\x1b[H\x1b[J" + "\r\n".join(rows))
        sys.stdout.flush()
        time.sleep(0.2)
except Exception:
    pass
finally:
    termios.tcsetattr(fd, termios.TCSADRAIN, old)
`

func livePane(t *testing.T, mode string) (tmux.Executor, string) {
	t.Helper()
	if os.Getenv("TMUXAI_LIVE_TMUX") != "1" {
		t.Skip("set TMUXAI_LIVE_TMUX=1 to run the live tmux delivery tests")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is required for the fake agent TUI")
	}
	script := filepath.Join(t.TempDir(), "fake_agent.py")
	if err := os.WriteFile(script, []byte(fakeAgentScript), 0o600); err != nil {
		t.Fatalf("write fake agent: %v", err)
	}
	session := "tmuxai-live-" + mode + "-" + filepath.Base(filepath.Dir(filepath.Dir(script)))
	// The fake TUI consumes its raw PTY input on a 200ms repaint cadence. A
	// tiny inter-chunk delay keeps this stress test focused on tmux buffer
	// isolation instead of overflowing that deliberately simple stand-in's
	// input queue; the two panes still paste concurrently.
	ex := tmux.NewExecutorWithOptions(tmux.Options{PasteChunkRunes: 500, PasteChunkDelay: 5 * time.Millisecond})
	if _, err := ex.Exec("new-session", "-d", "-s", session, "-x", "80", "-y", "12", "python3 "+script+" "+mode); err != nil {
		t.Fatalf("new-session: %v", err)
	}
	t.Cleanup(func() { _, _ = ex.Exec("kill-session", "-t", session) })
	// Let the TUI paint its first frames so the pending capture is a settled one.
	time.Sleep(time.Second)
	target, err := ex.ResolveTarget(session)
	if err != nil {
		t.Fatalf("resolve %s: %v", session, err)
	}
	return ex, target
}

func TestLiveDeliveryReset(t *testing.T) {
	for _, mode := range []string{"submit", "silent", "swallow-once"} {
		t.Run(mode, func(t *testing.T) {
			ex, pane := livePane(t, mode)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			err := resetPRPane(ctx, ex, pane, prLoopOptions{PollInterval: 100 * time.Millisecond, PhaseTimeout: 3 * time.Second}, io.Discard)
			screen, _ := ex.CaptureScreenClean(pane)
			switch mode {
			case "submit":
				if err != nil || !strings.Contains(screen, "user: /new") {
					t.Fatalf("reset failed: %v, screen %q", err, screen)
				}
			case "silent":
				if err == nil || !strings.Contains(err.Error(), "show /new") {
					t.Fatalf("expected paste timeout, got %v", err)
				}
			case "swallow-once":
				if err == nil || !strings.Contains(err.Error(), "finish /new") || !prNewInput.MatchString(screen) {
					t.Fatalf("expected pending command without retry, got %v, screen %q", err, screen)
				}
			}
		})
	}
}

func TestLiveDeliveryConcurrentNamedBuffers(t *testing.T) {
	firstExecutor, first := livePane(t, "submit")
	secondExecutor, second := livePane(t, "alternate")
	firstNonce := "TMUXAI-LIVE-FIRST-UNIQUE"
	secondNonce := "TMUXAI-LIVE-SECOND-UNIQUE"
	firstPayload := strings.Repeat("a", 64*1024) + "\n" + firstNonce
	secondPayload := strings.Repeat("b", 64*1024) + "\n" + secondNonce
	var wg sync.WaitGroup
	var firstErr, secondErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		firstErr = firstExecutor.SendTextContext(context.Background(), first, firstPayload)
	}()
	go func() {
		defer wg.Done()
		secondErr = secondExecutor.SendTextContext(context.Background(), second, secondPayload)
	}()
	wg.Wait()
	if firstErr != nil || secondErr != nil {
		t.Fatalf("concurrent paste errors: first=%v second=%v", firstErr, secondErr)
	}
	time.Sleep(time.Second)
	firstScreen, err := firstExecutor.CaptureScreenClean(first)
	if err != nil {
		t.Fatal(err)
	}
	secondScreen, err := secondExecutor.CaptureScreenClean(second)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(firstScreen, firstNonce) || strings.Contains(firstScreen, secondNonce) {
		t.Fatalf("first pane received crossed payload:\n%s", firstScreen)
	}
	if !strings.Contains(secondScreen, secondNonce) || strings.Contains(secondScreen, firstNonce) {
		t.Fatalf("second pane received crossed payload:\n%s", secondScreen)
	}
	buffers, err := firstExecutor.Exec("list-buffers", "-F", "#{buffer_name}")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buffers, "tmux-ai-") {
		t.Fatalf("named buffers were not removed: %q", buffers)
	}
}
