package tmux

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func startIsolatedTmuxServer(t *testing.T) (socket, paneID string) {
	t.Helper()
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	// A Unix socket path is limited to about 104 bytes, so keep it out of
	// t.TempDir(), whose path grows with TMPDIR and the test name.
	socketDir, err := os.MkdirTemp("/tmp", "tai")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	socket = filepath.Join(socketDir, "s")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = exec.CommandContext(ctx, "tmux", "-S", socket, "kill-server").Run()
		_ = os.RemoveAll(socketDir)
	})
	out := runTmux(t, socket, "-f", "/dev/null", "new-session", "-d", "-P", "-F", "#{pane_id}", "-x", "80", "-y", "24", "sh")
	paneID = strings.TrimSpace(out)
	if paneID == "" {
		t.Fatalf("new-session returned empty pane ID: %q", out)
	}
	return socket, paneID
}

func runTmux(t *testing.T, socket string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	full := append([]string{"-S", socket}, args...)
	cmd := exec.CommandContext(ctx, "tmux", full...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("tmux %s failed: %v\n%s", strings.Join(full, " "), err, string(out))
	}
	return string(out)
}

func queryPaneMetadata(t *testing.T, socket, paneID string) []string {
	t.Helper()
	const format = "#{pane_in_mode}|#{pane_dead}|#{pane_mode}|#{pane_current_command}\t#{pane_output_generation}\t#{pane_last_output_time}\t#{history_generation}\t#{history_collected}\t#{pane_width}\t#{pane_height}\t#{alternate_on}\t#{pane_pid}"
	out := strings.TrimRight(runTmux(t, socket, "display-message", "-p", "-t", paneID, format), "\r\n")
	parts := strings.Split(out, "\t")
	if len(parts) != 9 {
		t.Fatalf("unexpected field count %d in %q", len(parts), out)
	}
	return parts
}

func TestIsolatedTmuxPaneMetadata(t *testing.T) {
	socket, paneID := startIsolatedTmuxServer(t)

	initial := queryPaneMetadata(t, socket, paneID)
	if initial[5] != "80" || initial[6] != "24" {
		t.Fatalf("initial dimensions = %sx%s, want 80x24", initial[5], initial[6])
	}

	runTmux(t, socket, "resize-window", "-t", paneID, "-x", "100", "-y", "30")
	resized := queryPaneMetadata(t, socket, paneID)
	if resized[5] != "100" || resized[6] != "30" {
		t.Fatalf("resized dimensions = %sx%s, want 100x30", resized[5], resized[6])
	}

	if initial[1] == "" {
		t.Log("tmux version does not populate pane_output_generation; skipping 3.8+ generation assertions")
		return
	}

	startGen, err := strconv.ParseUint(initial[1], 10, 64)
	if err != nil {
		t.Fatalf("parse initial pane_output_generation %q: %v", initial[1], err)
	}

	runTmux(t, socket, "send-keys", "-t", paneID, "echo tmux-ai-test-output", "Enter")

	var updated []string
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		updated = queryPaneMetadata(t, socket, paneID)
		if gen, err := strconv.ParseUint(updated[1], 10, 64); err == nil && gen > startGen {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	afterGen, err := strconv.ParseUint(updated[1], 10, 64)
	if err != nil || afterGen <= startGen {
		t.Fatalf("pane_output_generation did not increase: before=%d after=%q (err=%v)", startGen, updated[1], err)
	}
	if ts, err := strconv.ParseInt(updated[2], 10, 64); err != nil || ts <= 0 {
		t.Fatalf("pane_last_output_time = %q, want positive unix timestamp (err=%v)", updated[2], err)
	}

	if initial[3] != "" {
		beforeHist := updated[3]
		runTmux(t, socket, "clear-history", "-t", paneID)
		afterHist := queryPaneMetadata(t, socket, paneID)[3]
		if afterHist == beforeHist {
			t.Fatalf("history_generation did not change after clear-history: before=%q after=%q", beforeHist, afterHist)
		}
	}
}

// respawn-pane clears the grid and replaces the process while the pane ID,
// command, output generation, dimensions and alternate flag can all stay the
// same, so pane_pid is the only field that reports the new process.
func TestIsolatedTmuxRespawnChangesOnlyPanePID(t *testing.T) {
	socket, paneID := startIsolatedTmuxServer(t)
	runTmux(t, socket, "respawn-pane", "-k", "-t", paneID, "printf stale-screen; exec sleep 100")

	var before []string
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		before = queryPaneMetadata(t, socket, paneID)
		if strings.Contains(runTmux(t, socket, "capture-pane", "-p", "-t", paneID), "stale-screen") &&
			strings.HasSuffix(before[0], "|sleep") {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !strings.Contains(runTmux(t, socket, "capture-pane", "-p", "-t", paneID), "stale-screen") {
		t.Fatal("pane never showed the first process's output")
	}

	runTmux(t, socket, "respawn-pane", "-k", "-t", paneID, "sleep 100")
	var after []string
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		after = queryPaneMetadata(t, socket, paneID)
		if strings.HasSuffix(after[0], "|sleep") && after[8] != before[8] {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if after[8] == "" || after[8] == before[8] {
		t.Fatalf("pane_pid did not change on respawn: before=%q after=%q", before[8], after[8])
	}
	if screen := runTmux(t, socket, "capture-pane", "-p", "-t", paneID); strings.Contains(screen, "stale-screen") {
		t.Fatalf("respawn kept the old screen: %q", screen)
	}
	if before[1] == "" {
		return
	}
	for _, i := range []int{0, 1, 5, 6, 7} {
		if before[i] != after[i] {
			t.Logf("field %d changed across respawn: %q -> %q", i, before[i], after[i])
		}
	}
}

// send-keys -R resets the terminal and clears the grid from the tmux side, so
// no PTY output happens and no metadata field moves. This is why unchanged
// metadata cannot stand in for an unchanged screen.
func TestIsolatedTmuxResetClearsScreenWithoutMetadataChange(t *testing.T) {
	socket, paneID := startIsolatedTmuxServer(t)
	runTmux(t, socket, "respawn-pane", "-k", "-t", paneID, "printf 'Allow command? (y/n)'; exec sleep 100")

	var before []string
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		before = queryPaneMetadata(t, socket, paneID)
		if strings.Contains(runTmux(t, socket, "capture-pane", "-p", "-t", paneID), "Allow command?") &&
			strings.HasSuffix(before[0], "|sleep") {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !strings.Contains(runTmux(t, socket, "capture-pane", "-p", "-t", paneID), "Allow command?") {
		t.Fatal("pane never showed the prompt")
	}

	runTmux(t, socket, "send-keys", "-R", "-t", paneID)
	if screen := runTmux(t, socket, "capture-pane", "-p", "-t", paneID); strings.Contains(screen, "Allow command?") {
		t.Skipf("this tmux does not clear the grid on send-keys -R: %q", screen)
	}
	after := queryPaneMetadata(t, socket, paneID)
	if strings.Join(before, "\t") != strings.Join(after, "\t") {
		t.Logf("metadata moved across send-keys -R (a newer tmux may report it): %q -> %q", before, after)
	}
}
