package cmd

import (
	"bytes"
	"context"
	"errors"
	"io"
	"reflect"
	"strconv"
	"strings"
	"testing"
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

func TestPRPaneWatchGenerationSkipsAndForceConditions(t *testing.T) {
	ex := tmux.NewFakeExecutor()
	captures := 0
	ex.CaptureHook = func(string, int) (string, error) {
		captures++
		return "⣟ Running command... 4s\n" + agyRunningFixture, nil
	}

	var seenEvidence prPaneEvidence
	started := make(chan prPaneEvidence, 1)
	watch := prPaneWatch{
		executor:      ex,
		number:        333,
		out:           io.Discard,
		quiet:         true,
		diagnoseAfter: 30 * time.Second,
		systemOne: func(_ context.Context, evidence prPaneEvidence) (prPaneDiagnosis, error) {
			seenEvidence = evidence
			started <- evidence
			return prPaneDiagnosis{State: "working", Summary: "model confidence 80%"}, nil
		},
	}
	t.Cleanup(watch.resetSystemOne)

	setMeta := func(inMode bool, gen, lastOut int64, w, h, alt int) {
		modeFlag, modeName := "0", ""
		if inMode {
			modeFlag, modeName = "1", "copy-mode"
		}
		ex.ExecResult["display-message -p -t %1 "+paneStateFormat] =
			strings.Join([]string{
				modeFlag + "|0|" + modeName + "|agy",
				strconv.FormatInt(gen, 10),
				strconv.FormatInt(lastOut, 10),
				"1",
				"0",
				strconv.Itoa(w),
				strconv.Itoa(h),
				strconv.Itoa(alt),
			}, "\t")
	}

	base := time.Unix(1000, 0)
	// First poll always captures.
	setMeta(false, 10, 995, 120, 40, 0)
	if err := watch.poll(context.Background(), prDraft, "%1", base); err != nil {
		t.Fatal(err)
	}
	if captures != 1 {
		t.Fatalf("initial captures = %d, want 1", captures)
	}

	// Unchanged generation/dimensions/alternate_on within the resync interval
	// skips capture while the pane shows a working indicator.
	if err := watch.poll(context.Background(), prDraft, "%1", base.Add(15*time.Second)); err != nil {
		t.Fatal(err)
	}
	if captures != 1 {
		t.Fatalf("unchanged metadata triggered capture (%d != 1)", captures)
	}
	// A diagnosis never reads the cached screen: the poll that starts one
	// captures first, and still passes PTYIdleSeconds to System One.
	if err := watch.poll(context.Background(), prDraft, "%1", base.Add(35*time.Second)); err != nil {
		t.Fatal(err)
	}
	if captures != 2 {
		t.Fatalf("captures at diagnosis = %d, want 2", captures)
	}
	select {
	case <-started:
		if seenEvidence.PTYIdleSeconds == nil || *seenEvidence.PTYIdleSeconds != 40 {
			t.Fatalf("PTYIdleSeconds = %v, want 40", seenEvidence.PTYIdleSeconds)
		}
	case <-time.After(time.Second):
		t.Fatal("systemOne did not trigger on time")
	}
	// While the request is in flight the screen is re-read, so its result is
	// only published for a screen that is still there.
	deadline := time.Now().Add(time.Second)
	for len(watch.systemOneResult) == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if err := watch.poll(context.Background(), prDraft, "%1", base.Add(40*time.Second)); err != nil {
		t.Fatal(err)
	}
	if captures != 3 || watch.systemOneResult != nil {
		t.Fatalf("publishing poll: captures = %d, want 3; pending = %v", captures, watch.systemOneResult != nil)
	}
	if err := watch.poll(context.Background(), prDraft, "%1", base.Add(60*time.Second)); err != nil {
		t.Fatal(err)
	}
	if captures != 3 {
		t.Fatalf("captures after diagnosis = %d, want 3", captures)
	}

	// Resync interval (60s since the last capture) forces a capture even when
	// metadata is unchanged.
	if err := watch.poll(context.Background(), prDraft, "%1", base.Add(100*time.Second)); err != nil {
		t.Fatal(err)
	}
	if captures != 4 {
		t.Fatalf("resync captures = %d, want 4", captures)
	}

	// Generation change forces a capture.
	setMeta(false, 11, 1065, 120, 40, 0)
	if err := watch.poll(context.Background(), prDraft, "%1", base.Add(105*time.Second)); err != nil {
		t.Fatal(err)
	}
	if captures != 5 {
		t.Fatalf("generation change captures = %d, want 5", captures)
	}

	// Resize forces a capture.
	setMeta(false, 11, 1065, 100, 40, 0)
	if err := watch.poll(context.Background(), prDraft, "%1", base.Add(110*time.Second)); err != nil {
		t.Fatal(err)
	}
	if captures != 6 {
		t.Fatalf("resize captures = %d, want 6", captures)
	}

	// Alternate screen change forces a capture.
	setMeta(false, 11, 1065, 100, 40, 1)
	if err := watch.poll(context.Background(), prDraft, "%1", base.Add(115*time.Second)); err != nil {
		t.Fatal(err)
	}
	if captures != 7 {
		t.Fatalf("alternate_on change captures = %d, want 7", captures)
	}

	// Entering and exiting copy-mode forces a capture upon return.
	setMeta(true, 11, 1065, 100, 40, 1)
	if err := watch.poll(context.Background(), prDraft, "%1", base.Add(120*time.Second)); err != nil {
		t.Fatal(err)
	}
	setMeta(false, 11, 1065, 100, 40, 1)
	if err := watch.poll(context.Background(), prDraft, "%1", base.Add(125*time.Second)); err != nil {
		t.Fatal(err)
	}
	if captures != 8 {
		t.Fatalf("exiting copy-mode captures = %d, want 8", captures)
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
			watch := prPaneWatch{executor: ex, number: 333, out: io.Discard}
			now := time.Unix(500, 0)
			for i := 0; i < 3; i++ {
				if err := watch.poll(context.Background(), prDraft, "%1", now.Add(time.Duration(i)*2*time.Second)); err != nil {
					t.Fatal(err)
				}
			}
			if captures != 3 {
				t.Fatalf("legacy captures = %d, want 3", captures)
			}
		})
	}
}

