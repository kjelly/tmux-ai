package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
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
					return task.checkDraftProgress(ctx, ex, prDraft, now)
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
if [ "$1" = display-message ] && [ "$5" = "$(printf '#{socket_path}\n#{session_id}\n#{pane_pid}')" ]; then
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
	if err := sendAgentTask(context.Background(), tmux.NewExecutor(), "%1", dir, "generic PR", "review PR 33", options, io.Discard,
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
if [ "$1" = display-message ] && [ "$5" = "$(printf '#{socket_path}\n#{session_id}\n#{pane_pid}')" ]; then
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
printf '{"data":{"resource":{"number":333,"state":"OPEN","isDraft":%s,"isInMergeQueue":false,"headRefOid":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}}' "$TMUXAI_TEST_DRAFT_IDLE_STATE"
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(gh), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	const border = "──────────────────────"
	const footer = "\n~/repo (draft)\n0.0%/272k (auto)"
	const idle = border + "\n\n" + border + footer
	const working = "── ⠋ Working ────────\n\n" + border + footer

	for _, tc := range []struct {
		name, liveDraft string
		screens         []string
		wantError       bool
	}{
		{"abandoned Draft", "true", []string{working, idle, idle}, true},
		{"working resets the idle timer", "true", []string{idle, working, idle}, false},
		{"agy composer stays visible while working", "true", []string{agyRunningFixture, agyWaitingForSubagentFixture, agyWaitingForTimerFixture}, false},
		{"Ready appears before the stop", "false", []string{idle, idle}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TMUXAI_TEST_DRAFT_IDLE_STATE", tc.liveDraft)
			options := testPRLoopOptions()
			options.GenericPrompts = true
			options.StablePolls = 1
			options.PollInterval = 10 * time.Second
			now := time.Unix(0, 0)
			task := &genericPRTask{number: options.Number, phase: prDraft, pane: "%7", url: "https://github.com/owner/repo/pull/333"}
			ex := tmux.NewFakeExecutor()
			ex.ExecResult["display-message -p -t %7 "+paneStateFormat] = "0|0||pi"
			polls, sends := 0, 0
			var out bytes.Buffer
			err := runPRLoop(context.Background(), options,
				func(context.Context, string, int) (prPhase, error) {
					if polls == len(tc.screens) {
						return prMerged, nil
					}
					return prDraft, nil
				},
				func(context.Context, prPhase, string) error { sends++; return nil }, nil,
				func(ctx context.Context, phase prPhase) (string, error) {
					ex.Captures["%7"] = tc.screens[polls]
					polls++
					return "", task.checkDraftProgress(ctx, ex, phase, now)
				}, nil, nil,
				func(_ context.Context, delay time.Duration) error { now = now.Add(delay); return nil },
				func() time.Time { return now }, &out)
			if tc.wantError {
				if err == nil || !strings.Contains(err.Error(), "pane %7 returned to its input prompt without a handoff or blocker report") {
					t.Fatalf("expected a Draft completion error, got %v", err)
				}
			} else if err != nil || !strings.Contains(out.String(), "merged; stopped") {
				t.Fatalf("expected continued polling, got %v, output = %q", err, out.String())
			}
			if sends != 1 || polls != len(tc.screens) {
				t.Fatalf("sends = %d, pane polls = %d", sends, polls)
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
