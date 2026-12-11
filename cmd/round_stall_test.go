package cmd

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/llmore/tmux-ai/internal/tmux"
)

func stalledRound(t *testing.T, protocol roundControlProtocol, screen string) string {
	t.Helper()
	ex := tmux.NewFakeExecutor()
	ex.Captures["trec:2"] = screen

	oldInterval, oldTimeout, oldReceiptIdle := ppInterval, ppRoundTimeout, ppReceiptIdleTimeout
	ppInterval, ppRoundTimeout, ppReceiptIdleTimeout = 1, 1, 0
	defer func() {
		ppInterval, ppRoundTimeout, ppReceiptIdleTimeout = oldInterval, oldTimeout, oldReceiptIdle
	}()

	_, _, _, err := waitForCompletionWithFallback(context.Background(), ex, "trec:2", "old prompt", protocol, nil, nil, submitResult{})
	if err == nil {
		t.Fatal("round unexpectedly completed")
	}
	return err.Error()
}

func TestRoundTimeoutNamesTheActualStall(t *testing.T) {
	t.Run("no completion marker at all", func(t *testing.T) {
		protocol := newRoundControlProtocol(handoffTransportFile, "silent", 1, t.TempDir(), true)
		got := stalledRound(t, protocol, "still thinking about the review")
		if !strings.Contains(got, "未輸出完成標記") {
			t.Fatalf("error = %q", got)
		}
	})

	t.Run("marker without any receipt", func(t *testing.T) {
		protocol := newRoundControlProtocol(handoffTransportFile, "no-receipt", 1, t.TempDir(), true)
		got := stalledRound(t, protocol, "work done\n"+protocol.DoneMarker)
		if !strings.Contains(got, "沒有可用的 status receipt") || !strings.Contains(got, "missing") {
			t.Fatalf("error = %q", got)
		}
	})

	t.Run("marker with an invalid receipt is deferred to receipt repair", func(t *testing.T) {
		protocol := newRoundControlProtocol(handoffTransportFile, "bad-outcome", 1, t.TempDir(), true)
		screen := strings.Join([]string{
			protocol.StatusBeginMarker,
			`{"version":1,"outcome":"partially","summary":"nearly there"}`,
			protocol.StatusEndMarker,
			protocol.DoneMarker,
		}, "\n")
		ex := tmux.NewFakeExecutor()
		ex.Captures["trec:2"] = screen
		oldInterval, oldTimeout, oldSettle := ppInterval, ppRoundTimeout, ppCompletionSettleTimeout
		ppInterval, ppRoundTimeout, ppCompletionSettleTimeout = 1, 1, 0
		defer func() {
			ppInterval, ppRoundTimeout, ppCompletionSettleTimeout = oldInterval, oldTimeout, oldSettle
		}()
		output, _, _, err := waitForCompletionWithFallback(context.Background(), ex, "trec:2", "old prompt", protocol, nil, nil, submitResult{})
		if !errors.Is(err, errReceiptRepairRequired) || output != "" {
			t.Fatalf("output=%q err=%v", output, err)
		}
	})

	t.Run("text frame never closed", func(t *testing.T) {
		protocol := newRoundControlProtocol(handoffTransportText, "open-frame", 1, "", true)
		screen := strings.Join([]string{
			protocol.TextBeginMarker,
			"the payload the agent forgot to close",
			protocol.StatusBeginMarker,
			`{"version":1,"outcome":"needs_followup","summary":"done"}`,
			protocol.StatusEndMarker,
			protocol.DoneMarker,
		}, "\n")
		got := stalledRound(t, protocol, screen)
		if !strings.Contains(got, "沒有輸出結束 marker") {
			t.Fatalf("error = %q", got)
		}
	})

	t.Run("text frame opened but never begun", func(t *testing.T) {
		protocol := newRoundControlProtocol(handoffTransportText, "no-begin", 1, "", true)
		screen := strings.Join([]string{
			"the payload without its begin marker",
			protocol.TextEndMarker,
			protocol.StatusBeginMarker,
			`{"version":1,"outcome":"needs_followup","summary":"done"}`,
			protocol.StatusEndMarker,
			protocol.DoneMarker,
		}, "\n")
		got := stalledRound(t, protocol, screen)
		if !strings.Contains(got, "text handoff frame") || !strings.Contains(got, "不完整") {
			t.Fatalf("error = %q", got)
		}
	})

	t.Run("receipt without a completion marker", func(t *testing.T) {
		protocol := newRoundControlProtocol(handoffTransportFile, "receipt-only", 1, t.TempDir(), true)
		screen := strings.Join([]string{
			protocol.StatusBeginMarker,
			`{"version":1,"outcome":"needs_followup","summary":"finished but silent"}`,
			protocol.StatusEndMarker,
		}, "\n")
		got := stalledRound(t, protocol, screen)
		if !strings.Contains(got, "有效 status receipt") || !strings.Contains(got, "此 fallback 已停用") {
			t.Fatalf("error = %q", got)
		}
	})

	t.Run("goal was never closed", func(t *testing.T) {
		protocol := newRoundControlProtocol(handoffTransportFile, "open-goal", 1, t.TempDir(), true)
		protocol.GoalMode, protocol.GoalDoneMarker = true, roundControlMarker("GOAL_DONE", "open-goal", 1)
		got := stalledRound(t, protocol, "work done\n"+protocol.DoneMarker)
		if !strings.Contains(got, "goal 尚未實際關閉") {
			t.Fatalf("error = %q", got)
		}
	})

	t.Run("goal mode with no marker at all keeps the original message", func(t *testing.T) {
		protocol := newRoundControlProtocol(handoffTransportFile, "quiet-goal", 1, t.TempDir(), true)
		protocol.GoalMode, protocol.GoalDoneMarker = true, roundControlMarker("GOAL_DONE", "quiet-goal", 1)
		got := stalledRound(t, protocol, "still working")
		if !strings.Contains(got, "未先輸出 goal completion marker") {
			t.Fatalf("error = %q", got)
		}
	})
}

