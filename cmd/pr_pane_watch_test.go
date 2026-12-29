package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/llmore/tmux-ai/internal/ollama"
	"github.com/llmore/tmux-ai/internal/tmux"
)

const agyComposerFixture = "────────────────────────────────────────────────────────────\n>\n────────────────────────────────────────────────────────────\n"
const agyRunningFixture = agyComposerFixture + "esc to cancel               Orchestrator · Gemini 4 Neon · medium"
const agyWaitingForSubagentFixture = agyComposerFixture + "  ● Agent(research) Reading file · 31s\n" +
	"────────────────────────────────────────────────────────────\n? for shortcuts  Orchestrator · Gemini 4 Neon · medium · 1 subagent(s)"
const agyWaitingForTimerFixture = agyComposerFixture + "  ● [08:15:21] 5m timer running\n" +
	"────────────────────────────────────────────────────────────\n? for shortcuts  Orchestrator · Gemini 4 Neon · medium · 1 task(s) · /tasks"

func TestInspectPRPaneScreenAgy(t *testing.T) {
	for _, tc := range []struct {
		name, screen string
		want         prPaneActivity
	}{
		{"running with visible input prompt", "⣟ Running command... 1s\n" + agyRunningFixture, prPaneWorking},
		{"running in narrow pane", agyComposerFixture + "esc to cancel", prPaneWorking},
		{"running with a subagent panel", agyComposerFixture + "  ● Agent(research) Reading file · 31s\n" +
			"────────────────────────────────────────────────────────────\nesc to cancel  Orchestrator · Gemini 4 Neon · medium · 1 subagent(s)", prPaneWorking},
		{"idle shortcut while subagent is working", agyWaitingForSubagentFixture, prPaneWorking},
		{"completed subagent", strings.Replace(agyWaitingForSubagentFixture, "● Agent(research) Reading file · 31s", "✓ Agent(research) Done", 1), prPanePrompt},
		{"idle shortcut while CI timer is running", agyWaitingForTimerFixture, prPaneWorking},
		{"completed timer", strings.Replace(agyWaitingForTimerFixture, "5m timer running", "5m timer complete", 1), prPanePrompt},
		{"idle", agyComposerFixture + "? for shortcuts             Orchestrator · Gemini 4 Neon · medium", prPanePrompt},
		{"cancel text in transcript", "esc to cancel\n" + agyComposerFixture + "? for shortcuts", prPanePrompt},
		{"approval stays actionable", "Would you like to run this command?\n" + agyRunningFixture, prPaneNeedsInput},
	} {
		t.Run(tc.name, func(t *testing.T) {
			activity, _ := inspectPRPaneScreen(tc.screen)
			if activity != tc.want || managedPRStartupReady(tc.screen) != (tc.want == prPanePrompt) {
				t.Fatalf("activity = %v, want %v", activity, tc.want)
			}
		})
	}
}

func TestInspectPRPaneScreenClaude(t *testing.T) {
	const composer = "────────────────────────────────────────────────────────────\n❯\u00a0\n────────────────────────────────────────────────────────────\n"
	const footer = "ubuntu@my-main:~/tmux-ai (fix/draft-handoffs-and-pane…)\n"
	for _, tc := range []struct {
		name, screen string
		want         prPaneActivity
	}{
		{"working with agents shortcut", "✻ Puttering… (32s · ↓ 2.3k tokens)\n\n" + composer + footer +
			"⏵⏵ auto mode on (shift+tab to cycle) · PR #32 · esc to interrupt · ← 2 agen…", prPaneWorking},
		{"idle with agents shortcut", composer + footer +
			"⏵⏵ auto mode on (shift+tab to cycle) · PR #32 · ← 2 agents", prPanePrompt},
		{"prompt with a running background shell", "✻ Crunched for 38s · done 8:10 PM · 1 shell still running\n\n" + composer + footer +
			"⏵⏵ auto mode on · PR #32 · 1 shell · ← 2 agents · ↓ to manage", prPaneWorking},
		{"truncated footer with background shells", composer + footer +
			"⏵⏵ auto mode on · PR #32 · 2 shells", prPaneWorking},
		{"prompt with a background shell and monitor", composer + footer +
			"⏵⏵ auto mode on · PR #33 · 1 shell, 1 monitor · ← 2 agents · ↓ to manage", prPaneWorking},
		{"prompt with only a running monitor", composer + footer +
			"⏵⏵ auto mode on · PR #33 · 1 monitor · ← 2 agents · ↓ to manage", prPaneWorking},
		{"completed background shells with stale transcript", "✻ Crunched for 38s · done 8:10 PM · 1 shell still running\n\n" + composer + footer +
			"⏵⏵ auto mode on · PR #32 · ← 2 agents", prPanePrompt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			activity, _ := inspectPRPaneScreen(tc.screen)
			if activity != tc.want || managedPRStartupReady(tc.screen) != (tc.want == prPanePrompt) {
				t.Fatalf("activity = %v, want %v", activity, tc.want)
			}
		})
	}
}

func TestPRPaneIdleWaitsForAStablePrompt(t *testing.T) {
	const composer = "\n────────────────────────────────────────────────────\n› Ask Codex to do anything\n────────────────────────────────────────────────────\n"
	const working = "• Reviewing approval request (1m 05s • esc to interrupt) · 1 background termina…" + composer
	var idle prPaneIdle
	start := time.Now()
	for _, tc := range []struct {
		at     time.Duration
		screen string
		want   bool
	}{
		{0, working, false},
		{12 * time.Second, working, false},
		{13 * time.Second, "Running git diff…" + composer, false},
		{24 * time.Second, "Verifying CI…" + composer, false},
		{34 * time.Second, working, false},
		{44 * time.Second, "Review complete" + composer, false},
		{54 * time.Second, "Review complete" + composer, true},
	} {
		if got := idle.settled(tc.screen, start.Add(tc.at)); got != tc.want {
			t.Fatalf("settled at %s = %t, want %t", tc.at, got, tc.want)
		}
	}
}

func TestInspectPRPaneScreenOpenCode(t *testing.T) {
	const border = "╹" + "▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀"
	home := "      ┃\n      ┃  Ask anything… \"Fix a TODO in the codebase\"\n      ┃\n" +
		"      ┃  Build · glm-5.4:cloud Ollama\n      " + border + "\n" +
		"                              tab agents  ctrl+p commands\n" + strings.Repeat("\n", 14) + "  ~/hufu1  ⊙ 2 MCP /status  1.19.6"
	session := "Reply from the agent\n  ┃\n  ┃\n  ┃\n  ┃  Build · Local Test\n  " + border + "\n"
	idle := session + "  ~/hufu1                                  9.2K (0%)  ctrl+p commands          Sidebar"
	for _, tc := range []struct {
		name, screen string
		want         prPaneActivity
	}{
		{"home", home, prPanePrompt},
		{"idle session", idle, prPanePrompt},
		{"working", session + "   ■■■⬝⬝⬝ esc interrupt                shift+tab agents  ctrl+p commands", prPaneWorking},
		{"retrying", session + "   ■■■⬝⬝⬝ [retrying in 2s attempt #1]    esc interrupt", prPaneWorking},
		{"interrupt confirmation", session + "   ■■■⬝⬝⬝ esc again to interrupt", prPaneWorking},
		{"draft text already entered", strings.Replace(idle, "  ┃\n  ┃\n", "  ┃\n  ┃  Unsaved text\n", 1), prPaneNeedsInput},
		{"command palette", "Search commands                         esc\n" + home, prPaneNeedsInput},
		{"permission dialog", "△ Permission required\n# Edit file\n  Allow once   Always allow   Reject", prPaneUnknown},
		{"transcript mentioning OpenCode", "Example:\n┃  Ask anything…\ntab agents  ctrl+p commands", prPaneUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if activity, _ := inspectPRPaneScreen(tc.screen); activity != tc.want {
				t.Fatalf("activity = %v, want %v", activity, tc.want)
			}
			if got := managedPRStartupReady(tc.screen); got != (tc.want == prPanePrompt) {
				t.Fatalf("startup readiness = %t, want activity %v", got, tc.want)
			}
		})
	}
}

