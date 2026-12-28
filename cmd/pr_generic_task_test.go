package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/llmore/tmux-ai/internal/tmux"
)

func TestPRLoopStopsWhenGenericPromptReceiptIsMissing(t *testing.T) {
	options := testPRLoopOptions()
	options.GenericPrompts = true
	options.StablePolls = 1
	options.SubmitDelay = 0
	options.PollInterval = time.Millisecond
	options.AgentStartTimeout = time.Hour
	options.TaskReceiptTimeout = 10 * time.Millisecond
	options.ReadyCommand = genericReadyPRPrompt
	task := &genericPRTask{dir: t.TempDir()}
	ex := tmux.NewFakeExecutor()
	ex.ExecResult["display-message -p -t %1 "+paneStateFormat] = "0|0||agent"

	queries, submits := 0, 0
	var out bytes.Buffer
	err := runPRLoop(context.Background(), options,
		func(context.Context, string, int) (prPhase, error) {
			queries++
			return prReady, nil
		},
		func(ctx context.Context, _ prPhase, prompt string) error {
			submits++
			return task.send(ctx, ex, "%1", prompt, options, &out, nil)
		},
		nil, nil, nil, nil, waitPRPoll, time.Now, &out)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "pane %1 did not confirm receipt") ||
		!strings.Contains(err.Error(), "receipt still pending") {
		t.Fatalf("unconfirmed dispatch = %v", err)
	}
	if queries != 1 || submits != 1 || strings.Contains(out.String(), "Waiting for PR state to change") {
		t.Fatalf("queries = %d, submits = %d, output = %q", queries, submits, out.String())
	}
	if len(ex.SendLinesCalls) != 1 || len(ex.SendLinesCalls[0].Content) >= 500 {
		t.Fatalf("expected a single short delivery, got %v", ex.SendLinesCalls)
	}
	data, err := os.ReadFile(filepath.Join(task.dir, "prompt.txt"))
	if err != nil || !bytes.Contains(data, []byte("report the outcome and return to the input prompt.")) {
		t.Fatalf("task file did not preserve the full prompt: %v", err)
	}
}

