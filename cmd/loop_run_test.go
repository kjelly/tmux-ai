package cmd

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/llmore/tmux-ai/internal/agentsession"
)

func TestLoopRunArgs(t *testing.T) {
	for _, program := range []string{"pi", "opencode", "claude -p", "codex", "pi --provider openai", "opencode --model abc"} {
		if args, err := agentsession.ParseRun(program, "auto"); args != nil || err != nil {
			t.Errorf("%s: %v, %v", program, args, err)
		}
	}
	for _, program := range []string{"codex exec", "codex e -s workspace-write", "opencode run --model foo/bar", "pi --print", "/bin/pi --provider openai -p"} {
		if args, err := agentsession.ParseRun(program, "auto"); args == nil || !slices.Equal(args.Argv, strings.Fields(program)) || err != nil {
			t.Errorf("%s: %v, %v", program, args, err)
		}
	}
	for _, program := range []string{"opencode run -c", "pi -p --session-id=old", "pi -p --no-session", "opencode run --session old"} {
		if _, err := agentsession.ParseRun(program, "auto"); err == nil {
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

func setupLoopRunTest(t *testing.T) (dir, self string) {
	t.Helper()
	if testing.Short() {
		t.Skip("requires tmux")
	}
	dir = t.TempDir()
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
	t.Setenv("XDG_STATE_HOME", dir)
	t.Setenv("XDG_DATA_HOME", dir)
	t.Setenv("DIRENV_CONFIG", filepath.Join(dir, "direnv"))
	for _, key := range []string{"DIRENV_DIR", "DIRENV_DIFF", "DIRENV_WATCHES", "LOOP_TEST_MARKER"} {
		t.Setenv(key, "")
	}
	return dir, self
}

func TestRelaunchPRWindow(t *testing.T) {
	dir, _ := setupLoopRunTest(t)
	ex := useIsolatedPRTestTmux(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	agy := filepath.Join(dir, "agy")
	const script = `#!/bin/sh
while [ ! -f finish ]; do sleep 0.05; done
echo '{"event":"result","result":{"status":"SUCCESS","conversation_id":"test-id","response":"done"}}'
`
	if err := os.WriteFile(agy, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	launch := func() (*managedPRAgents, string) {
		t.Helper()
		a := managedPRAgents{executor: ex, checkout: dir, out: io.Discard,
			prURL:   "https://github.com/owner/repo/pull/17",
			options: prLoopOptions{PollInterval: 20 * time.Millisecond, AgentStartTimeout: 3 * time.Second}}
		pane, err := a.launchAgent(ctx, 17, prDraft, agy+" --print")
		if err != nil {
			t.Fatal(err)
		}
		return &a, pane
	}
	run := func(args ...string) string {
		t.Helper()
		out, err := ex.ExecContext(ctx, args...)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(out)
	}
	first, old := launch()
	current := func() string { return run("display-message", "-p", "-t", first.session+":", "#{pane_id}") }
	launch()
	if got := current(); got != old {
		t.Fatalf("stole focus from live runner: %s", got)
	}
	// The runner exited, but its print helper is still listening in the old pane.
	proc := exec.Command("true")
	if err := proc.Run(); err != nil {
		t.Fatal(err)
	}
	run("set-option", "-p", "-t", old, loopRunnerPaneOption, strconv.Itoa(proc.Process.Pid))
	if err := sendNativePRCommand(ctx, ex, old, "work", 0); err != nil {
		t.Fatal(err)
	}
	launch()
	if got := current(); got != old {
		t.Fatalf("stole focus from busy agent: %s", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "finish"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := first.waitRunExit(ctx, old); err != nil {
		t.Fatal(err)
	}
	run("copy-mode", "-t", old)
	launch()
	if got := current(); got != old {
		t.Fatalf("left copy mode: %s", got)
	}
	run("send-keys", "-t", old, "-X", "cancel")
	_, next := launch()
	if got := current(); got != next {
		t.Fatalf("selected %s, want replacement %s", got, next)
	}
	if got := run("display-message", "-p", "-t", old, "#{pane_id}"); got != old {
		t.Fatalf("lost previous pane %s", old)
	}
}

func TestLoopRunPane(t *testing.T) {
	dir, self := setupLoopRunTest(t)
	ex := useIsolatedPRTestTmux(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for _, program := range []string{"codex app-server", "codex exec", "codex exec --json {prompt} -s workspace-write", "opencode run", "pi --print", "pi -p", "opencode run --standalone", "pi --print {prompt} --model demo", "opencode run {prompt}", "agy -p {prompt}", "agy --print", "omp --print {prompt} --model demo"} {
		t.Run(program, func(t *testing.T) {
			name, _, _ := strings.Cut(program, " ")
			wrapped := program == "pi -p" || program == "opencode run --standalone"
			script := `#!/bin/sh
set -eu
case "${0##*/}" in
  pi)
    [ "$2 $3" = "--mode json" ] || exit 19
    flag=$1
    shift 3
    set -- "$flag" "$@"
    echo '{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"Pi streaming"}}'
    ;;
esac
if [ "$1" = -p ] || [ "$2" = --standalone ]; then
  [ "$LOOP_TEST_MARKER" = loaded ] || exit 14
fi
if [ "$2" = --standalone ]; then set -- "$1" "$3" "$4" "$5"; fi
if [ "$#" = 6 ] && [ "$5 $6" = "--model demo" ]; then set -- "$1" "$2" "$3" "$4"; fi
case "$1:$2" in run:--session|--print:--session-id|-p:--session-id) ;; *) exit 15;; esac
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
			if name == "agy" {
				script = `#!/bin/sh
set -eu
[ "$1 $2" = "--output-format stream-json" ] || exit 10
shift 2
if [ -f sessions ]; then
  [ "$1 $2" = "--conversation test-id" ] || exit 11
  shift 2
fi
[ "$#" = 2 ] || exit 12
case "$1" in -p|--print) ;; *) exit 13;; esac
echo test-id >> sessions
printf '%s' "$2" > message
case "$2" in
 verdict) echo ok > verdict; sleep 0.1; exit 17;;
 Read*) path=$(printf '%s' "$2" | cut -d '"' -f 2)
        mkdir "$(dirname "$path")/received";;
esac
echo '{"event":"result","result":{"status":"SUCCESS","conversation_id":"test-id","response":"done"}}'
`
			}
			if name == "codex" {
				script = `#!/bin/sh
set -eu
if [ "$1" = --version ]; then echo codex-cli; exit 0; fi
[ "$1" = exec ] || exit 10
shift
if [ "$1" = -c ]; then
  case "$2" in notify=*) ;; *) exit 15;; esac
  shift 2
  touch notified
fi
if [ "$#" -gt 2 ] && [ "$2" = -s ]; then
  [ "$1 $3" = "--json workspace-write" ] || exit 11
  shift 3
else
  [ "$1" = --json ] || exit 12
  shift
fi
if [ -f sessions ]; then
  [ "$1 $2" = "resume test-id" ] || exit 13
  shift 2
fi
[ "$#" = 1 ] && [ "$1" = - ] || exit 14
cat > message
echo test-id >> sessions
echo '{"type":"thread.started","thread_id":"test-id"}'
case "$(cat message)" in
 verdict) echo ok > verdict; sleep 0.1; exit 17;;
 Read*) path=$(cut -d '"' -f 2 < message | head -1)
        mkdir "$(dirname "$path")/received";;
esac
echo '{"type":"item.completed","item":{"type":"agent_message","text":"done"}}'
echo '{"type":"turn.completed"}'
`
			}
			if program == "codex app-server" {
				script = "#!/bin/sh\nexec " + shellQuote(self) + " -test.run=^TestCodexAppHelper$ -- \"$@\"\n"
			}
			if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			cwd := t.TempDir()
			a := managedPRAgents{executor: ex, checkout: cwd, out: io.Discard, options: prLoopOptions{PollInterval: 20 * time.Millisecond, AgentStartTimeout: 3 * time.Second, PhaseTimeout: 3 * time.Second, TaskReceiptTimeout: 3 * time.Second}}
			a.options.ArchiveSessions = program == "agy -p {prompt}" || name == "omp" || program == "codex exec" || program == "codex app-server"
			launch := dir + "/" + program
			if wrapped {
				direnv, err := exec.LookPath("direnv")
				if err != nil {
					t.Skip("requires direnv")
				}
				envDir := cwd
				if name == "opencode" {
					envDir = t.TempDir()
				}
				if err := os.WriteFile(filepath.Join(envDir, ".envrc"), []byte("export LOOP_TEST_MARKER=loaded\n"), 0600); err != nil {
					t.Fatal(err)
				}
				allow := exec.CommandContext(ctx, direnv, "allow", ".")
				allow.Dir = envDir
				if out, err := allow.CombinedOutput(); err != nil {
					t.Fatalf("allow test env: %v %s", err, out)
				}
				if name == "pi" {
					launch = direnv + " exec . " + dir + "/pi"
					a.options.DraftAgentMode = "pi"
				} else {
					shim := `#!/bin/sh
[ "$1 $2 $3 $4 $5" = "launch opencode --model fake --" ] || exit 18
shift 5
exec "$(dirname "$0")/opencode" "$@"
`
					if err := os.WriteFile(filepath.Join(dir, "ollama"), []byte(shim), 0700); err != nil {
						t.Fatal(err)
					}
					launch = direnv + " exec " + envDir + " " + dir + "/ollama launch opencode --model fake -- run --standalone {prompt}"
				}
			}
			pane, err := a.launchAgent(ctx, 1, prDraft, launch)
			if err != nil {
				screen, _ := ex.CaptureScreenClean(a.panes[prDraft])
				t.Fatalf("%v: %s", err, screen)
			}
			defer killPRPane(ctx, ex, pane)
			if a.options.ArchiveSessions && name != "codex" {
				record := a.launches[pane]
				if record == nil || record.Unsupported != `no session adapter for "`+name+`"` || !a.archiveAgentSession(ctx, pane) {
					t.Fatalf("%s should skip archiving without retaining the pane", name)
				}
			}
			a.activePane = pane
			prompt := "test {prompt} \"$HOME\" $(exit 13)\nsecond line '中文'"
			if err := sendNativePRCommand(ctx, ex, pane, prompt, 0); err != nil {
				t.Fatal(err)
			}
			if err := a.waitForActiveAgent(ctx); err != nil {
				t.Fatal(err)
			}
			if data, err := os.ReadFile(filepath.Join(cwd, "message")); err != nil || string(data) != prompt {
				t.Fatalf("message %q: %v", data, err)
			}
			if name == "codex" && a.options.ArchiveSessions {
				if _, err := os.Stat(filepath.Join(cwd, "notified")); err != nil {
					t.Fatal("missing Codex archive notifier", err)
				}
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
			if name == "pi" || program == "codex app-server" {
				if got := loopPaneActivity(ctx, ex, pane); got != "idle wrapper" {
					t.Fatalf("idle status: %s", got)
				}
				marker := "Pi streaming"
				if name == "codex" {
					marker = "Codex streaming"
				}
				if err := sendNativePRCommand(ctx, ex, pane, "wait", 0); err != nil {
					t.Fatal(err)
				}
				deadline := time.Now().Add(2 * time.Second)
				for {
					screen, err := ex.CaptureScreenClean(pane)
					if err != nil {
						t.Fatal(err)
					}
					if strings.Count(screen, marker) >= 3 && !strings.Contains(screen, "text_delta") {
						break
					}
					if time.Now().After(deadline) {
						t.Fatalf("missing live agent output: %s", screen)
					}
					time.Sleep(20 * time.Millisecond)
				}
				if got := loopPaneActivity(ctx, ex, pane); got != "busy wrapper" {
					t.Fatalf("busy status: %s", got)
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
			if err := stopManagedAgent(ctx, ex, pane, tmuxServer{}, "/exit", nil); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestLoopJobKeepsAgentModes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.json")
	job := loopJobSpec{Options: prLoopOptions{DraftAgentMode: "pi", ReadyAgentMode: "opencode", IssueAgentMode: "interactive", ReviewAgentMode: "auto"}}
	if err := saveLoopJSON(path, job); err != nil {
		t.Fatal(err)
	}
	var saved loopJobSpec
	if err := readLoopJSON(path, &saved); err != nil {
		t.Fatal(err)
	}
	for phase, want := range map[prPhase]string{prDraft: "pi", prReady: "opencode", issueImplementation: "interactive", prSupplementalReview: "auto"} {
		if got := saved.Options.agentMode(phase); got != want {
			t.Errorf("phase %s: got mode %q, want %q", phase, got, want)
		}
	}
}

func TestCodexTurn(t *testing.T) {
	const start = `{"type":"thread.started","thread_id":"expected"}` + "\n"
	const done = `{"type":"turn.completed"}` + "\n"
	for _, result := range []string{start, done, start + `{"type":"turn.failed","error":{"message":"failed"}}` + "\n" + done, strings.Replace(start, "expected", "other", 1) + done, start + strings.Replace(start, "expected", "other", 1) + done} {
		if _, err := runCodexTurn(exec.Command("printf", "%s", result), "expected", io.Discard); err == nil {
			t.Errorf("accepted %s", result)
		}
	}
	var out strings.Builder
	result := start + `{"type":"item.completed","item":{"type":"agent_message","text":"你好"}}` + "\n" + done
	id, err := runCodexTurn(exec.Command("printf", "%s", result), "", &out)
	if err != nil || id != "expected" || out.String() != "你好\n" {
		t.Fatalf("thread %q output %q: %v", id, out.String(), err)
	}
}