func TestInspectPRPaneScreenPi(t *testing.T) {
	const border = "────────────────────────────────────────────────────────────────────────────────"
	const footer = "\n~/nfs/github/hufu1 (fix/review)\n0.0%/272k (auto)          (openai) gpt-6.2-sol • medium"
	idle := border + "\n\n" + border + footer
	for _, tc := range []struct {
		name, screen string
		want         prPaneActivity
	}{
		{"startup", "Pi v1.8.0\n\n" + idle, prPanePrompt},
		{"after a turn", "Review complete\n" + border + "\n\n" + border +
			"\n/home/ubuntu/hufu1\n↑18k ↓2.5k R21k  8.4%/272k    gpt-6.2-sol\nextension status", prPanePrompt},
		{"working", "── ⠋ Working… (esc to interrupt) ─────\n\n" + border + footer, prPaneWorking},
		{"unsent input", border + "\n> Draft message\n" + border + footer, prPaneNeedsInput},
		{"multiline input", border + "\nFirst line\n\n" + border + footer, prPaneNeedsInput},
		{"approval", "Do you want to proceed?\n" + idle, prPaneNeedsInput},
		{"unrelated borders", border + "\n\n" + border + "\nSome other application\n0.0%/272k", prPaneUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if activity, _ := inspectPRPaneScreen(tc.screen); activity != tc.want {
				t.Fatalf("activity = %v, want %v", activity, tc.want)
			}
			if got := managedPRStartupReady(tc.screen); got != (tc.want == prPanePrompt) {
				t.Fatalf("startup readiness = %t, want activity %v", got, tc.want)
			}
		})
	}
}

func TestPRPaneWatchReportsActivityAndAlerts(t *testing.T) {
	ex := tmux.NewFakeExecutor()
	for _, id := range []string{"%1", "%2"} {
		ex.ExecResult["display-message -p -t "+id+" "+paneStateFormat] = "0|0||codex"
	}
	var out bytes.Buffer
	watch := prPaneWatch{executor: ex, number: 333, out: &out}
	for _, sample := range []struct {
		screen string
		want   string
		alerts int
	}{
		{"› Ask anything", "waiting for signs of activity", 0},
		{"• Working (1s • esc to interrupt)\n› Ask anything", "agent shows a running indicator", 0},
		{"• Working (2s • esc to interrupt)\n› Ask anything", "", 0},
		{"Running tests\n• Working (3s • esc to interrupt)\n› Ask anything", "visible output changed", 0},
		{"Running tests\n• Working (4s • esc to interrupt)\n│ Would you like to run the following command? │", "waiting for approval or input", 1},
		{"Running tests\n• Working (5s • esc to interrupt)\n│ Would you like to run the following command? │", "", 0},
		{"Running tests\n• Working (6s • esc to interrupt)\n› Ask anything", "agent shows a running indicator", 0},
		{"Tests finished\n❯\u00a0Try reviewing a PR", "agent returned to an input prompt", 1},
		{"Tests finished\n❯\u00a0Try reviewing a PR", "", 0},
	} {
		out.Reset()
		ex.Captures["%1"] = sample.screen
		if err := watch.poll(context.Background(), prDraft, "%1", time.Now()); err != nil {
			t.Fatal(err)
		}
		if got := out.String(); (sample.want == "" && got != "") || !strings.Contains(got, sample.want) || strings.Count(got, "\a") != sample.alerts {
			t.Fatalf("screen %q produced %q, want %q with %d alert(s)", sample.screen, got, sample.want, sample.alerts)
		}
	}

	out.Reset()
	ex.Captures["%2"] = "❯ "
	if err := watch.poll(context.Background(), prReady, "%2", time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "ready pane %2: input prompt visible") || strings.Contains(got, "\a") {
		t.Fatalf("new phase inherited earlier activity: %q", got)
	}

	out.Reset()
	ex.ExecResult["display-message -p -t %2 "+paneStateFormat] = "0|0||bash"
	if err := watch.poll(context.Background(), prReady, "%2", time.Now()); err != nil {
		t.Fatalf("watcher stopped before giving GitHub time to update: %v", err)
	}
	if err := watch.poll(context.Background(), prReady, "%2", time.Now()); err == nil || !strings.Contains(err.Error(), "agent returned to a shell") {
		t.Fatalf("watcher missed repeated shell observations: %v", err)
	}
	if got := out.String(); !strings.Contains(got, "foreground process is a shell") || strings.Count(got, "\a") != 1 {
		t.Fatalf("shell should trigger one alert: %q", got)
	}
}