func TestPRTaskReceiptWarnsAndAcceptsLateReceipt(t *testing.T) {
	dir := t.TempDir()
	options := testPRLoopOptions()
	options.PollInterval = time.Millisecond
	ex := tmux.NewFakeExecutor()
	checks := 0
	ex.ExecHook = func(args []string) (string, bool, error) {
		if args[0] != "display-message" {
			return "", false, nil
		}
		// Copy mode and a transient tmux failure do not end the wait.
		switch checks++; checks {
		case 1:
			return "1|0|copy-mode|claude", true, nil
		case 2:
			return "", true, errors.New("transient tmux error")
		case 3:
			if err := os.Mkdir(filepath.Join(dir, "received"), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		return "0|0||claude", true, nil
	}
	var out bytes.Buffer
	if err := waitForTaskReceipt(context.Background(), ex, "%1", dir, "generic PR", options, time.Now().Add(-2*time.Minute), &out); err != nil {
		t.Fatal(err)
	}
	if strings.Count(out.String(), "receipt still pending") != 1 || len(ex.SendLinesCalls) != 0 {
		t.Fatalf("unexpected receipt handling: %s, sends %+v", &out, ex.SendLinesCalls)
	}
}

func TestPRTaskReceiptReportsAgentExit(t *testing.T) {
	for _, state := range []string{"0|1||claude", "0|0||zsh"} {
		ex := tmux.NewFakeExecutor()
		ex.ExecResult["display-message -p -t %1 "+paneStateFormat] = state
		err := waitForTaskReceipt(context.Background(), ex, "%1", t.TempDir(), "generic PR", testPRLoopOptions(), time.Now(), &bytes.Buffer{})
		if !errors.Is(err, errTaskAgentExited) || !strings.Contains(err.Error(), "pane %1") {
			t.Fatalf("%s: unexpected exit message: %v", state, err)
		}
		task := &genericPRTask{phase: prDraft, resumeReceipt: "saved"}
		if task.canResumeDraftAfter(context.Background(), fmt.Errorf("%w: %w", errPRPromptDelivery, err)) {
			t.Fatal("a Draft task whose agent exited must not be offered for --observe")
		}
	}
}

func TestPRTaskReceiptWrittenDuringAgentExitProbe(t *testing.T) {
	dir := t.TempDir()
	ex := tmux.NewFakeExecutor()
	ex.ExecHook = func(args []string) (string, bool, error) {
		if args[0] != "display-message" {
			return "", false, nil
		}
		if err := os.Mkdir(filepath.Join(dir, "received"), 0o700); err != nil {
			t.Fatal(err)
		}
		return "0|1||claude", true, nil
	}
	if err := waitForTaskReceipt(context.Background(), ex, "%1", dir, "generic PR", testPRLoopOptions(), time.Now(), &bytes.Buffer{}); err != nil {
		t.Fatalf("receipt was written before the exit probe returned: %v", err)
	}
}

func TestPRPaneScreenWaitsUntilCopyModeEnds(t *testing.T) {
	ex := tmux.NewFakeExecutor()
	probes := 0
	ex.ExecHook = func(args []string) (string, bool, error) {
		if args[0] != "display-message" {
			return "", false, nil
		}
		probes++
		if probes == 1 {
			return "1|0|copy-mode|claude", true, nil
		}
		return "0|0||claude", true, nil
	}
	err := waitForPRPaneScreen(context.Background(), ex, "%1", time.Millisecond, time.Second, "return to its input prompt", io.Discard, func(string) (bool, error) {
		if probes != 2 {
			t.Fatal("read scrollback as the live agent prompt")
		}
		return true, nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestPRTaskReceiptTimeoutReportsUnavailablePane(t *testing.T) {
	options := testPRLoopOptions()
	options.PollInterval = time.Millisecond
	options.TaskReceiptTimeout = 10 * time.Millisecond
	ex := tmux.NewFakeExecutor()
	ex.ExecHook = func([]string) (string, bool, error) { return "", true, errors.New("no server") }
	err := waitForTaskReceipt(context.Background(), ex, "%1", t.TempDir(), "generic PR", options, time.Now(), &bytes.Buffer{})
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "pane unavailable and receipt unconfirmed") {
		t.Fatalf("unexpected timeout message: %v", err)
	}
}

func TestPRTaskReceiptTimeoutInterruptsTmuxProbe(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMUXAI_TEST_PROBE_STARTED", filepath.Join(dir, "probe-started"))
	shim := "#!/bin/sh\n: > \"$TMUXAI_TEST_PROBE_STARTED\"\nexec sleep 3\n"
	if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(shim), 0o700); err != nil {
		t.Fatal(err)
	}
	options := testPRLoopOptions()
	options.TaskReceiptTimeout = 200 * time.Millisecond
	started := time.Now()
	err := waitForTaskReceipt(context.Background(), tmux.NewExecutor(), "%1", dir, "generic PR", options, started, io.Discard)
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(started) > time.Second {
		t.Fatalf("receipt deadline did not interrupt the tmux probe after %s: %v", time.Since(started), err)
	}
	if _, err := os.Stat(filepath.Join(dir, "probe-started")); err != nil {
		t.Fatalf("test did not reach the stalled tmux probe: %v", err)
	}
}

func TestPRTaskReceiptRechecksFileWhileTmuxStalls(t *testing.T) {
	for _, taskReceived := range []bool{true, false} {
		name := "pending warning"
		if taskReceived {
			name = "receipt arrives during probe"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("TMUXAI_TEST_DIR", dir)
			t.Setenv("TMUXAI_TEST_RECEIVE", fmt.Sprint(taskReceived))
			const shim = `#!/bin/sh
if [ "$TMUXAI_TEST_RECEIVE" = true ]; then
  mkdir -p "$TMUXAI_TEST_DIR/received"
fi
: > "$TMUXAI_TEST_DIR/probe-started"
exec sleep 3
`
			if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(shim), 0o700); err != nil {
				t.Fatal(err)
			}
			options := testPRLoopOptions()
			options.PollInterval = time.Second
			options.TaskReceiptTimeout = 1200 * time.Millisecond
			started := time.Now()
			submitted := started
			if !taskReceived {
				submitted = started.Add(-taskReceiptWarning + 50*time.Millisecond)
				options.TaskReceiptTimeout = 950 * time.Millisecond
			}
			var out bytes.Buffer
			err := waitForTaskReceipt(context.Background(), tmux.NewExecutor(), "%1", dir, "generic PR", options, submitted, &out)
			if _, err := os.Stat(filepath.Join(dir, "probe-started")); err != nil {
				t.Fatalf("test missed the stalled tmux probe: %v", err)
			}
			if taskReceived {
				if err != nil || time.Since(started) > 900*time.Millisecond {
					t.Fatalf("stalled tmux delayed receipt detection for %s: %v", time.Since(started), err)
				}
				return
			}
			if !errors.Is(err, context.DeadlineExceeded) || strings.Count(out.String(), "Monitoring the original pane.") != 1 {
				t.Fatalf("expected one pending warning before the receipt deadline; err = %v, output = %q", err, out.String())
			}
		})
	}
}

func TestPRDraftMonitoringRespectsCallerDeadline(t *testing.T) {
	for _, command := range []string{"display-message", "capture-pane"} {
		t.Run(command, func(t *testing.T) {
			bin := t.TempDir()
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("TMUXAI_TEST_STALLED_COMMAND", command)
			const shim = `#!/bin/sh
if [ "$1" = "$TMUXAI_TEST_STALLED_COMMAND" ]; then exec sleep 3; fi
printf '0|0||claude\n'
`
			if err := os.WriteFile(filepath.Join(bin, "tmux"), []byte(shim), 0o700); err != nil {
				t.Fatal(err)
			}
			ex := tmux.NewExecutor()
			task := &genericPRTask{number: 33, phase: prDraft, pane: "%1", resumeReceipt: "saved"}
			watch := &prPaneWatch{executor: ex, number: 33, out: io.Discard}
			options := testPRLoopOptions()
			options.Number = 33
			managed := &managedPRAgents{executor: ex, options: options, out: io.Discard, activePane: task.pane, panes: map[prPhase]string{prDraft: task.pane}}
			for _, probe := range []func(context.Context, time.Time) error{
				func(ctx context.Context, now time.Time) error {
					return task.checkDraftProgress(ctx, ex, prDraft, now, nil, options, io.Discard)
				},
				func(ctx context.Context, now time.Time) error {
					return watch.poll(ctx, prDraft, task.pane, now)
				},
				func(ctx context.Context, now time.Time) error {
					_, err := waitForPRPaneIdle(ctx, ex, task.pane, options, io.Discard)
					return err
				},
				func(ctx context.Context, now time.Time) error {
					return managed.send(ctx, 33, prDraft, "CI follow-up", nil)
				},
				func(ctx context.Context, now time.Time) error {
					_, err := managed.waitForIdleAgent(ctx)
					return err
				},
			} {
				ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
				started := time.Now()
				err := probe(ctx, started)
				cancel()
				if !errors.Is(err, context.DeadlineExceeded) || time.Since(started) > time.Second {
					t.Fatalf("monitoring did not cancel the %s probe after %s: %v", command, time.Since(started), err)
				}
				if !task.canResumeDraftAfter(context.Background(), err) {
					t.Fatal("monitoring timeout discarded the saved Draft task")
				}
			}
		})
	}
}

func fakePRPaneForegroundGroup(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "ps"), []byte("#!/bin/sh\nprintf '%s\n' \"$4\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestPRPromptSubmissionReportsForegroundChangeDuringEnter(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMUXAI_TEST_SHIM_DIR", dir)
	// The first two samples see the original group. A replacement takes the
	// terminal after the last check before Enter, so the sample after Enter
	// sees a new group.
	const ps = `#!/bin/sh
count=$(cat "$TMUXAI_TEST_SHIM_DIR/ps-count" 2>/dev/null || echo 0)
count=$((count + 1))
echo "$count" > "$TMUXAI_TEST_SHIM_DIR/ps-count"
if [ "$count" -le 2 ]; then echo 200; else echo "$TMUXAI_TEST_AFTER_ENTER_GROUP"; fi
`
	const shim = `#!/bin/sh
if [ "$1" = display-message ] && [ "$5" = "$(printf '#{socket_path}\n#{pane_id}\n#{pane_pid}')" ]; then
  printf '/tmp/fake-socket\n$1\n123\n'
  exit 0
fi
case "$1" in
  display-message) printf '0|0||codex\n' ;;
  if-shell)
    : > "$TMUXAI_TEST_SHIM_DIR/submitted"
    if [ "$TMUXAI_TEST_CREATE_RECEIPT" = true ]; then mkdir "$TMUXAI_TEST_SHIM_DIR/received"; fi ;;
esac
`
	for name, script := range map[string]string{"ps": ps, "tmux": shim} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	submit := func(afterEnter string, phase prPhase, acknowledge bool) error {
		t.Helper()
		t.Setenv("TMUXAI_TEST_AFTER_ENTER_GROUP", afterEnter)
		t.Setenv("TMUXAI_TEST_CREATE_RECEIPT", fmt.Sprint(acknowledge))
		for _, name := range []string{"ps-count", "submitted", "received", "prompt.txt", draftTaskStagedPrompt} {
			if err := os.Remove(filepath.Join(dir, name)); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
		}
		ctx, ex := context.Background(), tmux.NewExecutor()
		record := func() error { return nil }
		var err error
		if phase != "" {
			task := &genericPRTask{dir: dir, number: 33, phase: phase}
			options := testPRLoopOptions()
			options.SubmitDelay = 0
			err = task.send(ctx, ex, "%1", "review PR 33", options, io.Discard, record)
		} else {
			err = submitNativePRCommand(ctx, ex, "%1", "review PR 33", 0, nil, record)
		}
		if _, statErr := os.Stat(filepath.Join(dir, "submitted")); statErr != nil {
			t.Fatalf("test did not reach Enter: %v", statErr)
		}
		return err
	}
	// published reports whether the task file is readable at its pointer, and
	// fails if a staged Draft task outlived submission.
	published := func() bool {
		t.Helper()
		if _, err := os.Lstat(filepath.Join(dir, draftTaskStagedPrompt)); !os.IsNotExist(err) {
			t.Fatalf("staged Draft task left after submission: %v", err)
		}
		_, err := os.Lstat(filepath.Join(dir, "prompt.txt"))
		return err == nil
	}
	if err := submit("200", "", false); err != nil {
		t.Fatalf("original foreground group rejected a delivered task: %v", err)
	}
	if err := submit("200", prDraft, true); err != nil || !published() {
		t.Fatalf("Draft task delivered to the recorded agent was not published: %v", err)
	}
	if err := submit("123", prDraft, false); !errors.Is(err, errTaskAgentExited) || !errors.Is(err, errPRSubmitForegroundChanged) || published() {
		t.Fatalf("return to the pane shell without a receipt confirmed or published delivery: %v", err)
	}
	if err := submit("123", prDraft, true); !errors.Is(err, errPRSubmitForegroundChanged) || published() {
		t.Fatalf("a receipt from a changed foreground process was accepted or the task published for Draft: %v", err)
	}
	if err := submit("300", prDraft, false); !errors.Is(err, errPRSubmitForegroundChanged) || published() {
		t.Fatalf("a Draft task that may have reached a replacement was published: %v", err)
	}
	for _, name := range []string{"ps-count", "submitted", "prompt.txt"} {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	saveErr := errors.New("save failed")
	options := testPRLoopOptions()
	options.SubmitDelay = 0
	if err := sendAgentTask(context.Background(), tmux.NewExecutor(), "%1", dir, "generic PR", "review PR 33", "", options, io.Discard,
		func() error { return saveErr }, true); !errors.Is(err, saveErr) || published() {
		t.Fatalf("a Draft task that failed before Enter was published: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "submitted")); !os.IsNotExist(err) {
		t.Fatalf("Enter was sent after the task could not be saved: %v", err)
	}
	if err := submit("123", prReady, true); err != nil || !published() {
		t.Fatalf("a short-lived Ready agent's written receipt was ignored: %v", err)
	}
	err := submit("300", "", false)
	if !errors.Is(err, errPRSubmitForegroundChanged) || errors.Is(err, errPRSubmitRejected) {
		t.Fatalf("foreground change during Enter was not reported: %v", err)
	}
	task := &genericPRTask{number: 33, phase: prDraft, pane: "%1", resumeReceipt: "saved"}
	if task.canResumeDraftAfter(context.Background(), fmt.Errorf("%w: %w", errPRPromptDelivery, err)) {
		t.Fatal("--observe would wait for a task that may have reached a replacement process")
	}
}

func TestPRPromptSubmissionRespectsCallerDeadline(t *testing.T) {
	fakePRPaneForegroundGroup(t)
	for _, command := range []string{"initial-state", "load-buffer", "paste-buffer", "final-state", "if-shell"} {
		t.Run(command, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("TMPDIR", dir)
			t.Setenv("TMUXAI_TEST_STALL", command)
			t.Setenv("TMUXAI_TEST_SHIM_DIR", dir)
			const shim = `#!/bin/sh
if [ "$1" = display-message ] && [ "$5" = "$(printf '#{socket_path}\n#{pane_id}\n#{pane_pid}')" ]; then
  printf '/tmp/fake-socket\n$1\n123\n'
  exit 0
fi
step="$1"
if [ "$step" = display-message ]; then
  step=initial-state
  [ ! -e "$TMUXAI_TEST_SHIM_DIR/first" ] || step=final-state
  : > "$TMUXAI_TEST_SHIM_DIR/first"
fi
if [ "$step" = "$TMUXAI_TEST_STALL" ]; then
  : > "$TMUXAI_TEST_SHIM_DIR/stalled"
  exec sleep 3
fi
case "$1" in
  display-message) printf '0|0||codex\n' ;;
  if-shell) : > "$TMUXAI_TEST_SHIM_DIR/submitted" ;;
esac
`
			if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(shim), 0o700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
			defer cancel()
			started := time.Now()
			err := submitNativePRCommand(ctx, tmux.NewExecutor(), "%1", "review PR 33", 0, nil, func() error { return nil })
			if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errPRSubmitRejected) || time.Since(started) > time.Second {
				t.Fatalf("%s: unexpected submission result after %s: %v", command, time.Since(started), err)
			}
			if _, err := os.Stat(filepath.Join(dir, "stalled")); err != nil {
				t.Fatalf("test missed the stalled %s command: %v", command, err)
			}
			if _, err := os.Stat(filepath.Join(dir, "submitted")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("Enter reached the pane: %v", err)
			}
		})
	}
}