func TestPRPaneWatchRespawnResetsCachedObservations(t *testing.T) {
	ex := tmux.NewFakeExecutor()
	screen := "⣟ Running command... 4s\n" + agyRunningFixture
	captures := 0
	ex.CaptureHook = func(string, int) (string, error) {
		captures++
		return screen, nil
	}
	evidence := make(chan prPaneEvidence, 2)
	watch := prPaneWatch{
		executor:      ex,
		number:        333,
		out:           io.Discard,
		quiet:         true,
		diagnoseAfter: 30 * time.Second,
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
	if captures != 1 {
		t.Fatalf("captures before respawn = %d, want 1", captures)
	}

	setPID(200)
	screen = ""
	poll(20 * time.Second)
	if captures != 2 {
		t.Fatalf("respawn captures = %d, want 2", captures)
	}
	if watch.lastScreen != "" || watch.lastOutput != "" || watch.sawActivity || watch.systemOneFrame != "" {
		t.Fatalf("stale observations survived respawn: screen=%q output=%q sawActivity=%v frame=%q",
			watch.lastScreen, watch.lastOutput, watch.sawActivity, watch.systemOneFrame)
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
// metadata field stays identical. A screen that raised an alert, or one a
// diagnosis is about to read, must therefore come from a fresh capture.
func TestPRPaneWatchDoesNotTrustCacheForAlertsOrDiagnosis(t *testing.T) {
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
		if watch.lastActivity == prPaneNeedsInput || watch.lastScreen != "" || watch.last == prPaneNeedsInput {
			t.Fatalf("stale approval survived: activity=%v last=%v screen=%q", watch.lastActivity, watch.last, watch.lastScreen)
		}
	})

	t.Run("diagnosis reads a fresh capture", func(t *testing.T) {
		ex := tmux.NewFakeExecutor()
		ex.ExecResult["display-message -p -t %1 "+paneStateFormat] = meta
		screen := "⣟ Running command... 4s\n" + agyRunningFixture
		captures := 0
		ex.CaptureHook = func(string, int) (string, error) {
			captures++
			return screen, nil
		}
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
		if captures != 1 {
			t.Fatalf("captures before diagnosis = %d, want 1", captures)
		}
		// The screen is cleared with no metadata change just before the
		// diagnosis would fire: it must not be diagnosed from the cache.
		screen = ""
		if err := watch.poll(context.Background(), prDraft, "%1", base.Add(31*time.Second)); err != nil {
			t.Fatal(err)
		}
		if captures != 2 || len(diagnosed) != 0 {
			t.Fatalf("captures=%d diagnosed=%q", captures, diagnosed)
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

// A failed capture reports the pane unavailable. The next poll must look again
// rather than announce the state it cached before the failure.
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
	poll(2 * time.Second)
	if captures != 1 {
		t.Fatalf("captures = %d, want 1", captures)
	}
	captureErr = errors.New("capture failed")
	ex.ExecResult["display-message -p -t %1 "+paneStateFormat] = "0|0||agy\t2\t995\t0\t0\t120\t40\t0\t77"
	poll(4 * time.Second)
	if captures != 2 || watch.last != prPaneUnavailable {
		t.Fatalf("captures=%d last=%v", captures, watch.last)
	}
	captureErr = nil
	ex.ExecResult["display-message -p -t %1 "+paneStateFormat] = "0|0||agy\t1\t995\t0\t0\t120\t40\t0\t77"
	poll(6 * time.Second)
	if captures != 3 || watch.last != prPaneWorking {
		t.Fatalf("after recovery: captures=%d last=%v", captures, watch.last)
	}
}

// The composer and prompt rows are filtered out of the tracked output, but a
// diagnosis depends on them. A request in flight must not survive a change
// there, while a ticking busy timer must not cancel it.
const piRuleFixture = "────────────────────────────────────────\n"
const piFooterFixture = "~/project\n12.5%/200k"

// openCodeFooterWithSidebar is the working footer with sidebar text on the same
// row, past the composer's 75 columns.
func openCodeFooterWithSidebar(sidebar string) string {
	footer := []rune("   ■■■⬝⬝⬝ esc interrupt                shift+tab agents  ctrl+p commands")
	return string(footer) + strings.Repeat(" ", 80-len(footer)) + sidebar
}

const openCodeSessionFixture = "Reply from the agent\n  ┃\n  ┃\n  ┃\n  ┃  Build · Local Test\n  ╹▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀\n"

func TestPRPaneWatchSystemOneResultFollowsControlRows(t *testing.T) {
	const transcript = "● Migration plan written to docs/plan.md\n\n"
	for _, tc := range []struct {
		name          string
		before, after string
		wantPublished bool
		newOutput     bool
	}{
		{
			name:      "composer text cleared",
			before:    transcript + "❯ Run the pending migration",
			after:     transcript + "❯",
			newOutput: true,
		},
		{
			name:          "busy timer ticked",
			before:        "⣟ Running command... 4s\n" + agyRunningFixture,
			after:         "⣯ Running command... 9s\n" + agyRunningFixture,
			wantPublished: true,
			newOutput:     true,
		},
		{
			name:      "number in the composer edited",
			before:    transcript + "❯ Run migration 12",
			after:     transcript + "❯ Run migration 13",
			newOutput: true,
		},
		{
			name:      "composer row ending like a working line, number edited",
			before:    transcript + "❯ Run migration 12 (esc to interrupt)",
			after:     transcript + "❯ Run migration 13 (esc to interrupt)",
			newOutput: true,
		},
		{
			name:      "unprefixed row ending like a working line, number edited",
			before:    transcript + "Run migration 12 (esc to interrupt)",
			after:     transcript + "Run migration 13 (esc to interrupt)",
			newOutput: true,
		},
		{
			name:      "composer continuation row, duration inside an interrupt parenthesis edited",
			before:    transcript + "❯ Please\nRun migration (wait 12s before retrying • esc to interrupt)",
			after:     transcript + "❯ Please\nRun migration (wait 15s before retrying • esc to interrupt)",
			newOutput: true,
		},
		{
			name:      "composer row in the indicator format after a blank row, time edited",
			before:    transcript + "❯ Please\n\nRun migration (12s • esc to interrupt)",
			after:     transcript + "❯ Please\n\nRun migration (15s • esc to interrupt)",
			newOutput: true,
		},
		{
			name:          "Claude working line above its boxed prompt ticked",
			before:        "❯ hi\n\n✻ Thinking… (12s · ↓ 1.2k tokens · esc to interrupt)\n\n" + piRuleFixture + "❯\n" + piRuleFixture + "  ? for shortcuts",
			after:         "❯ hi\n\n✶ Thinking… (15s · ↓ 1.9k tokens · esc to interrupt)\n\n" + piRuleFixture + "❯\n" + piRuleFixture + "  ? for shortcuts",
			wantPublished: true,
			newOutput:     true,
		},
		{
			name:      "unprefixed row, duration inside an interrupt parenthesis edited",
			before:    transcript + "Run migration (wait 12s before retrying • esc to interrupt)",
			after:     transcript + "Run migration (wait 15s before retrying • esc to interrupt)",
			newOutput: true,
		},
		{
			name:          "Codex working line timer ticked",
			before:        "Running tests\n• Working (59s • esc to interrupt)\n› Ask anything",
			after:         "Running tests\n• Working (1m 02s • esc to interrupt)\n› Ask anything",
			wantPublished: true,
			newOutput:     true,
		},
		{
			name:      "OpenCode sidebar file name on the interrupt footer row",
			before:    openCodeSessionFixture + openCodeFooterWithSidebar("migration-12.sql"),
			after:     openCodeSessionFixture + openCodeFooterWithSidebar("migration-13.sql"),
			newOutput: true,
		},
		{
			name:          "OpenCode progress bar ticked beside a sidebar",
			before:        openCodeSessionFixture + openCodeFooterWithSidebar("migration-12.sql"),
			after:         openCodeSessionFixture + strings.Replace(openCodeFooterWithSidebar("migration-12.sql"), "■■■⬝⬝⬝", "■■■■⬝⬝", 1),
			wantPublished: true,
			newOutput:     true,
		},
		{
			name:      "OpenCode footer changed from working to retrying",
			before:    openCodeSessionFixture + "   ■■■⬝⬝⬝ esc interrupt                shift+tab agents  ctrl+p commands",
			after:     openCodeSessionFixture + "   ■■■⬝⬝⬝ [retrying in 2s attempt #1]    esc interrupt",
			newOutput: true,
		},
		{
			name:          "OpenCode retry countdown and progress bar ticked",
			before:        openCodeSessionFixture + "   ■■■⬝⬝⬝ [retrying in 12s attempt #1]    esc interrupt",
			after:         openCodeSessionFixture + "   ■■■■⬝⬝ [retrying in 9s attempt #1]    esc interrupt",
			wantPublished: true,
			newOutput:     true,
		},
		{
			name:          "Pi status timer gained a digit and its rule lost a cell",
			before:        "Reply from the agent\n── ⠋ Working… 9s (esc to interrupt) ──────\n\n" + piRuleFixture + piFooterFixture,
			after:         "Reply from the agent\n── ⠙ Working… 10s (esc to interrupt) ─────\n\n" + piRuleFixture + piFooterFixture,
			wantPublished: true,
			newOutput:     true,
		},
		{
			name:      "Pi status changed from working to retrying",
			before:    "Reply from the agent\n── ⠋ Working… 9s (esc to interrupt) ──────\n\n" + piRuleFixture + piFooterFixture,
			after:     "Reply from the agent\n── ⠋ Retrying… 9s (esc to interrupt) ─────\n\n" + piRuleFixture + piFooterFixture,
			newOutput: true,
		},
		{
			name:      "working line gained a reconnect notice",
			before:    "● Editing files\n\nWorking (12s • esc to interrupt)",
			after:     "● Editing files\n\nReconnecting 3/5 (14s • esc to interrupt)",
			newOutput: true,
		},
		{
			name:          "nothing changed",
			before:        transcript + "❯ Run the pending migration",
			after:         transcript + "❯ Run the pending migration",
			wantPublished: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ex := tmux.NewFakeExecutor()
			setGen := func(gen int) {
				ex.ExecResult["display-message -p -t %1 "+paneStateFormat] =
					"0|0||claude\t" + strconv.Itoa(gen) + "\t995\t0\t0\t120\t40\t0\t77"
			}
			setGen(1)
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
			pending := watch.systemOneResult
			close(release)
			deadline := time.Now().Add(time.Second)
			for len(pending) == 0 && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			screen = tc.after
			if tc.newOutput {
				setGen(2)
			}
			if err := watch.poll(context.Background(), prDraft, "%1", base.Add(33*time.Second)); err != nil {
				t.Fatal(err)
			}
			if published := strings.Contains(out.String(), "old screen"); published != tc.wantPublished {
				t.Fatalf("published=%v want %v out=%q", published, tc.wantPublished, out.String())
			}
		})
	}
}

func TestPRPaneIndicatorEvidence(t *testing.T) {
	for _, tc := range []struct{ name, a, b string }{
		{"working line timer", workingLineEvidence("Working (59s • esc to interrupt)"), workingLineEvidence("Working (1m 02s • esc to interrupt)")},
		{"working line spinner, timer and tokens",
			workingLineEvidence("✻ Thinking… (1h 2m 3s · ↓ 12.4k tokens · esc to interrupt)"),
			workingLineEvidence("✶ Thinking… (1h 2m 9s · ↓ 15.1k tokens · esc to interrupt)")},
		{"Pi status", piStatusEvidence("── ⠋ Working… 9s (esc to interrupt) ──────"), piStatusEvidence("── ⠙ Working… 10s (esc to interrupt) ─────")},
		{"OpenCode footer", openCodeFooterEvidence("   ■■■⬝⬝⬝ [retrying in 12s attempt #1]    esc interrupt", 2, 75),
			openCodeFooterEvidence("   ■■■■⬝⬝ [retrying in 9s attempt #1]    esc interrupt", 2, 75)},
	} {
		if tc.a != tc.b {
			t.Errorf("%s: repaint changed the evidence: %q vs %q", tc.name, tc.a, tc.b)
		}
	}
	for _, tc := range []struct{ name, a, b string }{
		{"text before the indicator", workingLineEvidence("Run migration 12 (esc to interrupt)"), workingLineEvidence("Run migration 13 (esc to interrupt)")},
		{"duration before the indicator", workingLineEvidence("sleep 5s (12s • esc to interrupt)"), workingLineEvidence("sleep 9s (12s • esc to interrupt)")},
		{"bare number in the indicator", workingLineEvidence("Working (3 esc to interrupt)"), workingLineEvidence("Working (4 esc to interrupt)")},
		{"prompt row ending like an indicator", workingLineEvidence("❯ wait 5s (12s • esc to interrupt)"), workingLineEvidence("❯ wait 5s (15s • esc to interrupt)")},
		{"working line state", workingLineEvidence("Working (12s • esc to interrupt)"), workingLineEvidence("Reconnecting 3/5 (14s • esc to interrupt)")},
		{"text with a duration inside the parenthesis",
			workingLineEvidence("Run migration (wait 12s before retrying • esc to interrupt)"),
			workingLineEvidence("Run migration (wait 15s before retrying • esc to interrupt)")},
		{"word beside the time field", workingLineEvidence("Working (about 12s • esc to interrupt)"), workingLineEvidence("Working (about 15s • esc to interrupt)")},
		{"nested parenthesis", workingLineEvidence("Run (a) 12s • esc to interrupt"), workingLineEvidence("Run (a) 15s • esc to interrupt")},
		{"Pi status state", piStatusEvidence("── Working… 9s ──────"), piStatusEvidence("── Retrying… 9s ─────")},
		{"Pi status number", piStatusEvidence("── Step 3 of 5 ──────"), piStatusEvidence("── Step 4 of 5 ──────")},
		{"OpenCode retry attempt", openCodeFooterEvidence("   ■■■⬝⬝⬝ [retrying in 2s attempt #1]    esc interrupt", 2, 75),
			openCodeFooterEvidence("   ■■■⬝⬝⬝ [retrying in 2s attempt #2]    esc interrupt", 2, 75)},
		{"OpenCode sidebar beyond the composer", openCodeFooterEvidence("   ■■■⬝⬝⬝ esc interrupt   migration-12.sql 5s", 2, 24),
			openCodeFooterEvidence("   ■■■⬝⬝⬝ esc interrupt   migration-13.sql 9s", 2, 24)},
	} {
		if tc.a == tc.b {
			t.Errorf("%s: change lost, both give %q", tc.name, tc.a)
		}
	}
}

// Only an identified progress indicator is normalized. Everything else the
// model is shown, composer and sidebar text above all, is compared as it is.
func TestPRPaneEvidenceKey(t *testing.T) {
	piWorking := func(status string) string {
		return "Reply from the agent\n" + status + "\n\n" + piRuleFixture + piFooterFixture
	}
	openCodeDraft := func(text string) string {
		return strings.Replace(openCodeSessionFixture, "  ┃\n  ┃\n", "  ┃\n  ┃  "+text+"\n", 1) +
			"  ~/hufu1                                  9.2K (0%)  ctrl+p commands          Sidebar"
	}
	for _, tc := range []struct {
		name string
		a, b string
		same bool
	}{
		{name: "agy spinner and age", same: true,
			a: "⣟ Running command... 4s\n" + agyRunningFixture, b: "⣯ Running command... 12s\n" + agyRunningFixture},
		{name: "Pi status timer and rule", same: true,
			a: piWorking("── ⠋ Working… 9s (esc to interrupt) ──────"), b: piWorking("── ⠙ Working… 10s (esc to interrupt) ─────")},
		{name: "OpenCode retry countdown", same: true,
			a: openCodeSessionFixture + "   ■■■⬝⬝⬝ [retrying in 12s attempt #1]    esc interrupt",
			b: openCodeSessionFixture + "   ■■■■⬝⬝ [retrying in 9s attempt #1]    esc interrupt"},
		{name: "Codex working line above its prompt", same: true,
			a: "Running tests\n• Working (59s • esc to interrupt)\n› Ask anything",
			b: "Running tests\n• Working (1m 02s • esc to interrupt)\n› Ask anything"},
		{name: "Codex working line with a trailing note", same: true,
			a: "• Reviewing approval request (1m 05s • esc to interrupt) · 1 background terminal\n\n› Ask anything",
			b: "• Reviewing approval request (1m 09s • esc to interrupt) · 1 background terminal\n\n› Ask anything"},
		{name: "Claude working line above its boxed prompt, after an earlier prompt", same: true,
			a: "❯ hi\n\n✻ Thinking… (12s · ↓ 1.2k tokens · esc to interrupt)\n\n" + piRuleFixture + "❯\n" + piRuleFixture + "  ? for shortcuts",
			b: "❯ hi\n\n✶ Thinking… (15s · ↓ 1.9k tokens · esc to interrupt)\n\n" + piRuleFixture + "❯\n" + piRuleFixture + "  ? for shortcuts"},
		{name: "working line under a rule in the transcript", same: true,
			a: "| a |\n" + piRuleFixture + "• Working (59s • esc to interrupt)\n\n› Ask anything",
			b: "| a |\n" + piRuleFixture + "• Working (1m 02s • esc to interrupt)\n\n› Ask anything"},
		{name: "working line timer and tokens", same: true,
			a: "● Editing\n\n✻ Thinking… (12s · ↓ 1.2k tokens · esc to interrupt)",
			b: "● Editing\n\n✶ Thinking… (15s · ↓ 1.9k tokens · esc to interrupt)"},

		{name: "prompt line number edited",
			a: "● done\n\n❯ Run migration 12", b: "● done\n\n❯ Run migration 13"},
		{name: "prompt line cleared",
			a: "● done\n\n❯ Run the pending migration", b: "● done\n\n❯"},
		{name: "OpenCode draft number edited",
			a: openCodeDraft("Run migration 12"), b: openCodeDraft("Run migration 13")},
		{name: "Pi unsent input number edited",
			a: piRuleFixture + "> Run migration 12\n" + piRuleFixture + piFooterFixture,
			b: piRuleFixture + "> Run migration 13\n" + piRuleFixture + piFooterFixture},
		{name: "numbered selection moved",
			a: "Would you like to run the following command?\n› 1. Yes\n  2. No", b: "Would you like to run the following command?\n  1. Yes\n› 2. No"},
		{name: "transcript number changed",
			a: "step 3 of 5\n\n❯", b: "step 4 of 5\n\n❯"},
		{name: "duration in a prompt is input, not a timer",
			a: "● done\n\n❯ sleep 5s", b: "● done\n\n❯ sleep 9s"},
		{name: "OpenCode working to retrying",
			a: openCodeSessionFixture + "   ■■■⬝⬝⬝ esc interrupt                shift+tab agents  ctrl+p commands",
			b: openCodeSessionFixture + "   ■■■⬝⬝⬝ [retrying in 2s attempt #1]    esc interrupt"},
		{name: "prompt line ending like a working line",
			a: "● done\n\n❯ Run migration 12 (esc to interrupt)", b: "● done\n\n❯ Run migration 13 (esc to interrupt)"},
		{name: "unprefixed composer row ending like a working line",
			a: "● done\n\nRun migration 12 (esc to interrupt)", b: "● done\n\nRun migration 13 (esc to interrupt)"},
		{name: "composer continuation row with a duration inside an interrupt parenthesis",
			a: "● done\n\n❯ Please\nRun migration (wait 12s before retrying • esc to interrupt)",
			b: "● done\n\n❯ Please\nRun migration (wait 15s before retrying • esc to interrupt)"},
		{name: "composer continuation row in the exact indicator format",
			a: "● done\n\n❯ Please\nrun it (12s • esc to interrupt)",
			b: "● done\n\n❯ Please\nrun it (15s • esc to interrupt)"},
		{name: "composer row in the indicator format after a blank row",
			a: "● done\n\n❯ Please\n\nRun migration (12s • esc to interrupt)",
			b: "● done\n\n❯ Please\n\nRun migration (15s • esc to interrupt)"},
		{name: "composer row in the indicator format after two blank rows and text",
			a: "● done\n\n❯ Please\n\nfirst\n\n\nRun migration (12s • esc to interrupt)",
			b: "● done\n\n❯ Please\n\nfirst\n\n\nRun migration (15s • esc to interrupt)"},
		{name: "boxed composer row in the indicator format",
			a: "● done\n" + piRuleFixture + "First line\n\nRun migration (12s • esc to interrupt)\n" + piRuleFixture + piFooterFixture,
			b: "● done\n" + piRuleFixture + "First line\n\nRun migration (15s • esc to interrupt)\n" + piRuleFixture + piFooterFixture},
		{name: "OpenCode draft row in the indicator format",
			a: openCodeDraft("Run migration (12s • esc to interrupt)"), b: openCodeDraft("Run migration (15s • esc to interrupt)")},
		{name: "OpenCode sidebar on the interrupt footer row",
			a: openCodeSessionFixture + openCodeFooterWithSidebar("migration-12.sql"),
			b: openCodeSessionFixture + openCodeFooterWithSidebar("migration-13.sql")},
		{name: "OpenCode retry attempt advanced",
			a: openCodeSessionFixture + "   ■■■⬝⬝⬝ [retrying in 2s attempt #1]    esc interrupt",
			b: openCodeSessionFixture + "   ■■■⬝⬝⬝ [retrying in 2s attempt #2]    esc interrupt"},
		{name: "agy tool row file name",
			a: "⣟ Reading migration-12.sql · 4s\n" + agyRunningFixture, b: "⣟ Reading migration-13.sql · 4s\n" + agyRunningFixture},
		{name: "screen cleared", a: "Allow command? (y/n)", b: ""},
	} {
		if got := prPaneEvidenceKey(tc.a) == prPaneEvidenceKey(tc.b); got != tc.same {
			t.Errorf("%s: same=%v, want %v\n%q\n%q", tc.name, got, tc.same, prPaneEvidenceKey(tc.a), prPaneEvidenceKey(tc.b))
		}
	}
}

// After a result is dropped the wait starts over from the current screen, and
// the next diagnosis is asked about that screen.
func TestPRPaneWatchRediagnosesAfterDroppedResult(t *testing.T) {
	ex := tmux.NewFakeExecutor()
	ex.ExecResult["display-message -p -t %1 "+paneStateFormat] = "0|0||opencode\t1\t995\t0\t0\t120\t40\t0\t77"
	screen := openCodeSessionFixture + "   ■■■⬝⬝⬝ esc interrupt                shift+tab agents  ctrl+p commands"
	ex.CaptureHook = func(string, int) (string, error) { return screen, nil }
	requests := make(chan prPaneEvidence, 4)
	var out strings.Builder
	watch := prPaneWatch{
		executor: ex, number: 333, out: &out, quiet: true, diagnoseAfter: 30 * time.Second,
		systemOne: func(_ context.Context, e prPaneEvidence) (prPaneDiagnosis, error) {
			requests <- e
			return prPaneDiagnosis{State: "still_working", Summary: "diagnosis " + strconv.Itoa(len(e.Observations[1].Pane))}, nil
		},
	}
	t.Cleanup(watch.resetSystemOne)
	base := time.Unix(1000, 0)
	poll := func(after time.Duration) {
		t.Helper()
		if err := watch.poll(context.Background(), prDraft, "%1", base.Add(after)); err != nil {
			t.Fatal(err)
		}
	}
	waitResult := func() {
		t.Helper()
		pending := watch.systemOneResult
		deadline := time.Now().Add(time.Second)
		for len(pending) == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if len(pending) == 0 {
			t.Fatal("System One result did not arrive")
		}
	}
	poll(0)
	poll(31 * time.Second)
	waitResult()
	screen = openCodeSessionFixture + "   ■■■⬝⬝⬝ [retrying in 2s attempt #1]    esc interrupt"
	poll(33 * time.Second)
	if out.Len() != 0 || watch.diagnosed || !watch.lastProgress.Equal(base.Add(33*time.Second)) {
		t.Fatalf("out=%q diagnosed=%v lastProgress=%v", out.String(), watch.diagnosed, watch.lastProgress)
	}
	poll(50 * time.Second)
	if len(requests) != 1 {
		t.Fatalf("requests before the new wait elapsed = %d, want 1", len(requests))
	}
	poll(64 * time.Second)
	waitResult()
	poll(66 * time.Second)
	if len(requests) != 2 {
		t.Fatalf("requests = %d, want 2", len(requests))
	}
	<-requests
	second := <-requests
	if !strings.Contains(second.Observations[0].Pane, "retrying") || !strings.Contains(second.Observations[1].Pane, "retrying") {
		t.Fatalf("second diagnosis was not asked about the retry screen: %+v", second.Observations)
	}
	if strings.Count(out.String(), "System One diagnostic") != 1 {
		t.Fatalf("out = %q", out.String())
	}
}

// A published diagnosis answers for the screen it was asked about. When the
// pane later moves to a different state on a row the output tracking ignores,
// the new screen gets its own diagnosis after the usual wait, whether the
// change is seen through new PTY output or only at the resync.
func TestPRPaneWatchRediagnosesAfterPublishedResultGoesStale(t *testing.T) {
	const working = openCodeSessionFixture + "   ■■■⬝⬝⬝ esc interrupt                shift+tab agents  ctrl+p commands"
	const retrying = openCodeSessionFixture + "   ■■■⬝⬝⬝ [retrying in 2s attempt #1]    esc interrupt"
	for _, tc := range []struct {
		name      string
		newOutput bool
		seenAt    time.Duration
	}{
		{name: "seen through new PTY output", newOutput: true, seenAt: 35 * time.Second},
		{name: "seen only at the resync", seenAt: 93 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ex := tmux.NewFakeExecutor()
			setGen := func(gen int) {
				ex.ExecResult["display-message -p -t %1 "+paneStateFormat] =
					"0|0||opencode\t" + strconv.Itoa(gen) + "\t995\t0\t0\t120\t40\t0\t77"
			}
			setGen(1)
			screen := working
			ex.CaptureHook = func(string, int) (string, error) { return screen, nil }
			requests := make(chan prPaneEvidence, 4)
			var out strings.Builder
			watch := prPaneWatch{
				executor: ex, number: 333, out: &out, quiet: true, diagnoseAfter: 30 * time.Second,
				systemOne: func(_ context.Context, e prPaneEvidence) (prPaneDiagnosis, error) {
					requests <- e
					return prPaneDiagnosis{State: "still_working", Summary: "ok"}, nil
				},
			}
			t.Cleanup(watch.resetSystemOne)
			base := time.Unix(1000, 0)
			poll := func(after time.Duration) {
				t.Helper()
				if err := watch.poll(context.Background(), prDraft, "%1", base.Add(after)); err != nil {
					t.Fatal(err)
				}
			}
			waitResult := func() {
				t.Helper()
				pending := watch.systemOneResult
				deadline := time.Now().Add(time.Second)
				for len(pending) == 0 && time.Now().Before(deadline) {
					time.Sleep(time.Millisecond)
				}
				if len(pending) == 0 {
					t.Fatal("System One result did not arrive")
				}
			}
			poll(0)
			poll(31 * time.Second)
			waitResult()
			poll(33 * time.Second)
			if strings.Count(out.String(), "System One diagnostic") != 1 {
				t.Fatalf("first diagnosis not published: %q", out.String())
			}

			screen = retrying
			if tc.newOutput {
				setGen(2)
			}
			for at := 35 * time.Second; at < tc.seenAt; at += 5 * time.Second {
				poll(at)
			}
			poll(tc.seenAt)
			if watch.diagnosed || !watch.lastProgress.Equal(base.Add(tc.seenAt)) {
				t.Fatalf("stale diagnosis still stands: diagnosed=%v lastProgress=%v", watch.diagnosed, watch.lastProgress)
			}
			poll(tc.seenAt + 20*time.Second)
			if len(requests) != 1 {
				t.Fatalf("requests before the new wait elapsed = %d, want 1", len(requests))
			}
			poll(tc.seenAt + 31*time.Second)
			waitResult()
			poll(tc.seenAt + 33*time.Second)
			if len(requests) != 2 || strings.Count(out.String(), "System One diagnostic") != 2 {
				t.Fatalf("requests=%d out=%q", len(requests), out.String())
			}
			<-requests
			if second := <-requests; !strings.Contains(second.Observations[1].Pane, "retrying") {
				t.Fatalf("second diagnosis was not asked about the retry screen: %+v", second.Observations)
			}
		})
	}
}

// The synchronous Ollama diagnosis follows the same rule.
func TestPRPaneWatchRediagnosesSynchronousDiagnosisWhenStale(t *testing.T) {
	ex := tmux.NewFakeExecutor()
	ex.ExecResult["display-message -p -t %1 "+paneStateFormat] = "0|0||opencode"
	screen := openCodeSessionFixture + "   ■■■⬝⬝⬝ esc interrupt                shift+tab agents  ctrl+p commands"
	ex.CaptureHook = func(string, int) (string, error) { return screen, nil }
	var diagnosed []string
	watch := prPaneWatch{
		executor: ex, number: 333, out: io.Discard, quiet: true, diagnoseAfter: 30 * time.Second,
		diagnose: func(_ context.Context, s string) (prPaneDiagnosis, error) {
			diagnosed = append(diagnosed, s)
			return prPaneDiagnosis{State: "still_working"}, nil
		},
	}
	base := time.Unix(1000, 0)
	for _, at := range []time.Duration{0, 31 * time.Second, 40 * time.Second} {
		if err := watch.poll(context.Background(), prDraft, "%1", base.Add(at)); err != nil {
			t.Fatal(err)
		}
	}
	screen = openCodeSessionFixture + "   ■■■■⬝⬝ esc interrupt                shift+tab agents  ctrl+p commands"
	for _, at := range []time.Duration{50 * time.Second, 90 * time.Second} {
		if err := watch.poll(context.Background(), prDraft, "%1", base.Add(at)); err != nil {
			t.Fatal(err)
		}
	}
	if len(diagnosed) != 1 {
		t.Fatalf("a progress-bar repaint re-diagnosed: %d", len(diagnosed))
	}
	screen = openCodeSessionFixture + "   ■■■⬝⬝⬝ [retrying in 2s attempt #1]    esc interrupt"
	for _, at := range []time.Duration{100 * time.Second, 120 * time.Second, 131 * time.Second} {
		if err := watch.poll(context.Background(), prDraft, "%1", base.Add(at)); err != nil {
			t.Fatal(err)
		}
	}
	if len(diagnosed) != 2 || !strings.Contains(diagnosed[1], "retrying") {
		t.Fatalf("diagnosed = %q", diagnosed)
	}
}