func TestRoundStallReportsGoalClearInstabilityInsteadOfStaleReceiptError(t *testing.T) {
	protocol := newRoundControlProtocol(handoffTransportFile, "goal-clear", 1, t.TempDir(), true)
	protocol.GoalMode = true
	diagnosis := roundStallDiagnosis{}
	diagnosis.noteMissingEnvelope(strings.Join([]string{
		protocol.StatusBeginMarker,
		`{"version":2,"outcome":"needs_followup","summary":"unsupported version"}`,
		protocol.StatusEndMarker,
		protocol.DoneMarker,
	}, "\n"), protocol)
	if diagnosis.receiptErr == nil {
		t.Fatal("expected malformed receipt to be recorded before the complete envelope arrives")
	}
	diagnosis.noteValidatedEnvelope()
	diagnosis.noteGoalClearPending()
	err := diagnosis.reason("pane:1", protocol, 1800, "goal UI still repainting")
	if !strings.Contains(err.Error(), "/goal clear") || strings.Contains(err.Error(), "invalid character") {
		t.Fatalf("goal-clear timeout diagnostic = %v", err)
	}
}

func TestRoundTimeoutReportsAnEnvelopeThatKeepsChanging(t *testing.T) {
	protocol := newRoundControlProtocol(handoffTransportFile, "unstable", 1, t.TempDir(), true)
	captures := 0
	ex := tmux.NewFakeExecutor()
	ex.CaptureHook = func(string, int) (string, error) {
		captures++
		return strings.Join([]string{
			protocol.StatusBeginMarker,
			`{"version":1,"outcome":"needs_followup","summary":"rewritten ` + strings.Repeat("x", captures) + `"}`,
			protocol.StatusEndMarker,
			protocol.DoneMarker,
		}, "\n"), nil
	}

	oldInterval, oldTimeout, oldSettle := ppInterval, ppRoundTimeout, ppCompletionSettleTimeout
	ppInterval, ppRoundTimeout, ppCompletionSettleTimeout = 1, 1, 60000
	defer func() {
		ppInterval, ppRoundTimeout, ppCompletionSettleTimeout = oldInterval, oldTimeout, oldSettle
	}()

	_, _, _, err := waitForCompletionWithFallback(context.Background(), ex, "trec:2", "old prompt", protocol, nil, nil, submitResult{})
	if err == nil || !strings.Contains(err.Error(), "始終沒有穩定") {
		t.Fatalf("error = %v", err)
	}
}