func TestPRPaneWatchFollowsStablePhase(t *testing.T) {
	for _, dryRun := range []bool{false, true} {
		o := testPRLoopOptions()
		o.Observe, o.DryRun = true, dryRun
		observations := phaseObservations(prDraft, prDraft, prReady, prDraft, prReady, prReady, prReady, prMerged)
		observations[6] = prObservation{err: &prQueryError{errors.New("network unavailable")}}
		index := 0
		var sent, watched []prPhase
		err := runPRLoop(context.Background(), o,
			func(context.Context, string, int) (prPhase, error) {
				if index >= len(observations) {
					t.Fatal("polling continued after merge")
				}
				observation := observations[index]
				index++
				return observation.phase, observation.err
			},
			func(_ context.Context, phase prPhase, _ string) error { sent = append(sent, phase); return nil },
			nil,
			func(_ context.Context, phase prPhase) (string, error) {
				watched = append(watched, phase)
				return "", nil
			},
			nil, nil, func(context.Context, time.Duration) error { return nil }, time.Now, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		if dryRun {
			if len(sent) != 0 || len(watched) != 0 {
				t.Fatalf("dry run contacted panes: sent=%v watched=%v", sent, watched)
			}
		} else if !reflect.DeepEqual(sent, []prPhase{prReady}) || !reflect.DeepEqual(watched, []prPhase{prDraft, prDraft, prReady}) {
			t.Fatalf("sent=%v watched=%v", sent, watched)
		}
	}
}

func TestDraftWatchUnknownOwnerKeepsHandoff(t *testing.T) {
	ex := tmux.NewFakeExecutor()
	watch := prPaneWatch{executor: ex, number: 333, out: io.Discard, quiet: true}
	task := &genericPRTask{phase: prDraft, resumeReceipt: "active-draft.json"}
	if err := watch.poll(t.Context(), prDraft, "%1", time.Now()); err != nil {
		t.Fatal(err)
	}
	err := watch.poll(t.Context(), prDraft, "%1", time.Now())
	if !errors.Is(err, errDraftPaneUnverified) || !task.canResumeDraftAfter(t.Context(), err) {
		t.Fatalf("unavailable pane lost Draft recovery: %v", err)
	}
}

func TestPRLoopAgentExitVersusMergeTrain(t *testing.T) {
	for _, enqueued := range []bool{false, true} {
		ex := tmux.NewFakeExecutor()
		ex.ExecResult["display-message -p -t %1 "+paneStateFormat] = "0|1||"
		watch := prPaneWatch{executor: ex, number: 333, out: io.Discard, quiet: true}
		o := testPRLoopOptions()
		o.StablePolls = 1
		phases := []prPhase{prReady, prReady}
		if enqueued {
			phases = []prPhase{prReady, prQueued, prQueued, prMerged}
		}
		sent := 0
		err := runPRLoop(context.Background(), o,
			func(context.Context, string, int) (prPhase, error) {
				if len(phases) == 0 {
					t.Fatal("unexpected additional PR query")
				}
				phase := phases[0]
				phases = phases[1:]
				return phase, nil
			},
			func(context.Context, prPhase, string) error { sent++; return nil },
			nil,
			func(ctx context.Context, phase prPhase) (string, error) {
				return "", watch.poll(ctx, phase, "%1", time.Now())
			},
			nil, nil, func(context.Context, time.Duration) error { return nil }, time.Now, io.Discard)
		if enqueued && err != nil || !enqueued && (err == nil || !strings.Contains(err.Error(), "agent exited")) {
			t.Fatalf("enqueued=%v: unexpected result %v", enqueued, err)
		}
		if sent != 1 || len(ex.CaptureCalls) != 0 {
			t.Fatalf("enqueued=%v: dispatches=%d, captures=%v", enqueued, sent, ex.CaptureCalls)
		}
	}
}

func TestPRPaneIdleDiagnosisIsAdvisory(t *testing.T) {
	ex := tmux.NewFakeExecutor()
	ex.ExecResult["display-message -p -t %1 "+paneStateFormat] = "0|0||codex"
	client := ollama.NewFakeClient()
	for _, content := range []string{`{"state":"needs_input","summary":"Waiting on GitHub login"}`, `{"state":"merged","summary":"Claim of success"}`} {
		client.Responses = append(client.Responses, ollama.ChatResponse{Message: ollama.Message{Content: content}})
	}
	var out bytes.Buffer
	watch := prPaneWatch{executor: ex, number: 333, out: &out, quiet: true, diagnoseAfter: time.Second,
		diagnose: func(ctx context.Context, screen string) (prPaneDiagnosis, error) {
			return diagnosePRPane(ctx, client, screen)
		}}
	start := time.Unix(100, 0)
	for second, screen := range []string{
		"Sign-in dialog\n• Working (1s • esc to interrupt)",
		"Sign-in dialog\n• Working (2s • esc to interrupt)",
		"Sign-in dialog\n• Working (3s • esc to interrupt)",
		"New output",
		"New output",
	} {
		ex.Captures["%1"] = screen
		if err := watch.poll(context.Background(), prReady, "%1", start.Add(time.Duration(second)*time.Second)); err != nil {
			t.Fatalf("diagnosis changed control flow: %v", err)
		}
	}
	if len(client.Calls) != 2 || len(client.Calls[0].Tools) != 0 ||
		!strings.Contains(out.String(), "diagnostic (needs_input): Waiting on GitHub login") ||
		!strings.Contains(out.String(), "diagnostic unavailable: invalid diagnostic state") || len(ex.SendLinesCalls) != 0 {
		t.Fatalf("unexpected diagnosis calls or output: %d, %s", len(client.Calls), out.String())
	}
}

func TestPRPaneSystemOneDiagnosisFollowsVisibleProgress(t *testing.T) {
	ex := tmux.NewFakeExecutor()
	ex.ExecResult["display-message -p -t %1 "+paneStateFormat] = "0|0||agy"
	started := make(chan prPaneEvidence, 2)
	release := make(chan struct{})
	var out bytes.Buffer
	watch := prPaneWatch{executor: ex, number: 333, out: &out, quiet: true,
		diagnoseAfter: time.Minute, systemOneContext: context.Background(),
		systemOne: func(ctx context.Context, evidence prPaneEvidence) (prPaneDiagnosis, error) {
			started <- evidence
			select {
			case <-ctx.Done():
				return prPaneDiagnosis{}, ctx.Err()
			case <-release:
				return prPaneDiagnosis{State: "working", Summary: "model confidence 80%"}, nil
			}
		}}
	t.Cleanup(watch.resetSystemOne)
	now := time.Unix(100, 0)
	poll := func(seconds int, screen string) {
		t.Helper()
		ex.Captures["%1"] = screen
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel() // runPRLoop releases its individual poll context this way.
		if err := watch.poll(ctx, prDraft, "%1", now.Add(time.Duration(seconds)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	early := "⣟ Running command... 4s\n" + agyRunningFixture
	late := "⣷ Running command... 64s\n" + agyRunningFixture
	poll(0, early)
	poll(59, late)
	if watch.systemOneResult != nil {
		t.Fatal("diagnosed before the inactivity threshold")
	}
	poll(60, late)
	select {
	case input := <-started:
		if input.Agent != "agy" || len(input.Observations) != 2 ||
			input.Observations[0] != (prPaneObservation{SecondsAgo: 60, Pane: early}) ||
			input.Observations[1] != (prPaneObservation{Pane: late}) {
			t.Fatalf("unexpected observations: %+v", input)
		}
	case <-time.After(time.Second):
		t.Fatal("diagnosis did not start")
	}
	result := watch.systemOneResult
	poll(61, late)
	if watch.systemOneResult != result || out.Len() != 0 {
		t.Fatalf("poll changed in-flight diagnosis or printed a premature result: %s", &out)
	}
	close(release)
	// Wait for the goroutine to publish, then let the poll consume its result.
	select {
	case completed := <-result:
		inbox := make(chan prSystemOneResult, 1)
		inbox <- completed
		watch.systemOneResult = inbox
	case <-time.After(time.Second):
		t.Fatal("diagnosis did not finish")
	}
	poll(62, late)
	poll(130, late)
	if !strings.Contains(out.String(), "System One diagnostic (working): model confidence 80%") ||
		watch.systemOneResult != nil || len(ex.SendLinesCalls) != 0 {
		t.Fatalf("unexpected repeated or non-advisory diagnosis: %s", &out)
	}
}

func TestPRPaneSystemOneDropsStaleDiagnosis(t *testing.T) {
	ex := tmux.NewFakeExecutor()
	ex.ExecResult["display-message -p -t %1 "+paneStateFormat] = "0|0||agy"
	var out bytes.Buffer
	watch := prPaneWatch{executor: ex, number: 333, out: &out, quiet: true,
		diagnoseAfter: time.Second, systemOne: func(ctx context.Context, _ prPaneEvidence) (prPaneDiagnosis, error) {
			<-ctx.Done()
			return prPaneDiagnosis{}, ctx.Err()
		}}
	t.Cleanup(watch.resetSystemOne)
	now := time.Unix(100, 0)
	poll := func(phase prPhase, at int, screen string) {
		t.Helper()
		ex.Captures["%1"] = screen
		if err := watch.poll(context.Background(), phase, "%1", now.Add(time.Duration(at)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	approval := "Would you like to run this command?"
	poll(prDraft, 0, approval)
	poll(prDraft, 2, approval)
	if watch.systemOneResult != nil {
		t.Fatal("diagnosed an already recognized approval request")
	}
	poll(prDraft, 3, agyRunningFixture)
	poll(prDraft, 4, agyRunningFixture)
	old := watch.systemOneResult
	if old == nil {
		t.Fatal("did not schedule diagnosis")
	}
	poll(prReady, 5, "New output")
	select {
	case result := <-old:
		if !errors.Is(result.err, context.Canceled) {
			t.Fatalf("stale call: %v", result.err)
		}
	case <-time.After(time.Second):
		t.Fatal("stale call was not canceled")
	}
	if out.Len() != 0 || watch.systemOneResult != nil {
		t.Fatalf("stale result survived the phase change: %q", out.String())
	}
}

// tmux 3.8 pane metadata is evidence for a diagnosis, never a reason to skip a
// capture: pane_output_generation only counts PTY output, and tmux can rewrite
// the grid itself (send-keys -R, respawn-pane) with every sampled field
// unchanged. So every poll that reads the screen captures it, with or without
// metadata.
func TestPRPaneWatchCapturesEveryPollWithUnchangedMetadata(t *testing.T) {
	ex := tmux.NewFakeExecutor()
	ex.ExecResult["display-message -p -t %1 "+paneStateFormat] = "0|0||agy\t10\t995\t1\t0\t120\t40\t0\t77"
	captures := 0
	ex.CaptureHook = func(string, int) (string, error) {
		captures++
		return "⣟ Running command... 4s\n" + agyRunningFixture, nil
	}
	started := make(chan prPaneEvidence, 1)
	watch := prPaneWatch{
		executor: ex, number: 333, out: io.Discard, quiet: true, diagnoseAfter: 30 * time.Second,
		systemOne: func(_ context.Context, evidence prPaneEvidence) (prPaneDiagnosis, error) {
			started <- evidence
			return prPaneDiagnosis{State: "working", Summary: "model confidence 80%"}, nil
		},
	}
	t.Cleanup(watch.resetSystemOne)
	base := time.Unix(1000, 0)
	for i, after := range []time.Duration{0, 2 * time.Second, 15 * time.Second, 35 * time.Second, 37 * time.Second, 100 * time.Second} {
		if err := watch.poll(context.Background(), prDraft, "%1", base.Add(after)); err != nil {
			t.Fatal(err)
		}
		if captures != i+1 {
			t.Fatalf("captures after poll %d = %d, want %d", i, captures, i+1)
		}
	}
	select {
	case evidence := <-started:
		// 1000+35 - 995: the metadata still reaches System One.
		if evidence.PTYIdleSeconds == nil || *evidence.PTYIdleSeconds != 40 {
			t.Fatalf("PTYIdleSeconds = %v, want 40", evidence.PTYIdleSeconds)
		}
	case <-time.After(time.Second):
		t.Fatal("System One did not start")
	}
}

func TestPRPaneWatchLegacyEmptyMetadataAlwaysCaptures(t *testing.T) {
	for _, raw := range []string{
		"0|0||codex",
		"0|0||codex\t\t\t\t\t120\t40\t0",
	} {
		t.Run(raw, func(t *testing.T) {
			ex := tmux.NewFakeExecutor()
			ex.ExecResult["display-message -p -t %1 "+paneStateFormat] = raw
			captures := 0
			ex.CaptureHook = func(string, int) (string, error) {
				captures++
				return "› Ask anything", nil
			}
			var evidence prPaneEvidence
			started := make(chan struct{}, 1)
			watch := prPaneWatch{executor: ex, number: 333, out: io.Discard, diagnoseAfter: 3 * time.Second,
				systemOne: func(_ context.Context, e prPaneEvidence) (prPaneDiagnosis, error) {
					evidence = e
					started <- struct{}{}
					return prPaneDiagnosis{State: "working"}, nil
				}}
			t.Cleanup(watch.resetSystemOne)
			now := time.Unix(500, 0)
			for i := 0; i < 3; i++ {
				if err := watch.poll(context.Background(), prDraft, "%1", now.Add(time.Duration(i)*2*time.Second)); err != nil {
					t.Fatal(err)
				}
			}
			if captures != 3 {
				t.Fatalf("legacy captures = %d, want 3", captures)
			}
			select {
			case <-started:
				if evidence.PTYIdleSeconds != nil {
					t.Fatalf("PTYIdleSeconds = %d on a tmux without the field", *evidence.PTYIdleSeconds)
				}
			case <-time.After(time.Second):
				t.Fatal("System One did not start")
			}
		})
	}
}

// The watch reports a pane that keeps working, is cleared and redrawn by tmux
// itself, and returns to a prompt, while pane_output_generation and every other
// sampled field stay identical. Skipping captures on unchanged metadata lost
// everything after the first line until a resync.
func TestPRPaneWatchReportsTmuxResetWithUnchangedGeneration(t *testing.T) {
	working := "Running tests\n• Working (1s • esc to interrupt)\n› Ask anything"
	done := "Done\n› Ask anything"
	ex := tmux.NewFakeExecutor()
	ex.ExecResult["display-message -p -t %1 "+paneStateFormat] = "0|0||codex\t7\t995\t0\t0\t120\t40\t0\t77"
	screen := ""
	ex.CaptureHook = func(string, int) (string, error) { return screen, nil }
	var out strings.Builder
	watch := prPaneWatch{executor: ex, number: 333, out: &out}
	base := time.Unix(1000, 0)
	for i, s := range []string{working, working, "", "", done, done} {
		screen = s
		if err := watch.poll(context.Background(), prDraft, "%1", base.Add(time.Duration(i)*2*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	got := out.String()
	at := 0
	for _, want := range []string{"running indicator", "no recognized agent status", "visible output changed", "returned to an input prompt"} {
		next := strings.Index(got[at:], want)
		if next < 0 {
			t.Fatalf("missing %q (in order) in:\n%s", want, got)
		}
		at += next + len(want)
	}
	if lines := strings.Count(got, "\n"); lines != 4 {
		t.Fatalf("printed %d lines, want 4:\n%s", lines, got)
	}
}

// respawn-pane clears the grid under the same pane ID; only pane_pid changes.
// The capture on that poll sees the cleared screen, so nothing observed from
// the old process is diagnosed.
func TestPRPaneWatchRespawnIsSeenByTheNextCapture(t *testing.T) {
	ex := tmux.NewFakeExecutor()
	screen := "⣟ Running command... 4s\n" + agyRunningFixture
	captures := 0
	ex.CaptureHook = func(string, int) (string, error) {
		captures++
		return screen, nil
	}
	evidence := make(chan prPaneEvidence, 2)
	watch := prPaneWatch{
		executor: ex, number: 333, out: io.Discard, quiet: true, diagnoseAfter: 30 * time.Second,
		systemOne: func(_ context.Context, e prPaneEvidence) (prPaneDiagnosis, error) {
			evidence <- e
			return prPaneDiagnosis{State: "working", Summary: "model confidence 80%"}, nil
		},
	}
	t.Cleanup(watch.resetSystemOne)
	// Everything but pane_pid is identical before and after the respawn.
	setPID := func(pid int) {
		ex.ExecResult["display-message -p -t %1 "+paneStateFormat] =
			"0|0||agy\t1\t995\t0\t0\t120\t40\t0\t" + strconv.Itoa(pid)
	}
	base := time.Unix(1000, 0)
	poll := func(after time.Duration) {
		t.Helper()
		if err := watch.poll(context.Background(), prDraft, "%1", base.Add(after)); err != nil {
			t.Fatal(err)
		}
	}

	setPID(100)
	poll(0)
	poll(10 * time.Second)
	setPID(200)
	screen = ""
	poll(20 * time.Second)
	if captures != 3 || watch.lastOutput != "" || watch.lastActivity == prPaneWorking {
		t.Fatalf("respawn not observed: captures=%d output=%q activity=%v", captures, watch.lastOutput, watch.lastActivity)
	}
	if !watch.lastProgress.Equal(base.Add(20 * time.Second)) {
		t.Fatalf("lastProgress = %v, want the respawn poll", watch.lastProgress)
	}
	// 35s after the first capture but 15s after the respawn: no diagnosis may
	// start from the old process's screen.
	poll(35 * time.Second)
	select {
	case e := <-evidence:
		t.Fatalf("diagnosis used stale evidence: %+v", e)
	case <-time.After(50 * time.Millisecond):
	}
}

// tmux can clear the grid itself (send-keys -R) without any PTY output, so every
// metadata field stays identical. The next poll still sees the cleared screen.
func TestPRPaneWatchSeesScreenClearedWithoutMetadataChange(t *testing.T) {
	const meta = "0|0||codex\t1\t995\t0\t0\t120\t40\t0\t77"
	base := time.Unix(1000, 0)

	t.Run("cleared approval prompt is noticed on the next poll", func(t *testing.T) {
		ex := tmux.NewFakeExecutor()
		ex.ExecResult["display-message -p -t %1 "+paneStateFormat] = meta
		screen := "Would you like to run the following command?\n› 1. Yes, proceed (y)"
		ex.CaptureHook = func(string, int) (string, error) { return screen, nil }
		var out strings.Builder
		watch := prPaneWatch{executor: ex, number: 333, out: &out}
		if err := watch.poll(context.Background(), prDraft, "%1", base); err != nil {
			t.Fatal(err)
		}
		if watch.lastActivity != prPaneNeedsInput || !strings.Contains(out.String(), "waiting for approval or input") {
			t.Fatalf("activity=%v out=%q", watch.lastActivity, out.String())
		}
		screen = ""
		if err := watch.poll(context.Background(), prDraft, "%1", base.Add(2*time.Second)); err != nil {
			t.Fatal(err)
		}
		if watch.lastActivity == prPaneNeedsInput || watch.last == prPaneNeedsInput {
			t.Fatalf("stale approval survived: activity=%v last=%v", watch.lastActivity, watch.last)
		}
	})

	t.Run("diagnosis reads a fresh capture", func(t *testing.T) {
		ex := tmux.NewFakeExecutor()
		ex.ExecResult["display-message -p -t %1 "+paneStateFormat] = meta
		screen := "⣟ Running command... 4s\n" + agyRunningFixture
		ex.CaptureHook = func(string, int) (string, error) { return screen, nil }
		var diagnosed []string
		watch := prPaneWatch{
			executor: ex, number: 333, out: io.Discard, quiet: true, diagnoseAfter: 30 * time.Second,
			diagnose: func(_ context.Context, s string) (prPaneDiagnosis, error) {
				diagnosed = append(diagnosed, s)
				return prPaneDiagnosis{State: "working"}, nil
			},
		}
		for _, after := range []time.Duration{0, 10 * time.Second, 20 * time.Second} {
			if err := watch.poll(context.Background(), prDraft, "%1", base.Add(after)); err != nil {
				t.Fatal(err)
			}
		}
		// The screen is cleared with no metadata change just before the
		// diagnosis would fire: the old screen must not be diagnosed.
		screen = ""
		if err := watch.poll(context.Background(), prDraft, "%1", base.Add(31*time.Second)); err != nil {
			t.Fatal(err)
		}
		if len(diagnosed) != 0 {
			t.Fatalf("diagnosed=%q", diagnosed)
		}
	})
}

// A System One request is asynchronous: its result is printed by a later poll.
// If the screen it described is gone by then, even with identical metadata, the
// result must be dropped.
func TestPRPaneWatchDropsSystemOneResultForChangedScreen(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cleared bool
	}{
		{name: "screen cleared while the request runs", cleared: true},
		{name: "screen unchanged"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ex := tmux.NewFakeExecutor()
			ex.ExecResult["display-message -p -t %1 "+paneStateFormat] = "0|0||agy\t1\t995\t0\t0\t120\t40\t0\t77"
			screen := "⣟ Running command... 4s\n" + agyRunningFixture
			ex.CaptureHook = func(string, int) (string, error) { return screen, nil }
			started := make(chan struct{})
			release := make(chan struct{})
			finished := make(chan struct{})
			var out strings.Builder
			watch := prPaneWatch{
				executor: ex, number: 333, out: &out, quiet: true, diagnoseAfter: 30 * time.Second,
				systemOne: func(ctx context.Context, _ prPaneEvidence) (prPaneDiagnosis, error) {
					defer close(finished)
					close(started)
					select {
					case <-release:
						return prPaneDiagnosis{State: "stalled", Summary: "old screen"}, nil
					case <-ctx.Done():
						return prPaneDiagnosis{}, ctx.Err()
					}
				},
			}
			t.Cleanup(watch.resetSystemOne)
			base := time.Unix(1000, 0)
			for _, after := range []time.Duration{0, 31 * time.Second} {
				if err := watch.poll(context.Background(), prDraft, "%1", base.Add(after)); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("System One did not start")
			}
			if tc.cleared {
				screen = ""
			}
			close(release)
			select {
			case <-finished:
			case <-time.After(time.Second):
				t.Fatal("System One did not finish")
			}
			// Let the goroutine hand its result to the buffered channel.
			deadline := time.Now().Add(time.Second)
			for len(watch.systemOneResult) == 0 && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if err := watch.poll(context.Background(), prDraft, "%1", base.Add(33*time.Second)); err != nil {
				t.Fatal(err)
			}
			published := strings.Contains(out.String(), "old screen")
			if published == tc.cleared {
				t.Fatalf("cleared=%v published=%v out=%q", tc.cleared, published, out.String())
			}
		})
	}
}

// A failed capture reports the pane unavailable; the next poll looks again.
func TestPRPaneWatchRecapturesAfterCaptureFailure(t *testing.T) {
	ex := tmux.NewFakeExecutor()
	ex.ExecResult["display-message -p -t %1 "+paneStateFormat] = "0|0||agy\t1\t995\t0\t0\t120\t40\t0\t77"
	captures := 0
	var captureErr error
	ex.CaptureHook = func(string, int) (string, error) {
		captures++
		return "⣟ Running command... 4s\n" + agyRunningFixture, captureErr
	}
	watch := prPaneWatch{executor: ex, number: 333, out: io.Discard}
	base := time.Unix(1000, 0)
	poll := func(after time.Duration) {
		t.Helper()
		if err := watch.poll(context.Background(), prDraft, "%1", base.Add(after)); err != nil {
			t.Fatal(err)
		}
	}
	poll(0)
	captureErr = errors.New("capture failed")
	poll(2 * time.Second)
	if captures != 2 || watch.last != prPaneUnavailable {
		t.Fatalf("captures=%d last=%v", captures, watch.last)
	}
	captureErr = nil
	poll(4 * time.Second)
	if captures != 3 || watch.last != prPaneWorking {
		t.Fatalf("after recovery: captures=%d last=%v", captures, watch.last)
	}
}

// Pane metadata must not change what the watch prints or how often it reads
// the screen. Each scenario runs on a pane that reports no tmux 3.8 metadata,
// on one whose output generation advances with the screen, and on one whose
// metadata never changes at all (tmux rewriting the grid itself). All three
// must print the same lines and capture on every poll.
//
// Whether a System One result should still be printed after a change the
// activity tracking filters out (composer text, a retry notice on an interrupt
// footer) is a question about the tracking itself, which this feature leaves
// as it is on main; these scenarios pin that metadata does not affect it.
func TestPRPaneWatchOutputIsIndependentOfMetadata(t *testing.T) {
	const transcript = "● Migration plan written to docs/plan.md\n\n"
	const openCode = "Reply from the agent\n  ┃\n  ┃\n  ┃\n  ┃  Build · Local Test\n  ╹▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀\n"
	const codexWorking = "Running tests\n• Working (1s • esc to interrupt)\n› Ask anything"
	type step struct {
		at     time.Duration
		screen string
	}
	hold := func(screen string, from, to time.Duration) []step {
		var steps []step
		for at := from; at <= to; at += 2 * time.Second {
			steps = append(steps, step{at, screen})
		}
		return steps
	}
	join := func(parts ...[]step) []step {
		var steps []step
		for _, part := range parts {
			steps = append(steps, part...)
		}
		return steps
	}
	for _, tc := range []struct {
		name  string
		steps []step
	}{
		{"static working screen", hold("⣟ Running command... 4s\n"+agyRunningFixture, 0, 100*time.Second)},
		{"output changes while a request is in flight", join(
			hold(codexWorking, 0, 30*time.Second),
			hold("Tests passed\n• Working (1s • esc to interrupt)\n› Ask anything", 32*time.Second, 80*time.Second))},
		{"composer text cleared while a request is in flight", join(
			hold(transcript+"❯ Run the pending migration", 0, 30*time.Second),
			hold(transcript+"❯", 32*time.Second, 80*time.Second))},
		{"number in the composer edited while a request is in flight", join(
			hold(transcript+"❯ Run migration 12", 0, 30*time.Second),
			hold(transcript+"❯ Run migration 13", 32*time.Second, 80*time.Second))},
		{"OpenCode footer goes from working to retrying", join(
			hold(openCode+"   ■■■⬝⬝⬝ esc interrupt                shift+tab agents  ctrl+p commands", 0, 30*time.Second),
			hold(openCode+"   ■■■⬝⬝⬝ [retrying in 2s attempt #1]    esc interrupt", 32*time.Second, 80*time.Second))},
		{"busy timer ticks", join(
			hold(codexWorking, 0, 30*time.Second),
			hold("Running tests\n• Working (33s • esc to interrupt)\n› Ask anything", 32*time.Second, 80*time.Second))},
		{"approval prompt appears and is cleared", join(
			hold(codexWorking, 0, 10*time.Second),
			hold("Would you like to run the following command?\n› 1. Yes, proceed (y)", 12*time.Second, 20*time.Second),
			hold("", 22*time.Second, 30*time.Second),
			hold("Done\n› Ask anything", 32*time.Second, 80*time.Second))},
		{"working pane is cleared and redrawn", join(
			hold(codexWorking, 0, 2*time.Second),
			hold("", 4*time.Second, 6*time.Second),
			hold("Done\n› Ask anything", 8*time.Second, 60*time.Second))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const none, advancing, frozen = 0, 1, 2
			run := func(metadata int) (string, int) {
				ex := tmux.NewFakeExecutor()
				screen, generation, captures := "", 0, 0
				ex.CaptureHook = func(string, int) (string, error) {
					captures++
					return screen, nil
				}
				var out strings.Builder
				watch := prPaneWatch{
					executor: ex, number: 333, out: &out, diagnoseAfter: 30 * time.Second,
					systemOne: func(_ context.Context, e prPaneEvidence) (prPaneDiagnosis, error) {
						return prPaneDiagnosis{State: "needs_input", Summary: "saw " + strconv.Itoa(len(e.Observations[1].Pane)) + " bytes"}, nil
					},
				}
				t.Cleanup(watch.resetSystemOne)
				base := time.Unix(1000, 0)
				for _, s := range tc.steps {
					if s.screen != screen && metadata == advancing {
						generation++
					}
					screen = s.screen
					state := "0|0||codex"
					if metadata != none {
						state += "\t" + strconv.Itoa(generation) + "\t995\t0\t0\t120\t40\t0\t77"
					}
					ex.ExecResult["display-message -p -t %1 "+paneStateFormat] = state
					// Let a request started by the previous poll finish, so
					// every run sees its result on the same poll.
					if pending := watch.systemOneResult; pending != nil {
						deadline := time.Now().Add(time.Second)
						for len(pending) == 0 && time.Now().Before(deadline) {
							time.Sleep(time.Millisecond)
						}
					}
					if err := watch.poll(context.Background(), prDraft, "%1", base.Add(s.at)); err != nil {
						t.Fatal(err)
					}
				}
				return out.String(), captures
			}
			legacy, legacyCaptures := run(none)
			if legacyCaptures != len(tc.steps) {
				t.Fatalf("legacy captures = %d, want %d", legacyCaptures, len(tc.steps))
			}
			for name, metadata := range map[string]int{"advancing generation": advancing, "unchanged metadata": frozen} {
				got, captures := run(metadata)
				if got != legacy {
					t.Errorf("%s: output differs\nlegacy:\n%s\ngot:\n%s", name, legacy, got)
				}
				if captures != legacyCaptures {
					t.Errorf("%s: captures = %d, want %d", name, captures, legacyCaptures)
				}
			}
			t.Logf("captures=%d\n%s", legacyCaptures, legacy)
		})
	}
}

// #79: a System One result whose screen changed while it ran is printed with
// a note naming the screen it describes, never as if it described the current
// screen. Screen text cannot tell typed input from a timer redraw, so the
// result is kept rather than dropped.
func TestPRPaneWatchMarksSystemOneResultForChangedScreen(t *testing.T) {
	const transcript = "● Migration plan written to docs/plan.md\n\n"
	const session = "Reply from the agent\n  ┃\n  ┃\n  ┃\n  ┃  Build · Local Test\n  ╹▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀\n"
	footer := func(sidebar string) string {
		row := "   ■■■⬝⬝⬝ esc interrupt                shift+tab agents  ctrl+p commands"
		return row + strings.Repeat(" ", 80-len([]rune(row))) + sidebar
	}
	for _, tc := range []struct {
		name          string
		before, after string
		wantNote      bool
	}{
		{name: "composer text cleared", before: transcript + "❯ Run the pending migration", after: transcript + "❯", wantNote: true},
		{name: "number in the composer edited", before: transcript + "❯ Run migration 12", after: transcript + "❯ Run migration 13", wantNote: true},
		{name: "composer row ending like a working line, number edited",
			before: transcript + "❯ Run migration 12 (esc to interrupt)", after: transcript + "❯ Run migration 13 (esc to interrupt)", wantNote: true},
		{name: "OpenCode sidebar file name on the interrupt footer row",
			before: session + footer("migration-12.sql"), after: session + footer("migration-13.sql"), wantNote: true},
		{name: "OpenCode footer changed from working to retrying",
			before: session + footer(""), after: session + "   ■■■⬝⬝⬝ [retrying in 2s attempt #1]    esc interrupt", wantNote: true},
		{name: "busy timer ticked", before: "⣟ Running command... 4s\n" + agyRunningFixture, after: "⣯ Running command... 9s\n" + agyRunningFixture, wantNote: true},
		{name: "nothing changed", before: transcript + "❯ Run the pending migration", after: transcript + "❯ Run the pending migration"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ex := tmux.NewFakeExecutor()
			ex.ExecResult["display-message -p -t %1 "+paneStateFormat] = "0|0||claude\t1\t995\t0\t0\t120\t40\t0\t77"
			screen := tc.before
			ex.CaptureHook = func(string, int) (string, error) { return screen, nil }
			started := make(chan struct{})
			release := make(chan struct{})
			var out strings.Builder
			watch := prPaneWatch{
				executor: ex, number: 333, out: &out, quiet: true, diagnoseAfter: 30 * time.Second,
				systemOne: func(ctx context.Context, _ prPaneEvidence) (prPaneDiagnosis, error) {
					close(started)
					select {
					case <-release:
						return prPaneDiagnosis{State: "needs_input", Summary: "old screen"}, nil
					case <-ctx.Done():
						return prPaneDiagnosis{}, ctx.Err()
					}
				},
			}
			t.Cleanup(watch.resetSystemOne)
			base := time.Unix(1000, 0)
			for _, after := range []time.Duration{0, 31 * time.Second} {
				if err := watch.poll(context.Background(), prDraft, "%1", base.Add(after)); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("System One did not start")
			}
			screen = tc.after
			close(release)
			deadline := time.Now().Add(time.Second)
			for len(watch.systemOneResult) == 0 && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if err := watch.poll(context.Background(), prDraft, "%1", base.Add(33*time.Second)); err != nil {
				t.Fatal(err)
			}
			got := out.String()
			if !strings.Contains(got, "old screen") {
				t.Fatalf("result was dropped: %q", got)
			}
			note := strings.Contains(got, "the screen changed during the diagnosis; it describes the screen from 2s ago")
			if note != tc.wantNote {
				t.Fatalf("note = %v, want %v: %q", note, tc.wantNote, got)
			}
		})
	}
}

// An issue-loop watch reports a person-needed pane once per prompt, even when
// quiet, and System One's needs_input counts only for the screen it judged.
func TestPRPaneWatchAlertsForHumanInput(t *testing.T) {
	const approval = "Running tests\n│ Would you like to run the following command? │"
	const login = "Welcome\nSelect login method\n  Claude account\n  Console account"
	const composer = "Done\n› Ask anything"
	const goTest = "Run go test ./...?\n❯ 1. Yes\n  2. No"
	const goVet = "Run go vet ./...?\n❯ 1. Yes\n  2. No"
	claudeApproval := func(command string) string {
		return "Bash command\n  " + command + "\nDo you want to proceed?\n❯ 1. Yes\n  2. No"
	}
	codexApproval := func(timer, command string) string {
		return "• Working (" + timer + " • esc to interrupt)\n› Ask Codex to do anything\nWould you like to run the following command?\n$ " + command + "\n› 1. Yes, proceed\n  2. No, cancel"
	}
	type scenario struct {
		name    string
		verbose bool
		verdict string
		screens []string // one poll per second; the verdict applies to screens[0]
		want    []int    // cumulative bell count after each poll
		gone    int      // expected "prompt is gone" reports
	}
	cases := []scenario{
		{name: "recognized prompt once, then cleared and a new one",
			screens: []string{approval, approval, composer, "│ Do you want to proceed? │", "│ Do you want to proceed? │"},
			want:    []int{1, 1, 1, 2, 2}, gone: 1},
		{name: "a different prompt replaces the first without a gap",
			screens: []string{approval, "│ Do you want to proceed? │"}, want: []int{1, 2}},
		{name: "consecutive approvals that share the Yes option each alert",
			screens: []string{goTest, goTest, goVet, goVet}, want: []int{1, 1, 2, 2}},
		{name: "a recognized question with numbered options alerts once",
			screens: []string{"Do you want to proceed?\n❯ 1. Yes\n  2. No", "Do you want to proceed?\n❯ 1. Yes\n  2. No"}, want: []int{1, 1}},
		{name: "options alone keep one stable prompt while the selection moves",
			screens: []string{"❯ 1. Yes\n  2. No", "  1. Yes\n❯ 2. No"}, want: []int{1, 1}},
		{name: "an answered question is gone once output and the idle composer follow",
			screens: []string{"Do you want to proceed?", "Do you want to proceed?\ny\nTests passed\n❯ Ask anything", "Do you want to proceed?\ny\nTests passed\n❯ Ask anything", "Tests passed\n│ Do you want to proceed? │"},
			want:    []int{1, 1, 1, 2}, gone: 1},
		{name: "the same question after an answer is a fresh request",
			screens: []string{"Run go test?\nDo you want to proceed?", "Run go test?\nDo you want to proceed?\ny\nok\n❯ Ask anything", "Run go test?\nDo you want to proceed?\ny\nok\nRun go vet?\nDo you want to proceed?"},
			want:    []int{1, 1, 2}, gone: 1},
		{name: "a Codex approval is keyed by its command, not by a changing timer",
			screens: []string{codexApproval("2m 1s", "go test ./..."), codexApproval("2m 2s", "go test ./..."), codexApproval("2m 3s", "go vet ./..."), codexApproval("2m 4s", "go vet ./...")},
			want:    []int{1, 1, 2, 2}},
		{name: "a Claude approval is keyed by the command above its question",
			screens: []string{claudeApproval("go test ./..."), claudeApproval("go test ./..."), claudeApproval("go vet ./..."), claudeApproval("go vet ./...")},
			want:    []int{1, 1, 2, 2}},
		{name: "a lone selected number without a label alerts once", screens: []string{"❯ 1.", "❯ 1."}, want: []int{1, 1}},
		{name: "model needs_input on a bare Press enter row", verdict: "needs_input",
			screens: []string{"› Press enter to continue", "› Press enter to continue", "› Press enter to continue", "› Press enter to continue"}, want: []int{0, 0, 1, 1}},
		{name: "model needs_input on a bare Esc to cancel row", verdict: "needs_input",
			screens: []string{"Esc to cancel", "Esc to cancel", "Esc to cancel", "Esc to cancel"}, want: []int{0, 0, 1, 1}},
		{name: "moving the selection is the same prompt",
			screens: []string{goTest, "Run go test ./...?\n  1. Yes\n❯ 2. No"}, want: []int{1, 1}},
		{name: "model needs_input on an ordinary idle screen", verdict: "needs_input",
			screens: []string{composer, composer, composer, composer}, want: []int{0, 0, 0, 0}},
		{name: "model needs_input for the unchanged screen", verdict: "needs_input",
			screens: []string{login, login, login, login}, want: []int{0, 0, 1, 1}},
		{name: "model waiting, even at 10%", verdict: "waiting", screens: []string{login, login, login, login}, want: []int{0, 0, 0, 0}},
		{name: "model unknown", verdict: "unknown", screens: []string{login, login, login, login}, want: []int{0, 0, 0, 0}},
		{name: "model needs_input but the screen changed since", verdict: "needs_input",
			screens: []string{login, login, login + "\nnew line", login + "\nnew line"}, want: []int{0, 0, 0, 0}},
		{name: "model needs_input while a running indicator shows", verdict: "needs_input",
			screens: []string{login, login, login + "\n• Working (3s • esc to interrupt)", login + "\n• Working (3s • esc to interrupt)"}, want: []int{0, 0, 0, 0}},
		{name: "prompt cleared after a model alert re-arms it", verdict: "needs_input",
			screens: []string{login, login, login, composer, login}, want: []int{0, 0, 1, 1, 1}, gone: 1},
		{name: "watch-pane does not ring again on returning to the editor", verbose: true,
			screens: []string{goTest, goTest, composer, composer}, want: []int{1, 1, 1, 1}, gone: 1},
		{name: "a new menu beneath an answered one",
			screens: []string{goTest, goTest + "\ny\n" + goVet, goTest + "\ny\n" + goVet}, want: []int{1, 2, 2}},
		{name: "a command remains the same while its menu draws",
			screens: []string{"Would you like to run this command?\n$ go test", "Would you like to run this command?\n$ go test\n❯ 1. Yes", "Would you like to run this command?\n$ go vet"}, want: []int{1, 1, 2}},
		{name: "a persistent composer does not answer an approval",
			screens: []string{"Do you want to proceed?", "Do you want to proceed?\n› Ask anything", "Do you want to proceed?\ny\n› Ask anything"}, want: []int{1, 1, 1}, gone: 1},
		{name: "a replacement options-only menu has its own identity",
			screens: []string{"❯ 1. Yes\n  2. No", "❯ 1. Retry\n  2. Exit"}, want: []int{1, 2}},
		{name: "answered menu stays in transcript",
			screens: []string{goTest, goTest + "\ny\nTests passed\n› Ask anything"}, want: []int{1, 1}, gone: 1},
		{name: "model cannot revive an answered login", verdict: "needs_input",
			screens: []string{login + "\nSigned in successfully\n>", login + "\nSigned in successfully\n>", login + "\nSigned in successfully\n>"}, want: []int{0, 0, 0}},
	}
	// Even an overconfident model must not turn help text, idle editors,
	// working indicators or stale output into an interactive request.
	data, err := os.ReadFile("../examples/systemone-pane-status-cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixtures struct {
		Cases []struct {
			ID, Expected string
			State        prPaneEvidence
		}
	}
	if err := json.Unmarshal(data, &fixtures); err != nil {
		t.Fatal(err)
	}
	for _, f := range fixtures.Cases {
		observations := f.State.Observations
		screen := observations[len(observations)-1].Pane
		want := []int{0, 0, 0, 0}
		if f.Expected == "needs_input" {
			want = []int{1, 1, 1, 1}
			if f.ID == "agy-interactive-login" || f.ID == "pi-user-choice" {
				want = []int{0, 0, 1, 1}
			}
		}
		cases = append(cases, scenario{name: f.ID, verdict: "needs_input", screens: []string{screen, screen, screen, screen}, want: want})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ex := tmux.NewFakeExecutor()
			ex.ExecResult["display-message -p -t %1 "+paneStateFormat] = "0|0||claude"
			var out strings.Builder
			watch := prPaneWatch{executor: ex, number: 162, out: &out, quiet: !tc.verbose, alertInput: true, diagnoseAfter: time.Second}
			if verdict := tc.verdict; verdict != "" {
				watch.systemOne = func(ctx context.Context, _ prPaneEvidence) (prPaneDiagnosis, error) {
					return prPaneDiagnosis{State: verdict, Summary: "model confidence 10%"}, nil
				}
			}
			t.Cleanup(watch.resetSystemOne)
			base := time.Unix(100, 0)
			for i, screen := range tc.screens {
				ex.Captures["%1"] = screen
				if err := watch.poll(context.Background(), issueImplementation, "%1", base.Add(time.Duration(i)*time.Second)); err != nil {
					t.Fatal(err)
				}
				if watch.systemOneResult != nil && i == 1 {
					// Let the model answer before the next poll.
					deadline := time.Now().Add(time.Second)
					for len(watch.systemOneResult) == 0 && time.Now().Before(deadline) {
						time.Sleep(time.Millisecond)
					}
				}
				if got := strings.Count(out.String(), "\a"); got != tc.want[i] {
					t.Fatalf("poll %d: %d alert(s), want %d:\n%s", i, got, tc.want[i], out.String())
				}
			}
			if tc.want[len(tc.want)-1] > 0 && !strings.Contains(out.String(), "Issue #162 pane %1 needs human input") {
				t.Fatalf("alert does not name the issue and pane:\n%s", out.String())
			}
			if got := strings.Count(out.String(), "the prompt is gone"); got != tc.gone {
				t.Fatalf("%d \"prompt is gone\" report(s), want %d:\n%s", got, tc.gone, out.String())
			}
		})
	}
}

func TestPRPaneWatchReportsWhenThePromptIsGone(t *testing.T) {
	ex := tmux.NewFakeExecutor()
	ex.ExecResult["display-message -p -t %1 "+paneStateFormat] = "0|0||claude"
	var out strings.Builder
	watch := prPaneWatch{executor: ex, number: 162, out: &out, quiet: true, alertInput: true}
	for _, screen := range []string{"│ Do you want to proceed? │", "› Ask anything", "› Ask anything"} {
		ex.Captures["%1"] = screen
		if err := watch.poll(context.Background(), issueImplementation, "%1", time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if got := out.String(); strings.Count(got, "needs human input") != 1 || strings.Count(got, "the prompt is gone; waiting for the Draft PR") != 1 {
		t.Fatalf("unexpected output:\n%s", got)
	}
	// Other watches stay quiet.
	out.Reset()
	quiet := prPaneWatch{executor: ex, number: 162, out: &out, quiet: true}
	ex.Captures["%1"] = "│ Do you want to proceed? │"
	if err := quiet.poll(context.Background(), prDraft, "%1", time.Now()); err != nil || out.Len() != 0 {
		t.Fatalf("err=%v out=%q", err, out.String())
	}
}

// Whatever rows a pane shows, finding the request must not panic, and a
// request it finds must have a nonempty identity (an empty one reads as gone).
func TestActiveInputRequestHandlesAnyRows(t *testing.T) {
	rows := []string{"", "❯ 1.", "› Press enter to continue", "Esc to cancel", "❯ 1. Yes", "  2. No", "Do you want to proceed?",
		"❯ Ask anything", "• Working (1s • esc to interrupt)", "⠋ thinking 3s", "Select login method", "$ go test ./...", "│ │"}
	var walk func(prefix []string, depth int)
	walk = func(prefix []string, depth int) {
		screen := strings.Join(prefix, "\n")
		for _, flags := range [][2]bool{{false, false}, {true, false}, {false, true}, {true, true}} {
			key, row := activeInputRequest(screen, flags[0], flags[1])
			if (key == "") != (row == "") {
				t.Fatalf("key %q and row %q disagree for %q (explicit=%v model=%v)", key, row, screen, flags[0], flags[1])
			}
		}
		if depth == 0 {
			return
		}
		for _, row := range rows {
			walk(append(append([]string(nil), prefix...), row), depth-1)
		}
	}
	walk(nil, 4)
}

func TestSystemOneWaitingReplay(t *testing.T) {
	timer := agyWaitingForTimerFixture
	for _, phase := range []prPhase{issueImplementation, prDraft} {
		for _, tc := range []struct {
			name, first, next string
			calls             int
		}{
			{"unchanged", timer, timer, 1},
			{"timer", timer, strings.Replace(timer, "08:15:21", "08:15:24", 1), 1},
			{"spinner", "⣟ Checking... 1s\n" + agyRunningFixture, "⣷ Checking... 4s\n" + agyRunningFixture, 1},
			{"output", timer, "CI check completed\n" + timer, 2},
			// The timer always changes while the model runs.
			{"ticking output", "step 1\n• Working (TICKs • esc to interrupt)", "step 2\n• Working (TICKs • esc to interrupt)", 2},
		} {
			t.Run(string(phase)+"/"+tc.name, func(t *testing.T) {
				ex := tmux.NewFakeExecutor()
				ex.ExecResult["display-message -p -t %1 "+paneStateFormat] = "0|0||agy"
				var out strings.Builder
				calls := 0
				w := prPaneWatch{executor: ex, out: &out, quiet: true, alertInput: phase == issueImplementation,
					diagnoseAfter: time.Second, systemOne: func(context.Context, prPaneEvidence) (prPaneDiagnosis, error) {
						calls++
						return prPaneDiagnosis{State: "waiting", Summary: "model confidence " + strconv.Itoa(calls*10) + "%"}, nil
					}}
				t.Cleanup(w.resetSystemOne)
				for i, screen := range []string{tc.first, tc.first, tc.first, tc.next, tc.next, tc.next} {
					ex.Captures["%1"] = strings.ReplaceAll(screen, "TICK", strconv.Itoa(i))
					if err := w.poll(context.Background(), phase, "%1", time.Unix(100+int64(i), 0)); err != nil {
						t.Fatal(err)
					}
					if w.systemOneResult != nil {
						awaitPaneDiagnosis(t, &w)
					}
				}
				notices := strings.Count(out.String(), "System One diagnostic (waiting)")
				t.Logf("calls=%d notices=%d", calls, notices)
				if calls != tc.calls || notices != 1 || !strings.Contains(out.String(), "reason unknown") {
					t.Fatalf("want %d calls and one qualified notice, got %q", tc.calls, out.String())
				}
			})
		}
	}
}

func awaitPaneDiagnosis(t *testing.T, w *prPaneWatch) {
	t.Helper()
	select {
	case result := <-w.systemOneResult:
		inbox := make(chan prSystemOneResult, 1)
		inbox <- result
		w.systemOneResult = inbox
	case <-time.After(time.Second):
		t.Fatal("model did not return")
	}
}

func TestSystemOneWaitingTransitions(t *testing.T) {
	for _, phase := range []prPhase{issueImplementation, prDraft} {
		t.Run(string(phase), func(t *testing.T) {
			ex := tmux.NewFakeExecutor()
			const target = "display-message -p -t %1 " + paneStateFormat
			const metadata = "0|0||agy\t1\t995\t0\t0\t120\t40\t0\t"
			ex.ExecResult[target] = metadata + "100"
			var out strings.Builder
			w := prPaneWatch{executor: ex, out: &out, quiet: phase == issueImplementation, alertInput: phase == issueImplementation, diagnoseAfter: time.Second}
			t.Cleanup(w.resetSystemOne)
			now := time.Unix(100, 0)
			poll := func(screen string) {
				t.Helper()
				ex.Captures["%1"] = screen
				if err := w.poll(context.Background(), phase, "%1", now); err != nil {
					t.Fatal(err)
				}
				now = now.Add(time.Second)
			}
			poll("disabled")
			poll("disabled")
			if strings.Contains(out.String(), "System One") {
				t.Fatal(out.String())
			}
			diagnose := func(screen, verdict string) {
				t.Helper()
				w.systemOne = func(context.Context, prPaneEvidence) (prPaneDiagnosis, error) {
					if verdict == "offline" {
						return prPaneDiagnosis{}, errors.New("offline")
					}
					return prPaneDiagnosis{State: verdict, Summary: "model confidence 10%"}, nil
				}
				poll(screen)
				poll(screen)
				awaitPaneDiagnosis(t, &w)
			}
			const login = "Select login method\n  Claude account\n  Console account"
			for range 2 {
				diagnose("pending", "waiting")
				poll("pending")
				diagnose(login, "needs_input")
				poll(login)
				poll(login)
				poll("Do you want to proceed?")
				poll("Do you want to proceed?")
				poll("Signed in successfully")
			}
			for _, state := range []string{"error", "offline"} {
				for _, screen := range []string{"check A", "check B"} {
					diagnose(screen, state)
					poll(screen)
				}
			}
			diagnose(login, "needs_input")
			ex.ExecResult[target] = metadata + "200"
			poll(login)
			for _, msg := range []string{"diagnostic (waiting)", "diagnostic (needs_input)", "diagnostic (error)", "diagnostic unavailable: offline"} {
				if strings.Count(out.String(), msg) != 2 {
					t.Fatalf("want two %q reports: %s", msg, out.String())
				}
			}
			want := 2 // PR watch rings for explicit approvals.
			if phase == issueImplementation {
				want = 4 // Issue watch also rings for verified logins.
			}
			if strings.Count(out.String(), "\a") != want {
				t.Fatalf("want %d alerts: %s", want, out.String())
			}
			w.systemOne = func(ctx context.Context, _ prPaneEvidence) (prPaneDiagnosis, error) {
				<-ctx.Done()
				return prPaneDiagnosis{}, ctx.Err()
			}
			poll("in progress")
			poll("in progress")
			request := w.systemOneResult
			poll("new output")
			select {
			case result := <-request:
				if !errors.Is(result.err, context.Canceled) || w.systemOneResult != nil {
					t.Fatalf("obsolete request survived: %v", result.err)
				}
			case <-time.After(time.Second):
				t.Fatal("obsolete request was not canceled")
			}
		})
	}
}

func TestSystemOneBackgroundFooter(t *testing.T) {
	for _, phase := range []prPhase{issueImplementation, prDraft} {
		t.Run(string(phase), func(t *testing.T) {
			ex := tmux.NewFakeExecutor()
			ex.ExecResult["display-message -p -t %1 "+paneStateFormat] = "0|0||claude"
			ex.Captures["%1"] = "─────────────────────\n❯\n─────────────────────\n⏵⏵ auto mode on · 1 shell"
			var out strings.Builder
			w := prPaneWatch{executor: ex, out: &out, quiet: true, alertInput: phase == issueImplementation, diagnoseAfter: time.Second,
				systemOne: func(context.Context, prPaneEvidence) (prPaneDiagnosis, error) {
					return prPaneDiagnosis{State: "waiting", Summary: "model confidence 49%"}, nil
				}}
			t.Cleanup(w.resetSystemOne)
			for i := range 4 {
				if err := w.poll(t.Context(), phase, "%1", time.Unix(int64(i), 0)); err != nil {
					t.Fatal(err)
				}
				if w.systemOneResult != nil {
					awaitPaneDiagnosis(t, &w)
				}
			}
			if strings.Count(out.String(), "unverified") != 1 || !strings.Contains(out.String(), "model confidence 49%") || strings.Contains(out.String(), "CPU") {
				t.Fatal(out.String())
			}
		})
	}
}

type deniedPaneProc struct{}

func (deniedPaneProc) Open(string) (fs.File, error) { return nil, fs.ErrPermission }

func TestSystemOneLocalActivity(t *testing.T) {
	for _, phase := range []prPhase{issueImplementation, prDraft} {
		t.Run(string(phase), func(t *testing.T) {
			ex := tmux.NewFakeExecutor()
			const target = "display-message -p -t %1 " + paneStateFormat
			const meta = "0|0||claude\t1\t995\t0\t0\t120\t40\t0\t"
			ex.ExecResult[target] = meta + "100"
			ex.Captures["%1"] = "still"
			proc := fstest.MapFS{}
			process := func(pid, parent int, name string, cpu, start int) {
				proc[fmt.Sprintf("%d/stat", pid)] = &fstest.MapFile{Data: fmt.Appendf(nil, "%d (%s) S %d 100 100 1 100 0 0 0 0 0 %d 0 0 0 0 0 0 0 %d", pid, name, parent, cpu, start)}
			}
			process(100, 1, "claude", 0, 1)
			proc["100/task/101/children"] = &fstest.MapFile{Data: []byte("102")}
			process(102, 100, "private.test", 1, 2)
			var out strings.Builder
			w := prPaneWatch{executor: ex, out: &out, proc: proc, alertInput: phase == issueImplementation}
			t.Cleanup(w.resetSystemOne)
			poll := func(sec int64) string {
				t.Helper()
				out.Reset()
				if err := w.poll(t.Context(), phase, "%1", time.Unix(sec, 0)); err != nil {
					t.Fatal(err)
				}
				if w.systemOneResult != nil {
					awaitPaneDiagnosis(t, &w)
				}
				return out.String()
			}
			poll(0)
			if got := poll(1); len(w.tests) != 0 || strings.Contains(got, "/proc") {
				t.Fatal(got)
			}
			w.diagnoseAfter = time.Second
			w.systemOne = func(ctx context.Context, input prPaneEvidence) (prPaneDiagnosis, error) {
				data, _ := json.Marshal(input)
				if strings.Contains(string(data), "private") || strings.Contains(string(data), "/proc") {
					t.Error(string(data))
				}
				return prPaneDiagnosis{}, context.DeadlineExceeded
			}
			poll(2)
			process(102, 100, "private.test", 2, 2)
			const active = "CPU activity observed via /proc at "
			if got := poll(3); !strings.Contains(got, active) || strings.Contains(got, "private") {
				t.Fatal(got)
			}
			if got := poll(4); !strings.Contains(got, "diagnostic unavailable: context deadline exceeded") || strings.Contains(got, active) {
				t.Fatal(got)
			}
			if got := poll(65); !strings.Contains(got, "no recent CPU") {
				t.Fatal(got)
			}
			process(102, 100, "private.test", 5, 2)
			if got := poll(66); !strings.Contains(got, active) {
				t.Fatal(got)
			}
			process(102, 100, "private.test", 8, 4)
			if got := poll(67); !strings.Contains(got, "no recent CPU") {
				t.Fatal(got)
			}
			process(102, 100, "private.test", 9, 4)
			poll(68)
			delete(proc, "102/stat")
			if got := poll(69); !strings.Contains(got, "no current background") {
				t.Fatal(got)
			}
			process(102, 100, "private.test", 10, 4)
			if got := poll(70); !strings.Contains(got, "no recent CPU") {
				t.Fatal(got)
			}
			process(102, 100, "private.test", 11, 4)
			poll(71)
			w.proc = deniedPaneProc{}
			if got := poll(72); !strings.Contains(got, "no current background") || len(w.tests) != 0 {
				t.Fatal(got)
			}
			w.proc = proc
			poll(73)
			process(102, 100, "private.test", 12, 4)
			poll(74)
			ex.ExecResult[target] = meta + "200"
			if got := poll(75); len(w.tests) != 0 || strings.Contains(got, active) {
				t.Fatal(got)
			}
			ex.Captures["%1"] = "Do you want to proceed?"
			if len(ex.SendKeysCalls)+len(ex.SendLinesCalls) != 0 {
				t.Fatal("diagnostics sent pane input")
			}
			if got := poll(76); !strings.Contains(got, "\a") {
				t.Fatal(got)
			}
		})
	}
}