func TestPRTaskReceiptTimeoutKeepsPaneStatusFromInterruptedProbe(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMUXAI_TEST_PROBED", filepath.Join(dir, "probed"))
	// Answer the first probe with a live agent, then stall until the deadline.
	shim := "#!/bin/sh\nif [ -e \"$TMUXAI_TEST_PROBED\" ]; then exec sleep 3; fi\n: > \"$TMUXAI_TEST_PROBED\"\nprintf '0|0||claude\\n'\n"
	if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(shim), 0o700); err != nil {
		t.Fatal(err)
	}
	options := testPRLoopOptions()
	options.PollInterval = time.Millisecond
	options.TaskReceiptTimeout = 200 * time.Millisecond
	err := waitForTaskReceipt(context.Background(), tmux.NewExecutor(), "%1", dir, "generic PR", options, time.Now(), io.Discard)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "receipt still pending") {
		t.Fatalf("an interrupted probe changed the pane status: %v", err)
	}
}

func TestPRLoopChecksDraftAgentThatReturnsToItsPrompt(t *testing.T) {
	dir := t.TempDir()
	const gh = `#!/bin/sh
printf '{"data":{"resource":{"number":333,"state":"OPEN","isDraft":%s,"isInMergeQueue":false,"headRefOid":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","baseRef":{"target":{"oid":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}},"draftTransitions":{"nodes":[{"id":"%s"}]}}}}' "$TMUXAI_TEST_DRAFT_IDLE_STATE" "$TMUXAI_TEST_DRAFT_IDLE_EVENT"
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(gh), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ps"), []byte("#!/bin/sh\nprintf '12345\n'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	const border = "──────────────────────"
	const footer = "\n~/repo (draft)\n0.0%/272k (auto)"
	const idle = border + "\n\n" + border + footer
	const working = "── ⠋ Working ────────\n\n" + border + footer
	// Styled captures from Claude and Codex: placeholders are faint, typed text is not.
	const claudeRule = "\x1b[38;5;244m────────────────────────────────"
	const claudeFooter = "\x1b[0m" + claudeRule + "\n\x1b[39m  Opus | effort:high\n  ⏵⏵ auto mode on"
	const claudePlaceholder = claudeRule + "\n\x1b[39m❯ \x1b[2mTry \"create a util logging.py that…\"\n" + claudeFooter
	const claudeCursorPlaceholder = claudeRule + "\n\x1b[39m❯\u00a0\x1b[7mT\x1b[27;2mry \"fix typecheck errors\"\n" + claudeFooter
	const claudeTyped = claudeRule + "\n\x1b[39m❯ fix the bug\n" + claudeFooter
	claudeMultiline := border + "\n❯\n  existing second line\n" + border + "\n  Opus | effort:high\n  ⏵⏵ auto mode on"
	const codexRule = "\x1b[38;2;128;128;128m────────────────────────────────"
	const codexFooter = "\n" + codexRule + "\n\x1b[39m  \x1b[38;5;3mGPT medium\x1b[39m · Context 0% used\n  \x1b[1m?\x1b[0m for shortcuts"
	const codexPlaceholder = codexRule + "\n\x1b[1m\x1b[39m›\x1b[0m \x1b[2mAsk Codex to do anything\x1b[0m      " + codexFooter
	const openCodeDraft = "      ┃\n      ┃  Ask anything… and send this change\n      ┃\n" +
		"      ┃  Build · Model\n      ╹▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀\n      tab agents  ctrl+p commands"
	const codexTyped = codexRule + "\n\x1b[1m\x1b[39m›\x1b[0m fix the bug      " + codexFooter

	for _, tc := range []struct {
		name, liveDraft  string
		screens          []string
		wantError        string
		wantNudges       int
		changeAfterPaste string
	}{
		{"abandoned Draft after reminders", "true", []string{working, idle, idle, idle, idle, idle, idle}, "after 2 reminders", 2, ""},
		{"reminded agent resumes", "true", []string{working, idle, idle, working}, "", 1, ""},
		{"working resets the idle timer", "true", []string{idle, working, idle}, "", 0, ""},
		{"agy composer stays visible while working", "true", []string{agyRunningFixture, agyWaitingForSubagentFixture, agyWaitingForTimerFixture}, "", 0, ""},
		{"Ready appears before the reminder", "false", []string{idle, idle}, "", 0, ""},
		{"client is attached", "true", []string{idle, idle}, "is attached, linked, or not accepting input", 0, "attached"},
		{"assignment changes after paste", "true", []string{idle, idle}, "new Draft assignment", 0, "assignment"},
		{"user text appears before the reminder echo", "true", []string{idle, idle}, "does not contain just the reminder", 0, "text"},
		{"OpenCode input starts with a placeholder prefix", "true", []string{openCodeDraft, openCodeDraft}, "unsent text in its composer", 0, ""},
		{"pane changes after paste", "true", []string{idle, idle}, "Draft pane %7 changed", 0, "pane"},
		{"pane changes after GitHub verification", "true", []string{idle, idle}, "changed after verification", 0, "submit"},
		{"Claude placeholder", "true", []string{claudePlaceholder, claudePlaceholder}, "", 1, ""},
		{"Claude cursor on placeholder", "true", []string{claudeCursorPlaceholder, claudeCursorPlaceholder}, "", 1, ""},
		{"Codex placeholder", "true", []string{codexPlaceholder, codexPlaceholder}, "", 1, ""},
		{"Claude composer holds typed text", "true", []string{claudeTyped, claudeTyped}, "unsent text in its composer", 0, ""},
		{"Claude composer holds a second line", "true", []string{claudeMultiline, claudeMultiline}, "unsent text in its composer", 0, ""},
		{"Codex composer holds typed text", "true", []string{codexTyped, codexTyped}, "unsent text in its composer", 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TMUXAI_TEST_DRAFT_IDLE_STATE", tc.liveDraft)
			t.Setenv("TMUXAI_TEST_DRAFT_IDLE_EVENT", "original")
			options := testPRLoopOptions()
			options.GenericPrompts = true
			options.StablePolls = 1
			options.PollInterval = 10 * time.Second
			options.SubmitDelay = 0
			now := time.Unix(0, 0)
			task := &genericPRTask{dir: t.TempDir(), number: options.Number, phase: prDraft, pane: "%7", url: "https://github.com/owner/repo/pull/333"}
			gate := &draftReadyGate{dir: t.TempDir(), number: task.number, url: task.url}
			const identity = "/tmp/test-tmux\n$1\n12345"
			task.resumeDraftEvent = "original"
			task.resumeReceipt = filepath.Join(gate.dir, "active-draft.json")
			receipt, err := json.Marshal(draftTaskReceipt{Dir: task.dir, Pane: task.pane, Identity: identity, DraftEvent: task.resumeDraftEvent})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(task.resumeReceipt, receipt, 0o600); err != nil {
				t.Fatal(err)
			}
			ex := tmux.NewFakeExecutor()
			const identityQuery = "display-message -p -t %7 #{socket_path}\n#{pane_id}\n#{pane_pid}"
			ex.ExecResult[identityQuery] = identity
			ex.ExecResult["display-message -p -t %7 "+paneStateFormat] = "0|0||pi"
			const inputQuery = "display-message -p -t %7 #{session_attached}|#{window_linked}|#{pane_input_off}"
			ex.ExecResult[inputQuery] = "0|0|0"
			if tc.changeAfterPaste == "attached" {
				ex.ExecResult[inputQuery] = "1|0|0"
			}
			pastes := 0
			afterPaste := func(text string) {
				pastes++
				if tc.changeAfterPaste == "text" {
					text = "unsent user draft " + text
				}
				ex.Captures["%7"] = border + "\n" + text + "\n" + border + footer
				switch tc.changeAfterPaste {
				case "assignment":
					t.Setenv("TMUXAI_TEST_DRAFT_IDLE_EVENT", "changed")
				case "pane":
					ex.ExecResult[identityQuery] = "/tmp/test-tmux\n$1\n12346"
				}
			}
			guarded, enters, watchdogs := 0, 0, 0
			styled, pending := "", ""
			locked := false
			ex.ExecHook = func(args []string) (string, bool, error) {
				if strings.Join(args, " ") == "capture-pane -p -e -J -t %7" {
					return styled, true, nil
				}
				switch args[0] {
				case "set-buffer":
					pending = args[3]
				case "run-shell":
					watchdogs++
					restore := args[len(args)-1]
					if !strings.Contains(restore, "##{==:##{"+draftReminderLeaseOption+"}") ||
						!strings.Contains(restore, "select-pane -e") {
						t.Errorf("watchdog cannot restore pane input: %v", args)
					}
				case "send-keys":
					t.Error("reminder sent Enter outside of a guarded tmux command")
				case "if-shell":
					switch action := args[5]; {
					case strings.Contains(action, "paste-buffer"):
						if !locked || !strings.Contains(action, "select-pane -d -t %7") {
							t.Errorf("paste did not preserve input isolation: %v", args)
						}
						afterPaste(pending)
					case strings.Contains(action, "send-keys"):
						guarded++
						if !locked || !strings.Contains(args[4], "#{pane_pid},12345") ||
							!strings.Contains(args[4], "#{pane_current_command},pi") ||
							!strings.Contains(args[4], "#{session_attached},0") ||
							!strings.Contains(args[4], "#{window_linked},0") ||
							!strings.Contains(args[4], "#{pane_input_off},1") ||
							!strings.Contains(args[4], draftReminderLeaseOption) {
							t.Errorf("unexpected guarded submission: %v", args)
						}
						if tc.changeAfterPaste == "submit" {
							return "tmux-ai: Draft reminder guard rejected", true, nil
						}
						locked = false
						enters++
					case strings.Contains(action, "select-pane -d"):
						locked = true
					case strings.Contains(action, "select-pane -e"):
						locked = false
					}
					return "", true, nil
				}
				return "", false, nil
			}
			polls, sends := 0, 0
			var out bytes.Buffer
			err = runPRLoop(context.Background(), options,
				func(context.Context, string, int) (prPhase, error) {
					if polls == len(tc.screens) {
						return prMerged, nil
					}
					return prDraft, nil
				},
				func(context.Context, prPhase, string) error { sends++; return nil }, nil,
				func(ctx context.Context, phase prPhase) (string, error) {
					styled = tc.screens[polls]
					ex.Captures["%7"] = plainPRCapture(styled)
					polls++
					return "", task.checkDraftProgress(ctx, ex, phase, now, gate, options, &out)
				}, nil, nil,
				func(_ context.Context, delay time.Duration) error { now = now.Add(delay); return nil },
				func() time.Time { return now }, &out)
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("expected %q, got %v", tc.wantError, err)
				}
			} else if err != nil || !strings.Contains(out.String(), "merged; stopped") {
				t.Fatalf("expected continued polling, got %v, output = %q", err, out.String())
			}
			if sends != 1 || polls != len(tc.screens) || enters != tc.wantNudges || task.draftNudges != tc.wantNudges {
				t.Fatalf("sends = %d, polls = %d, Enter keys = %d, reminders = %d", sends, polls, enters, task.draftNudges)
			}
			wantGuarded, wantPastes := tc.wantNudges, tc.wantNudges
			if tc.changeAfterPaste == "submit" {
				wantGuarded++
			}
			if tc.changeAfterPaste != "" && tc.changeAfterPaste != "attached" {
				wantPastes++
			}
			if locked {
				t.Error("reminder did not release pane input")
			}
			if guarded != wantGuarded || pastes != wantPastes || watchdogs != wantPastes {
				t.Fatalf("guarded submissions = %d, want %d; pastes = %d and watchdogs = %d, want %d each", guarded, wantGuarded, pastes, watchdogs, wantPastes)
			}
		})
	}
}

func TestGenericPRTaskKeepsDirectoryForLiveAgentAfterError(t *testing.T) {
	for _, tc := range []struct {
		name, state string
		runErr      error
		want        bool
	}{
		{"live agent", "0|0||agy", errors.New("boom"), true},
		{"live agent in copy mode", "1|0|copy-mode|agy", errors.New("boom"), true},
		{"unknown pane state", "", errors.New("boom"), true},
		{"dead pane", "0|1||agy", errors.New("boom"), false},
		{"agent exited to a shell", "0|0||zsh", errors.New("boom"), false},
		{"successful run", "0|0||agy", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := &genericPRTask{dir: t.TempDir(), number: 91, pane: "%7"}
			ex := tmux.NewFakeExecutor()
			ex.ExecResult["display-message -p -t %7 "+paneStateFormat] = tc.state
			var out bytes.Buffer
			if got := task.keepForLiveAgent(context.Background(), ex, tc.runErr, &out); got != tc.want {
				t.Fatalf("keep task directory = %v, want %v; output = %q", got, tc.want, out.String())
			}
			if tc.want != strings.Contains(out.String(), "kept task directory") {
				t.Fatalf("unexpected retention notice: %q", out.String())
			}
		})
	}
}

func TestPRAgentLaunchRespectsCallerDeadline(t *testing.T) {
	for _, tc := range []struct {
		name, stall, session string
		created              bool
	}{
		{name: "created session", stall: "new-session", created: true},
		{name: "existing session", stall: "new-session"},
		{name: "created window", stall: "new-window", session: "$1", created: true},
		{name: "existing ready window", stall: "new-window", session: "$1"},
		{name: "set-option", stall: "set-option"},
		{name: "kill-pane", stall: "kill-pane"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("TMUXAI_TEST_STALL", tc.stall)
			t.Setenv("TMUXAI_TEST_LOG", filepath.Join(dir, "log"))
			t.Setenv("TMUXAI_TEST_CREATED_WINDOW", filepath.Join(dir, "window"))
			if tc.created {
				t.Setenv("TMUXAI_TEST_LAUNCH_CREATED", "yes")
			} else {
				t.Setenv("TMUXAI_TEST_LAUNCH_CREATED", "")
			}
			const shim = `#!/bin/sh
echo "$*" >> "$TMUXAI_TEST_LOG"
if [ "$1" = "$TMUXAI_TEST_STALL" ]; then
  if [ "$TMUXAI_TEST_LAUNCH_CREATED" = yes ]; then
    while [ "$#" -gt 1 ]; do
      if [ "$1" = "-n" ]; then
        printf '%s\n' "$2" > "$TMUXAI_TEST_CREATED_WINDOW"
        break
      fi
      shift
    done
  fi
  exec sleep 6
fi
case "$1" in
  new-session) printf '$1 %%1\n' ;;
  new-window) printf '%%2\n' ;;
  list-windows)
    printf '@1|draft\n@9|ready\n@8|review\n'
    if [ -f "$TMUXAI_TEST_CREATED_WINDOW" ]; then
      printf '@12|%s\n' "$(cat "$TMUXAI_TEST_CREATED_WINDOW")"
    fi ;;
