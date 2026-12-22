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
  pi|omp)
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
        mkdir "$(dirname "$path")/received"
        if [ "${0##*/}" = omp ] || [ "${0##*/}" = pi ]; then
          if [ -f previous ]; then
            # Simulate resuming with only the obsolete path in memory.
            file=${TMUX_AI_TASK_FILE:-$(cat previous)}
            case "$4" in
              *TMUX_AI_TASK_FILE*) if [ -f "$file" ]; then
                case "$4" in
                  "Read the entire tmux-ai issue "*) grep '^blocked' "$file" > "$(dirname "$file")/blocked.txt";;
                  *) grep '^{' "$file" > "$(dirname "$file")/ready.json";;
                esac
              fi;;
            esac
          fi
          printf '%s' "$path" > previous
        fi;;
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
			if name == "omp" || name == "pi" {
				if err := os.RemoveAll(taskDir); err != nil {
					t.Fatal(err)
				}
				const candidate = `{"pr":1,"head_sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","base_sha":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}`
				for i, kind := range []string{"generic PR", "issue"} {
					next := filepath.Join(t.TempDir(), "next task")
					if err := os.Mkdir(next, 0700); err != nil {
						t.Fatal(err)
					}
					report, content := "blocked.txt", "blocked by fixture"
					var guard func() error
					if kind == "generic PR" {
						report, content = readyCandidateFile, candidate
						guard = func() error { return nil }
					}
					if err := sendAgentTask(ctx, ex, pane, next, kind, content, "", a.options, io.Discard, guard, guard != nil); err != nil {
						t.Fatal(err)
					}
					if err := a.waitForActiveAgent(ctx); err != nil {
						t.Fatal(err)
					}
					data, err := os.ReadFile(filepath.Join(cwd, "sessions"))
					if ids := strings.Fields(string(data)); err != nil || len(ids) != i+3 || slices.Contains(ids[:i+2], ids[i+2]) {
						t.Fatalf("%s reused a previous session: %s %v", kind, data, err)
					}
					if data, err := os.ReadFile(filepath.Join(next, report)); err != nil || strings.TrimSpace(string(data)) != content {
						t.Fatalf("%s missing current handoff: %q, %v", kind, data, err)
					}
					if _, err := os.Stat(taskDir); !os.IsNotExist(err) {
						t.Fatalf("obsolete task recreated: %v", err)
					}
					if err := os.RemoveAll(next); err != nil {
						t.Fatal(err)
					}
					taskDir = next
				}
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

func TestLoopRunOMPStreamProgress(t *testing.T) {
	t.Run("ollama launch omp", func(t *testing.T) {
		dir, _ := setupLoopRunTest(t)
		ex := useIsolatedPRTestTmux(t)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		ollamaShim := `#!/bin/sh
set -eu
[ "$1 $2 $3 $4 $5" = "launch omp --model glm-5.4:cloud --" ] || exit 18
shift 5
exec "$(dirname "$0")/omp" "$@"
`
		if err := os.WriteFile(filepath.Join(dir, "ollama"), []byte(ollamaShim), 0700); err != nil {
			t.Fatal(err)
		}
		ompScript := `#!/bin/sh
set -eu
[ "$1 $2 $3 $4" = "-p --mode json --session-id" ] || exit 19
[ "$#" = 6 ] || exit 20
printf '%s\n' "$5" >> sessions
if [ ! -f turn1_done ]; then
  touch turn1_done
  printf '%s\n' '{"type":"session","version":3,"id":"SECRET_SESSION_ID","cwd":"/secret/cwd"}'
  printf '%s\n' '{"type":"message_update","assistantMessageEvent":{"type":"thinking_delta","delta":"SECRET_THINKING"}}'
  printf '%s\n' '{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"OMP live progress"}}'
  printf '%s\n' '{"type":"tool_execution_start","toolCallId":"c1","toolName":"bash","args":{"command":"SECRET_ARG"},"intent":"SECRET_INTENT"}'
  printf '%s\n' 'OMP_STDERR_KEEP' >&2
  while [ ! -f continue ]; do sleep 0.05; done
  printf '%s\n' '{"type":"tool_execution_update","toolCallId":"c1","toolName":"bash","partialResult":"SECRET_PARTIAL"}'
  printf '%s\n' '{"type":"tool_stream_update","toolCallId":"c1","toolName":"bash","update":"SECRET_STREAM"}'
  printf '%s\n' '{"type":"tool_execution_end","toolCallId":"c1","toolName":"bash","isError":true,"result":{"content":[{"type":"text","text":"SECRET_FAIL_RESULT"}]}}'
  printf '%s\n' '{"type":"tool_execution_start","toolCallId":"c2","toolName":"read","args":{"path":"SECRET_READ_ARG"}}'
  printf '%s\n' '{"type":"tool_execution_end","toolCallId":"c2","toolName":"read","isError":false,"result":{"content":[{"type":"text","text":"SECRET_OK_RESULT"}]}}'
  printf '%s\n' '{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"after tool"}}'
  printf '%s\n' '{"type":"message_end","message":{"role":"assistant","stopReason":"stop"}}'
  exit 0
fi
printf '%s\n' '{"type":"message_end","message":{"role":"assistant","stopReason":"error","errorStatus":401,"errorMessage":"OMP_MODEL_FAILURE"}}'
exit 1
`
		if err := os.WriteFile(filepath.Join(dir, "omp"), []byte(ompScript), 0700); err != nil {
			t.Fatal(err)
		}
		cwd := t.TempDir()
		a := managedPRAgents{
			executor: ex,
			checkout: cwd,
			out:      io.Discard,
			options:  prLoopOptions{PollInterval: 20 * time.Millisecond, AgentStartTimeout: 3 * time.Second, PhaseTimeout: 5 * time.Second},
		}
		launch := filepath.Join(dir, "ollama") + " launch omp --model glm-5.4:cloud -- -p {prompt}"
		pane, err := a.launchAgent(ctx, 157, prDraft, launch)
		if err != nil {
			screen, _ := ex.CaptureScreenClean(a.panes[prDraft])
			t.Fatalf("%v: %s", err, screen)
		}
		defer killPRPane(ctx, ex, pane)
		a.activePane = pane

		if err := sendNativePRCommand(ctx, ex, pane, "first prompt", 0); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(3 * time.Second)
		for {
			screen, err := ex.CaptureScreenClean(pane)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(screen, "OMP live progress") &&
				strings.Contains(screen, "[bash] started") &&
				strings.Contains(screen, "OMP_STDERR_KEEP") {
				for _, secret := range []string{"SECRET_THINKING", "SECRET_ARG", "SECRET_INTENT", "SECRET_SESSION_ID", "text_delta", "tool_execution_start"} {
					if strings.Contains(screen, secret) {
						t.Fatalf("leaked %q in live pane: %s", secret, screen)
					}
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("missing live OMP progress before completion: %s", screen)
			}
			time.Sleep(20 * time.Millisecond)
		}
		if err := os.WriteFile(filepath.Join(cwd, "continue"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := a.waitForActiveAgent(ctx); err != nil {
			t.Fatalf("turn 1 failed: %v", err)
		}
		screen, err := ex.CaptureScreenClean(pane)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"[bash] failed", "[read] started", "[read] done", "after tool"} {
			if !strings.Contains(screen, want) {
				t.Fatalf("missing %q after turn 1: %s", want, screen)
			}
		}
		for _, secret := range []string{"SECRET_PARTIAL", "SECRET_STREAM", "SECRET_FAIL_RESULT", "SECRET_READ_ARG", "SECRET_OK_RESULT"} {
			if strings.Contains(screen, secret) {
				t.Fatalf("leaked %q after turn 1: %s", secret, screen)
			}
		}

		if err := sendNativePRCommand(ctx, ex, pane, "second prompt", 0); err != nil {
			t.Fatal(err)
		}
		err = a.waitForActiveAgent(ctx)
		if err == nil || !strings.Contains(err.Error(), "exit status 1: OMP_MODEL_FAILURE") {
			t.Fatalf("turn 2: got err %v, want exit status 1: OMP_MODEL_FAILURE", err)
		}
		screen, err = ex.CaptureScreenClean(pane)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(screen, "Loop task failed: exit status 1: OMP_MODEL_FAILURE") {
			t.Fatalf("missing failure reason after turn 2: %s", screen)
		}
		data, err := os.ReadFile(filepath.Join(cwd, "sessions"))
		if ids := strings.Fields(string(data)); err != nil || len(ids) != 2 || ids[0] != ids[1] {
			t.Fatalf("sessions: %q %v", data, err)
		}
	})

	t.Run("explicit mode text", func(t *testing.T) {
		dir, _ := setupLoopRunTest(t)
		ex := useIsolatedPRTestTmux(t)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		ompScript := `#!/bin/sh
set -eu
[ "$1 $2 $3 $4" = "-p --mode text --session-id" ] || exit 21
[ "$#" = 6 ] || exit 22
printf '%s\n' "RAW_TEXT_OUTPUT"
`
		if err := os.WriteFile(filepath.Join(dir, "omp"), []byte(ompScript), 0700); err != nil {
			t.Fatal(err)
		}
		cwd := t.TempDir()
		a := managedPRAgents{
			executor: ex,
			checkout: cwd,
			out:      io.Discard,
			options:  prLoopOptions{PollInterval: 20 * time.Millisecond, AgentStartTimeout: 3 * time.Second, PhaseTimeout: 5 * time.Second},
		}
		pane, err := a.launchAgent(ctx, 158, prDraft, filepath.Join(dir, "omp")+" -p --mode text {prompt}")
		if err != nil {
			screen, _ := ex.CaptureScreenClean(a.panes[prDraft])
			t.Fatalf("%v: %s", err, screen)
		}
		defer killPRPane(ctx, ex, pane)
		a.activePane = pane

		if err := sendNativePRCommand(ctx, ex, pane, "plain prompt", 0); err != nil {
			t.Fatal(err)
		}
		if err := a.waitForActiveAgent(ctx); err != nil {
			t.Fatalf("explicit mode text failed: %v", err)
		}
		screen, err := ex.CaptureScreenClean(pane)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(screen, "RAW_TEXT_OUTPUT") {
			t.Fatalf("missing raw text output: %s", screen)
		}
	})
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

// Replay a Draft and four review repairs in one pane. A resumed session can
// remember an obsolete path even after the previous directory has gone away.
func TestPiTaskSessions(t *testing.T) {
	for _, tc := range []struct {
		program string
		archive bool
	}{
		{"pi --print", true},
		{"pi -p --mode text {prompt}", false},
		{"ollama launch omp --model demo -- -p {prompt}", false},
		{"omp --print {prompt} --mode=text", false},
	} {
		t.Run(strings.ReplaceAll(tc.program, "{prompt}", "prompt"), func(t *testing.T) {
			dir, _ := setupLoopRunTest(t)
			ex := useIsolatedPRTestTmux(t)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			const script = `#!/bin/sh
set -eu
if [ "$1" = --version ]; then echo test; exit; fi
if [ "$1" = launch ]; then
  [ "$2 $3 $4 $5" = "omp --model demo --" ] || exit 11
  shift 5
fi
sessions=
while [ "$#" -gt 0 ]; do
  case "$1" in
    --session-dir) sessions=$2; shift;;
    --session-id) id=$2; shift;;
    Read*) [ "$(printf '%s' "$1" | cut -d '"' -f 2)" = "$TMUX_AI_TASK_FILE" ] || exit 12
           mkdir "$(dirname "$TMUX_AI_TASK_FILE")/received";;
  esac
  shift
done
echo "$id" >> ids
if [ -n "$sessions" ]; then
  printf '{"type":"session","id":"%s"}\n' "$id" > "$sessions/test_$id.jsonl"
fi
echo '{"type":"message_end","message":{"role":"assistant","stopReason":"stop"}}'
`
			name, _, _ := strings.Cut(tc.program, " ")
			if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			a := managedPRAgents{executor: ex, checkout: t.TempDir(), out: io.Discard,
				options: prLoopOptions{ArchiveSessions: tc.archive, PollInterval: 20 * time.Millisecond, AgentStartTimeout: 3 * time.Second, TaskReceiptTimeout: 3 * time.Second}}
			pane, err := a.launchAgent(ctx, 283, prDraft, dir+"/"+tc.program)
			if err != nil {
				t.Fatal(err)
			}
			defer killPRPane(ctx, ex, pane)
			state := a.runPanes[pane]
			var ids []string
			for i := range 5 {
				task := t.TempDir()
				if err := sendAgentTask(ctx, ex, pane, task, "generic PR", "review repair", "", a.options, io.Discard, func() error { return nil }, true); err != nil {
					t.Fatal(err)
				}
				if err := a.waitRunExit(ctx, pane); err != nil {
					t.Fatal(err)
				}
				// Status polling and follow-ups must leave this conversation intact.
				for _, path := range []string{filepath.Join(task, "prompt.txt"), ""} {
					if _, err := state.runRequest(ctx, loopRunRequest{Prompt: "reminder", TaskFile: path}); err != nil {
						t.Fatal(err)
					}
					if err := a.waitRunExit(ctx, pane); err != nil {
						t.Fatal(err)
					}
				}
				data, err := os.ReadFile(filepath.Join(a.checkout, "ids"))
				got := strings.Fields(string(data))
				if err != nil || len(got) != (i+1)*3 || got[3*i] != got[3*i+1] || got[3*i] != got[3*i+2] || slices.Contains(ids, got[3*i]) {
					t.Fatalf("task %d, want one fresh ID shared by its three turns, got %v (%v)", i+1, got, err)
				}
				ids = append(ids, got[3*i])
			}
			if tc.archive {
				rec := a.launches[pane]
				if err := archiveLaunch(ctx, ex, rec, pane); err != nil {
					t.Fatal(err)
				}
				if len(rec.Sessions) != len(ids) {
					t.Fatalf("archived %d sessions for %d tasks", len(rec.Sessions), len(ids))
				}
				for _, id := range ids {
					if s := rec.Session(id); s == nil || s.Archive == nil {
						t.Fatalf("missing archive for %s", id)
					}
				}
			}
		})
	}
}
