package cmd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/llmore/tmux-ai/internal/tmux"
)

func TestLoopPaneGuard(t *testing.T) {
	const pinned = "/tmp/s\t1700000000\t100"
	pins := map[string]string{"%1": pinned}
	for _, tc := range []struct {
		name      string
		args      []string
		identity  string
		queryErr  error
		wantErr   error
		wantCheck bool
	}{
		{name: "the pinned pane", args: []string{"send-keys", "-t", "%1", "Enter"}, identity: pinned, wantCheck: true},
		{name: "a pane respawned under the pinned ID", args: []string{"send-keys", "-t", "%1", "Enter"}, identity: "/tmp/s\t1700000000\t200", wantErr: errLoopPaneReplaced, wantCheck: true},
		{name: "a pinned pane in another server", args: []string{"capture-pane", "-p", "-J", "-t", "%1"}, identity: "/tmp/s\t1800000000\t100", wantErr: errLoopPaneReplaced, wantCheck: true},
		{name: "a pinned pane that closed", args: []string{"paste-buffer", "-b", "x", "-t", "%1"}, queryErr: errors.New("can't find pane"), wantErr: errors.New(""), wantCheck: true},
		{name: "a pane that is not pinned", args: []string{"send-keys", "-t", "%2", "Enter"}},
		{name: "a command without a target", args: []string{"list-panes", "-a"}},
		{name: "the pinned ID in another argument", args: []string{"new-window", "-n", "%1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check := tmux.NewFakeExecutor()
			checked := false
			check.ExecHook = func(args []string) (string, bool, error) {
				checked = true
				return tc.identity + "\n", true, tc.queryErr
			}
			err := loopPaneGuard(check, pins)(context.Background(), tc.args)
			switch {
			case tc.wantErr == nil && err != nil, tc.wantErr != nil && err == nil:
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			case errors.Is(tc.wantErr, errLoopPaneReplaced) && !errors.Is(err, errLoopPaneReplaced):
				t.Fatalf("err = %v, want the replaced pane error", err)
			}
			if checked != tc.wantCheck {
				t.Fatalf("checked = %v, want %v", checked, tc.wantCheck)
			}
		})
	}
}

func TestPinLoopPanes(t *testing.T) {
	ex := tmux.NewFakeExecutor()
	ex.ExecHook = func(args []string) (string, bool, error) {
		return "/tmp/s\t1\t" + args[len(args)-2] + "\n", true, nil
	}
	pins, err := pinLoopPanes(context.Background(), ex, "%1", "%2")
	if err != nil || len(pins) != 2 || pins["%1"] != "/tmp/s\t1\t%1" || pins["%2"] != "/tmp/s\t1\t%2" {
		t.Fatalf("pins = %q, %v", pins, err)
	}
}

// The runner's executor of a job with pinned panes refuses keys for a pane
// respawned under the pinned ID, and sends them when the pane is unchanged.
func TestLoopExecutorChecksPinnedPanes(t *testing.T) {
	bin := t.TempDir()
	log := filepath.Join(bin, "tmux.log")
	script := "#!/bin/sh\ncase \"$1\" in display-message) printf '/tmp/s\\t1\\t%s\\n' \"$TMUXAI_TEST_PANE_PID\";; *) printf '%s\\n' \"$*\" >> \"$TMUXAI_TEST_TMUX_LOG\";; esac\n"
	if err := os.WriteFile(filepath.Join(bin, "tmux"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMUXAI_TEST_TMUX_LOG", log)
	for _, tc := range []struct {
		name     string
		pins     map[string]string
		pid      string
		wantSent bool
	}{
		{name: "an unchanged pinned pane", pins: map[string]string{"%1": "/tmp/s\t1\t100"}, pid: "100", wantSent: true},
		{name: "a pinned pane respawned", pins: map[string]string{"%1": "/tmp/s\t1\t100"}, pid: "200"},
		{name: "a job without pinned panes", pid: "200", wantSent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			os.Remove(log)
			t.Setenv("TMUXAI_TEST_PANE_PID", tc.pid)
			err := loopExecutor(prLoopOptions{pinnedPanes: tc.pins}).SendKeysContext(context.Background(), "%1", "y")
			sent, _ := os.ReadFile(log)
			if got := strings.Contains(string(sent), "send-keys"); got != tc.wantSent || (err == nil) != tc.wantSent {
				t.Fatalf("sent = %q, err = %v", sent, err)
			}
			if !tc.wantSent && !errors.Is(err, errLoopPaneReplaced) {
				t.Fatalf("err = %v, want the replaced pane error", err)
			}
		})
	}
}