esac
`
			if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(shim), 0o700); err != nil {
				t.Fatal(err)
			}
			options := testPRLoopOptions()
			agents := &managedPRAgents{executor: tmux.NewExecutor(), options: options, out: io.Discard, checkout: dir, session: tc.session}
			if tc.session != "" {
				agents.panes = map[prPhase]string{prDraft: "%1"}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			started := time.Now()
			var err error
			if tc.stall == "kill-pane" {
				<-ctx.Done()
				err = killPRPane(ctx, agents.executor, "%1")
			} else {
				_, err = agents.launchAgent(ctx, 33, prReady, "test-agent")
			}
			if !errors.Is(err, context.DeadlineExceeded) || time.Since(started) > 3*time.Second {
				t.Fatalf("%s: launch held the runner for %s: %v", tc.stall, time.Since(started), err)
			}
			log, _ := os.ReadFile(filepath.Join(dir, "log"))
			if !strings.Contains(string(log), tc.stall) {
				t.Fatalf("test missed the stalled %s command:\n%s", tc.stall, log)
			}
			if got := strings.Contains(string(log), "kill-window -t @12\n"); got != tc.created {
				t.Fatalf("interrupted launch cleanup = %t, want %t:\n%s", got, tc.created, log)
			}
			for _, command := range []string{"kill-session ", "kill-window -t @1\n", "kill-window -t @9\n", "kill-window -t @8\n"} {
				if strings.Contains(string(log), command) {
					t.Fatalf("cleanup could close an existing window:\n%s", log)
				}
			}
		})
	}
}

// Issue #48: a Draft agent skipped a receipt step that sat on the last line,
// after a long review follow-up. The step now leads the task, is repeated at
// the end, and is named in the pasted pointer.
func TestAgentTaskPutsReceiptFirst(t *testing.T) {
	receipt := "/tmp/task/received"
	body := strings.Repeat("Reviewed HEAD abc: long finding.\n", 50)
	document := agentTaskDocument(body, receipt)
	step := "create the empty directory " + strconv.Quote(receipt) + " to confirm receipt"
	first := strings.Index(document, step)
	if first < 0 || first > strings.Index(document, body) {
		t.Fatalf("receipt step does not precede the task:\n%s", document[:200])
	}
	if !strings.HasPrefix(document, "Receipt first:") {
		t.Fatalf("task does not open with the receipt step: %q", document[:40])
	}
	if !strings.Contains(document[strings.Index(document, body)+len(body):], strconv.Quote(receipt)) {
		t.Fatal("task does not repeat the receipt step after the body")
	}
	for _, publish := range []bool{false, true} {
		pointer := agentTaskPointer("generic PR", "/tmp/task/prompt.txt", "", publish)
		if !strings.Contains(pointer, `"/tmp/task/prompt.txt"`) || !strings.Contains(pointer, "confirm receipt") {
			t.Fatalf("pointer does not name the task and its receipt step: %q", pointer)
		}
		if strings.Contains(pointer, "wait up to one minute") != publish {
			t.Fatalf("pointer publish wait = %v, want %v: %q", !publish, publish, pointer)
		}
		if strings.HasPrefix(pointer, "Read the entire tmux-ai generic") {
			t.Fatalf("pointer kept the generic prefix: %q", pointer)
		}
	}
}

func addProjectGuidance(t *testing.T, repo string, skills bool) {
	t.Helper()
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		checkoutGit(t, repo, "add", name)
	}
	guide := "Check the diff against the issue."
	if skills {
		guide += " For each stage follow the Skill in stages.md."
		write("stages.md", "Implement the issue and open a Draft. Fix findings and submit a candidate. Review independently. Merge when Ready.")
	}
	write("AGENTS.md", guide)
	checkoutGit(t, repo, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "Add project guidance")
}

func TestBuiltInProjectSkills(t *testing.T) {
	for name, prompt := range map[string]string{
		"issue": (githubForge{}).implementationPrompt(issueLoopRepository{}, "url", 12, "blocked", false),
		"draft": genericDraftPRPrompt, "review": draftReviewRules,
		"ready": genericReadyPRPrompt, "label ready": genericLabelReadyPRPrompt,
		"supplemental review": supplementalReviewRules,
	} {
		if !strings.Contains(prompt, "find, read and follow") || !strings.Contains(prompt, "Skill or workflow for your assigned stage") ||
			!strings.Contains(prompt, "stop where this task says to stop") {
			t.Errorf("%s lacks stage-specific guidance or its stopping rule", name)
		}
	}
}

// Agents must not treat unreadable branch protection settings as missing
// evidence: a token without admin access gets 403 there, and the runner reads
// the base branch's required checks itself.
func TestBuiltInPromptsSkipBranchProtection(t *testing.T) {
	for name, prompt := range map[string]string{
		"draft": genericDraftPRPrompt, "ready": genericReadyPRPrompt, "label ready": genericLabelReadyPRPrompt,
	} {
		if !strings.Contains(prompt, branchProtectionNotice) || strings.Contains(prompt, "branch rules") {
			t.Fatalf("%s prompt still asks for branch rules: %q", name, prompt)
		}
	}
}

// One developer may author, review and merge with a single GitHub account,
// which cannot approve its own PR, and a sandboxed reviewer often cannot run
// the tests. The built-in prompts must not make either a blocker.
func TestBuiltInPromptsSupportOneAccountAndSandboxedReview(t *testing.T) {
	for name, prompt := range map[string]string{
		"draft": genericDraftPRPrompt, "ready": genericReadyPRPrompt, "label ready": genericLabelReadyPRPrompt,
	} {
		if !strings.Contains(prompt, singleAccountNotice) || strings.Contains(prompt, "obtain any required review") {
			t.Fatalf("%s prompt may wait for a GitHub approval: %q", name, prompt)
		}
	}
	for name, prompt := range map[string]string{"ready": genericReadyPRPrompt, "label ready": genericLabelReadyPRPrompt} {
		if !strings.Contains(prompt, reviewEvidenceNotice) {
			t.Fatalf("%s prompt may demand evidence the reviewer cannot produce: %q", name, prompt)
		}
	}
}

// Built-in prompts keep reviews in proportion and repairs minimal, so a PR
// does not grow a new mechanism for every case a reviewer can construct.
func TestBuiltInPromptsKeepReviewsProportionateAndRepairsMinimal(t *testing.T) {
	for _, tc := range []struct {
		name, prompt string
		want         []string
	}{
		{name: "draft", prompt: genericDraftPRPrompt, want: []string{minimalRepairNotice, singleAccountNotice}},
		{name: "ready", prompt: genericReadyPRPrompt, want: []string{proportionateReviewNotice, reviewEvidenceNotice, singleAccountNotice}},
		{name: "label ready", prompt: genericLabelReadyPRPrompt, want: []string{proportionateReviewNotice, reviewEvidenceNotice, singleAccountNotice}},
		{name: "independent Draft review", prompt: draftReviewRules,
			want: []string{proportionateReviewNotice, reviewEvidenceNotice, branchProtectionNotice, "Evaluate every saved finding", "Only review."}},
		{name: "supplemental review", prompt: supplementalReviewRules,
			want: []string{proportionateReviewNotice, "Only review.", "Post your findings", "Do not approve or request changes"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, want := range tc.want {
				if !strings.Contains(tc.prompt, want) {
					t.Errorf("prompt lacks %q:\n%s", want, tc.prompt)
				}
			}
		})
	}
	// The reviewer rules never ask for more machinery, and the repair rules
	// never ask the implementer to absorb other work.
	for _, phrase := range []string{"new persisted state, fields, flags or special cases", "unmerged revisions of the same PR", "only follow-ups remain"} {
		if !strings.Contains(proportionateReviewNotice, phrase) {
			t.Errorf("review rules lack %q", phrase)
		}
	}
	for _, phrase := range []string{"smallest change", "stop patching case by case", "Do not merge another PR's or issue's work"} {
		if !strings.Contains(minimalRepairNotice, phrase) {
			t.Errorf("repair rules lack %q", phrase)
		}
	}
}

// PR #90: Codex's auto review refused gh pr merge because the authorization
// was only in the task file. A Ready task that may merge says so in the
// pasted text, which is the user message the reviewer reads.
func TestReadyTaskPointerAuthorizesMerge(t *testing.T) {
	const url = "https://github.com/owner/repo/pull/90"
	for _, tc := range []struct {
		name      string
		phase     prPhase
		label     string
		authorize bool
	}{
		{name: "merging Ready task", phase: prReady, authorize: true},
		{name: "label-only Ready task", phase: prReady, label: "ready-to-merge"},
		{name: "Draft task", phase: prDraft},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := &genericPRTask{number: 90, phase: tc.phase, url: url}
			note := task.mergeAuthorization(prLoopOptions{ReadyToMergeLabel: tc.label})
			pointer := agentTaskPointer("generic PR", "/tmp/task/prompt.txt", note, false)
			authorized := strings.Contains(pointer, "I authorize you to merge or enqueue PR #90 ("+url+")")
			if authorized != tc.authorize {
				t.Fatalf("pointer authorizes merge = %v, want %v: %q", authorized, tc.authorize, pointer)
			}
			if tc.authorize && !strings.Contains(pointer, "--match-head-commit") {
				t.Fatalf("authorization does not bind the reviewed HEAD: %q", pointer)
			}
			if !strings.HasPrefix(pointer, "Read the entire tmux-ai PR task at \"/tmp/task/prompt.txt\"") {
				t.Fatalf("pointer = %q", pointer)
			}
		})
	}
}

// A reused Draft pane acknowledged the repair in its new directory but wrote
// the candidate to the previous round's path after a long review follow-up.
func TestDraftRepairNamesCurrentHandoff(t *testing.T) {
	ex := tmux.NewFakeExecutor()
	ex.ExecResult["display-message -p -t %1 "+paneStateFormat] = "0|0||agent"
	options := testPRLoopOptions()
	options.Number = 0
	options.SubmitDelay = 0
	var previous string
	for range 2 {
		task := &genericPRTask{dir: t.TempDir(), phase: prDraft, number: 257}
		if err := os.Mkdir(filepath.Join(task.dir, "received"), 0o700); err != nil {
			t.Fatal(err)
		}
		prompt := genericDraftPRPrompt + strings.Repeat("\nSaved review finding.", 50)
		if err := task.send(t.Context(), ex, "%1", prompt, options, io.Discard, nil); err != nil {
			t.Fatal(err)
		}
		pointer := ex.SendLinesCalls[len(ex.SendLinesCalls)-1].Content
		path := strconv.Quote(filepath.Join(task.dir, draftVerifiedFile))
		if !strings.Contains(pointer, strconv.Quote(filepath.Join(task.dir, "prompt.txt"))) ||
			!strings.Contains(pointer, "draft-candidate begin and submit for this prompt.txt only") || previous != "" && strings.Contains(pointer, previous) {
			t.Fatalf("Draft pointer must name only the current candidate path %s: %s", path, pointer)
		}
		data, err := os.ReadFile(filepath.Join(task.dir, "prompt.txt"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), "read back "+path) || !strings.Contains(string(data), "previous task") {
			t.Fatalf("missing current-task read-back instruction: %s", task.readyCandidateInstructions())
		}
		previous = task.dir
	}
}
