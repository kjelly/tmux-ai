package cmd

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestLoopRunArgs(t *testing.T) {
	for _, program := range []string{"pi", "opencode", "claude -p", "codex exec", "pi --provider openai", "opencode --model abc"} {
		if args, err := loopRunArgs(program); args != nil || err != nil {
			t.Errorf("%s: %v, %v", program, args, err)
		}
	}
	for _, program := range []string{"opencode run --model foo/bar", "pi --print", "/bin/pi --provider openai -p"} {
		if args, err := loopRunArgs(program); !slices.Equal(args, strings.Fields(program)) || err != nil {
			t.Errorf("%s: %v, %v", program, args, err)
		}
	}
	for _, program := range []string{"opencode run -c", "pi -p --session-id=old", "pi -p --no-session", "opencode run --session old"} {
		if _, err := loopRunArgs(program); err == nil {
			t.Errorf("accepted %s", program)
		}
	}
}

// Re-enter the production command using the test binary in a private server.
func TestLoopRunHelper(t *testing.T) {
	if os.Getenv("TMUX_AI_TEST_RUN_HELPER") != "1" {
		return
	}
	rootCmd.SetArgs(os.Args[slices.Index(os.Args, "--")+1:])
	if err := Execute(); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

func TestLoopRunPane(t *testing.T) {
	if testing.Short() {
		t.Skip("requires tmux")
	}
	dir := t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	shim := filepath.Join(dir, "runner")
	if err := os.WriteFile(shim, []byte("#!/bin/sh\nexport TMUX_AI_TEST_RUN_HELPER=1\nexec "+shellQuote(self)+" -test.run=^TestLoopRunHelper$ -- \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	prev := agentSessionRecorder
	agentSessionRecorder = func() (string, error) { return shim, nil }
	t.Cleanup(func() { agentSessionRecorder = prev })
	t.Setenv("XDG_CONFIG_HOME", dir)
	ex := useIsolatedPRTestTmux(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for _, program := range []string{"opencode run", "pi --print"} {
		t.Run(program, func(t *testing.T) {
			name, _, _ := strings.Cut(program, " ")
			script := `#!/bin/sh
set -eu
case "$1:$2" in run:--session|--print:--session-id) ;; *) exit 15;; esac
[ "$#" = 4 ] || exit 16
echo "$3" >> sessions
printf '%s' "$4" > message
case "$4" in
 verdict) echo ok > verdict; sleep 0.1; exit 17;;
 wait) sleep 30;;
 Read*) path=$(printf '%s' "$4" | cut -d '"' -f 2)
        mkdir "$(dirname "$path")/received";;
esac
`
			if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			cwd := t.TempDir()
			a := managedPRAgents{executor: ex, checkout: cwd, out: io.Discard, options: prLoopOptions{PollInterval: 20 * time.Millisecond, AgentStartTimeout: 3 * time.Second, PhaseTimeout: 3 * time.Second, TaskReceiptTimeout: 3 * time.Second}}
			pane, err := a.launchAgent(ctx, 1, prDraft, dir+"/"+program)
			if err != nil {
				screen, _ := ex.CaptureScreenClean(a.panes[prDraft])
				t.Fatalf("%v: %s", err, screen)
			}
			defer killPRPane(ctx, ex, pane)
			a.activePane = pane
			prompt := "test \"$HOME\" $(exit 13)\nsecond line '中文'"
			if err := sendNativePRCommand(ctx, ex, pane, prompt, 0); err != nil {
				t.Fatal(err)
			}
			if err := a.waitForActiveAgent(ctx); err != nil {
				t.Fatal(err)
			}
			if data, err := os.ReadFile(filepath.Join(cwd, "message")); err != nil || string(data) != prompt {
				t.Fatalf("message %q: %v", data, err)
			}
			taskDir := t.TempDir()
			guarded := false
			if err := sendAgentTask(ctx, ex, pane, taskDir, "generic PR", "task", "", a.options, io.Discard, func() error { guarded = true; return nil }, true); err != nil || !guarded {
				t.Fatalf("guard %v, send: %v", guarded, err)
			}
			if err := a.waitForActiveAgent(ctx); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(cwd, "sessions"))
			if ids := strings.Fields(string(data)); err != nil || len(ids) != 2 || ids[0] != ids[1] {
				t.Fatalf("sessions: %s %v", data, err)
			}
			watch := prPaneWatch{executor: ex, out: io.Discard, quiet: true}
			if err := watch.poll(ctx, prDraft, pane, time.Now()); err != nil {
				t.Fatal(err)
			}
			if err := watch.poll(ctx, prDraft, pane, time.Now()); err == nil {
				t.Fatal("accepted exit without a handoff")
			}
			if name == "pi" {
				if err := sendNativePRCommand(ctx, ex, pane, "wait", 0); err != nil {
					t.Fatal(err)
				}
				if err := sendNativePRCommand(ctx, ex, pane, "overlap", 0); err == nil {
					t.Fatal("accepted concurrent turn")
				}
				a.cancelTimedOutRuns(ctx, context.DeadlineExceeded)
				if _, err := os.Stat(a.runPanes[pane].runSocket); !os.IsNotExist(err) {
					t.Fatal("run socket still listening")
				}
				return
			}
			if err := sendNativePRCommand(ctx, ex, pane, "verdict", 0); err != nil {
				t.Fatal(err)
			}
			if data, err := waitForAgentReport(ctx, ex, pane, filepath.Join(cwd, "verdict"), "reviewer", a.options); err != nil || string(data) != "ok\n" {
				t.Fatalf("verdict %q: %v", data, err)
			}
			if err := a.waitRunExit(ctx, pane); err == nil || !strings.Contains(err.Error(), "exit status 17") {
				t.Fatalf("exit: %v", err)
			}
			if err := stopManagedAgent(ctx, ex, pane, tmuxServer{}, "/exit"); err != nil {
				t.Fatal(err)
			}
		})
	}
}