func TestRoundStallPTYAndHistoryDiagnosis(t *testing.T) {
	protocol := newRoundControlProtocol(handoffTransportFile, "pty-diag", 1, t.TempDir(), true)
	now := time.Unix(1000, 0)

	t.Run("PTY silent preserves long static screen recovery eligibility", func(t *testing.T) {
		var d roundStallDiagnosis
		d.stableFor = 20 * time.Second
		start := paneState{Known: true, OutputGeneration: 10, HasOutputGeneration: true}
		end := paneState{Known: true, OutputGeneration: 10, HasOutputGeneration: true, LastOutputTime: now.Add(-30 * time.Second), HasLastOutputTime: true}
		d.notePaneStates(start, end, now)
		err := d.err("%1", protocol, 60, "prompt")
		if !isLongStaticScreenTimeout(err) {
			t.Fatalf("lost long static screen recovery compatibility: %v", err)
		}
		if !strings.Contains(err.Error(), "PTY 完全沒有輸出") || !strings.Contains(err.Error(), "30s") {
			t.Fatalf("missing PTY silent details: %v", err)
		}
	})

	t.Run("PTY active with semantically stable screen", func(t *testing.T) {
		var d roundStallDiagnosis
		d.stableFor = 25 * time.Second
		start := paneState{Known: true, OutputGeneration: 10, HasOutputGeneration: true}
		end := paneState{Known: true, OutputGeneration: 42, HasOutputGeneration: true, LastOutputTime: now.Add(-2 * time.Second), HasLastOutputTime: true}
		d.notePaneStates(start, end, now)
		err := d.err("%1", protocol, 60, "spinner")
		if !isLongStaticScreenTimeout(err) {
			t.Fatalf("lost long static screen recovery compatibility: %v", err)
		}
		if !strings.Contains(err.Error(), "仍有輸出但畫面語意內容未變") || strings.Contains(err.Error(), "完全沒有輸出") {
			t.Fatalf("missing active-PTY static-screen detail: %v", err)
		}
	})

	// The reviewed defect: the pane answered while the prompt was being
	// submitted and then went quiet. Measured from the pre-submit baseline that
	// is output, so the round must not be reported as silent.
	t.Run("output during submission is not a silent round", func(t *testing.T) {
		var d roundStallDiagnosis
		d.stableFor = 40 * time.Second
		start := paneState{Known: true, OutputGeneration: 1, HasOutputGeneration: true}
		end := paneState{Known: true, OutputGeneration: 2, HasOutputGeneration: true, LastOutputTime: now.Add(-40 * time.Second), HasLastOutputTime: true}
		d.notePaneStates(start, end, now)
		err := d.err("%1", protocol, 60, "accepted")
		if strings.Contains(err.Error(), "完全沒有輸出") || !strings.Contains(err.Error(), "最後 PTY 輸出距今約 40s") {
			t.Fatalf("round with output during submission misreported: %v", err)
		}
	})

	t.Run("no baseline or a respawned pane makes no generation claim", func(t *testing.T) {
		end := paneState{Known: true, OutputGeneration: 2, HasOutputGeneration: true, HistoryGeneration: 0, HasHistoryGeneration: true, PID: 20, HasPID: true}
		for name, start := range map[string]paneState{
			"unknown baseline": {},
			"respawned":        {Known: true, OutputGeneration: 2, HasOutputGeneration: true, HistoryGeneration: 3, HasHistoryGeneration: true, PID: 10, HasPID: true},
		} {
			var d roundStallDiagnosis
			d.notePaneStates(start, end, now)
			if err := d.err("%1", protocol, 60, "screen"); strings.Contains(err.Error(), "PTY") || strings.Contains(err.Error(), "history") {
				t.Fatalf("%s: unexpected note: %v", name, err)
			}
		}
	})

	t.Run("history gap from generation change or collected rows", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			start, end paneState
		}{
			{
				name:  "history generation changed",
				start: paneState{Known: true, HistoryGeneration: 1, HasHistoryGeneration: true},
				end:   paneState{Known: true, HistoryGeneration: 2, HasHistoryGeneration: true},
			},
			{
				name:  "history collected increased",
				start: paneState{Known: true, HistoryCollected: 5, HasHistoryCollected: true},
				end:   paneState{Known: true, HistoryCollected: 25, HasHistoryCollected: true},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var d roundStallDiagnosis
				d.notePaneStates(tc.start, tc.end, now)
				err := d.err("%1", protocol, 60, "screen")
				if !strings.Contains(err.Error(), "history 清除或捲出 scrollback 上限") {
					t.Fatalf("missing history gap note: %v", err)
				}
			})
		}
	})

	t.Run("legacy pane state adds no spurious PTY or history notes", func(t *testing.T) {
		var d roundStallDiagnosis
		d.notePaneStates(paneState{Known: true, Command: "codex"}, paneState{Known: true, Command: "codex"}, now)
		err := d.err("%1", protocol, 60, "screen")
		if strings.Contains(err.Error(), "PTY") || strings.Contains(err.Error(), "history") {
			t.Fatalf("legacy state emitted unexpected note: %v", err)
		}
	})
}

