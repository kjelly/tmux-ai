package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/llmore/tmux-ai/internal/tmux"
)

func waitFixture() (*managedPRAgents, *tmux.FakeExecutor, *bytes.Buffer) {
	ex := tmux.NewFakeExecutor()
	ex.ExecResult["display-message -p -t %1 "+paneStateFormat] = "0|0||codex\t\t\t\t\t80\t24\t0\t42"
	out := new(bytes.Buffer)
	a := &managedPRAgents{
		executor: ex, out: out, activePane: "%1",
		panes:   map[prPhase]string{prDraft: "%1"},
		options: prLoopOptions{PollInterval: time.Second, PhaseTimeout: 3 * time.Minute},
	}
	return a, ex, out
}

func TestManagedAgentFinishProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, ex, out := waitFixture()
		a.handoff = issueAgentWait(12, 40)
		time.Sleep(5 * time.Second)
		start := time.Now()
		ex.CaptureHook = func(string, int) (string, error) {
			switch d := time.Since(start); {
			case d < 10*time.Second:
				return "esc to interrupt", nil
			case d < 75*time.Second:
				return "private output\nesc to interrupt", nil
			case d < 90*time.Second:
				return "Waiting for approval", nil
			default:
				return "›", nil
			}
		}
		if err := a.finishPR(t.Context()); err != nil {
			t.Fatal(err)
		}
		got := out.String()
		for _, want := range []string{"pane %1", "Issue #12, Draft PR #40. Waiting 1m5s", "50s ago", "needs human input"} {
			if !strings.Contains(got, want) {
				t.Fatalf("missing %q in %s", want, got)
			}
		}
		if strings.Count(got, "\n") != 3 || strings.Contains(got, "private") ||
			len(ex.SendKeysCalls) != 0 || countCalls(ex, "kill-pane", "%1") != 1 || time.Since(start) != 90*time.Second {
			t.Fatalf("unexpected handoff: %s", got)
		}
	})
}

func TestIssueAndPRFinishWait(t *testing.T) {
	for _, issue := range []bool{false, true} {
		name := "pr-loop"
		if issue {
			name = "issue-loop"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, ex, out := waitFixture()
				if issue {
					a.handoff = issueAgentWait(12, 40)
				}
				time.Sleep(5 * time.Second)
				start := time.Now()
				ex.ExecHook = func(args []string) (string, bool, error) {
					if time.Since(start) >= 2*time.Minute {
						return "", true, errors.New("unavailable")
					}
					return "0|0||codex\t\t\t\t\t80\t24\t0\t99", true, nil
				}
				err := a.waitRunStatus(t.Context(), "%1", 42, func(_ context.Context, r loopRunRequest) (bool, error) {
					if r != (loopRunRequest{}) {
						t.Fatalf("unexpected request %+v", r)
					}
					return time.Since(start) < 125*time.Second, nil
				})
				got := out.String()
				if err != nil || strings.Count(got, "\n") != 3 ||
					strings.Contains(got, "Issue #12, Draft PR #40. Waiting 1m5s") != issue ||
					!strings.Contains(got, "pane replaced") || !strings.Contains(got, "pane status unknown") ||
					!strings.Contains(got, "last activity unknown") || len(ex.ExecCalls) != 2 ||
					time.Since(start) != 125*time.Second {
					t.Fatalf("wait: %v, %s", err, got)
				}
			})
		})
	}
}

func TestManagedAgentFinishBoundaries(t *testing.T) {
	for _, mode := range []string{"quick", "replaced", "failure", "deadline", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, ex, out := waitFixture()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				ex.Captures["%1"] = "›"
				start := time.Now()
				switch mode {
				case "replaced":
					a.panePIDs = map[string]int{"%1": 10}
				case "failure":
					ex.CaptureError = errors.New("unavailable")
				case "deadline", "cancel":
					ex.Captures["%1"] = ""
					if mode == "cancel" {
						time.AfterFunc(5*time.Second, cancel)
					}
				}
				err := a.finishPR(ctx)
				if mode == "quick" {
					if err != nil || time.Since(start) != 0 || out.Len() != 0 || countCalls(ex, "kill-pane", "%1") != 1 {
						t.Fatalf("quick: %v %s", err, out)
					}
					return
				}
				if err == nil || countCalls(ex, "kill-pane", "%1") != 0 || len(ex.SendKeysCalls) != 0 || !strings.Contains(out.String(), "unknown") {
					t.Fatalf("error: %v %s", err, out)
				}
				if mode == "deadline" && !errors.Is(err, context.DeadlineExceeded) || mode == "cancel" && !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
			})
		})
	}
}

func TestRunWaitQuietUntilDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, ex, out := waitFixture()
		a.options.PhaseTimeout = 65 * time.Second
		start := time.Now()
		ex.ExecHook = func(args []string) (string, bool, error) {
			return fmt.Sprintf("0|0||helper\t\t%d\t\t\t80\t24\t0\t42", start.Unix()), true, nil
		}
		err := a.waitRunStatus(t.Context(), "%1", 42, func(context.Context, loopRunRequest) (bool, error) { return true, nil })
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 65*time.Second ||
			!strings.Contains(out.String(), "last observed output 1m0s ago") || len(ex.ExecCalls) != 1 {
			t.Fatalf("quiet wait: %v %s", err, out)
		}
	})
}