type blockingPaneStateExecutor struct {
	*tmux.FakeExecutor
	deadlineSet bool
}

func (b *blockingPaneStateExecutor) ExecContext(ctx context.Context, args ...string) (string, error) {
	_, b.deadlineSet = ctx.Deadline()
	<-ctx.Done()
	return "", ctx.Err()
}

func TestReadPaneStateBoundedGivesUpOnUnresponsiveTmux(t *testing.T) {
	ex := &blockingPaneStateExecutor{FakeExecutor: tmux.NewFakeExecutor()}
	started := time.Now()
	state := readPaneStateBounded(context.Background(), ex, "%1", 50*time.Millisecond)
	if state.Known || !ex.deadlineSet {
		t.Fatalf("state=%+v deadlineSet=%v", state, ex.deadlineSet)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("bounded read took %s", elapsed)
	}
}

// A timed-out round reads the pane state once, at the timeout, and compares it
// with the baseline the send step recorded before pasting.
func TestWaitForCompletionStallUsesPreSubmitBaseline(t *testing.T) {
	p := newRoundControlProtocol(handoffTransportFile, "stall-baseline", 1, t.TempDir(), true)
	ex := tmux.NewFakeExecutor()
	ex.Captures["%42"] = "accepted"
	lastOutput := time.Now().Add(-time.Minute).Unix()
	ex.ExecResult["display-message -p -t %42 "+paneStateFormat] =
		"0|0||codex\t2\t" + strconv.FormatInt(lastOutput, 10) + "\t0\t0\t120\t40\t0\t77"
	oldInterval, oldTimeout := ppInterval, ppRoundTimeout
	ppInterval, ppRoundTimeout = 1, 1
	defer func() { ppInterval, ppRoundTimeout = oldInterval, oldTimeout }()

	before := paneState{Known: true, OutputGeneration: 1, HasOutputGeneration: true, PID: 77, HasPID: true}
	_, _, _, err := waitForCompletionWithFallback(context.Background(), ex, "%42", "baseline", p, nil, nil, submitResult{PaneBefore: before})
	if err == nil || strings.Contains(err.Error(), "完全沒有輸出") || !strings.Contains(err.Error(), "最後 PTY 輸出距今約") {
		t.Fatalf("err = %v", err)
	}
	queries := 0
	for _, call := range ex.ExecCalls {
		if len(call) == 5 && call[4] == paneStateFormat {
			queries++
		}
	}
	if queries != 1 {
		t.Fatalf("pane state queries = %d, want 1 (only at the timeout)", queries)
	}

	ex.ExecCalls = nil
	before.OutputGeneration = 2
	_, _, _, err = waitForCompletionWithFallback(context.Background(), ex, "%42", "baseline", p, nil, nil, submitResult{PaneBefore: before})
	if err == nil || !strings.Contains(err.Error(), "完全沒有輸出") {
		t.Fatalf("silent round err = %v", err)
	}
}
