package cmd

import (
	"bytes"
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/llmore/tmux-ai/internal/agentsession"
)

func TestPrintLoopSessions(t *testing.T) {
	raw := strings.Join([]string{
		"ai-pr-163-tmux-ai\t0\t1\t101\t" + strings.Repeat("a", 64),
		"ai-pr-163-personal\t0\t1\t101\t",
		"ai-issue-13-101\t0\t1\t104\t" + strings.Repeat("a", 64),
		"ai-issue-14-work\t0\t1\t101\t" + strings.Repeat("a", 64),
		"ai-issue-12-101\t0\t1",
		"ai-pr-17-123456789012\t0\t1\t104",
		"ai-pr-17-123456789012\t0\t1\t101",
		"tmux-ai-pr-1-101\t0\t1",
		"tmux-ai-pr-2-102\t0\t1",
		"tmux-ai-pr-2-102\t0\t0",
		"tmux-ai-issue-3-103\t1\t1",
		"tmux-ai-review-4-104\t0\t1",
		"tmux-ai-pr-5-105\t0\t1",
		"tmux-ai-pr-6-106\t0\t",
		"tmux-ai-pr-6-106\t0\t1",
		"tmux-ai-pr-7-2147483648\t0\t1",
		"tmux-ai-pr-8-repo-0123456789abcdef01234567\t0\t1\t101",
		"tmux-ai-pr-8-repo-0123456789abcdef01234567\t0\t1\t104",
		"tmux-ai-pr-9-repo-0123456789abcdef01234567\t0\t1\t101",
		"tmux-ai-pr-9-repo-0123456789abcdef01234567\t0\t1\t106",
		"personal\t0\t1",
		"tmux-ai-pr-8-108-backup\t0\t1",
	}, "\n")
	var out bytes.Buffer
	err := printLoopSessions(context.Background(), nil, &out, raw, func(pid int) error {
		switch pid {
		case 101, 106:
			return &os.SyscallError{Syscall: "process check", Err: os.ErrProcessDone}
		case 104:
			return nil
		case 105:
			return errors.New("process lookup failed")
		default:
			t.Fatalf("unexpected runner probe for PID %d", pid)
			return nil
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, line := range strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n") {
		lines = append(lines, strings.Join(strings.Fields(line), " "))
	}
	want := []string{
		"STATUS SESSION REASON",
		"CANDIDATE ai-issue-12-101 all panes exited, no clients attached, runner PID gone",
		"CANDIDATE ai-issue-14-work all panes exited, no clients attached, runner PID gone",
		"CANDIDATE ai-pr-163-tmux-ai all panes exited, no clients attached, runner PID gone",
		"CANDIDATE tmux-ai-pr-1-101 all panes exited, no clients attached, runner PID gone",
		"CANDIDATE tmux-ai-pr-9-repo-0123456789abcdef01234567 all panes exited, no clients attached, runner PID gone",
		"KEEP ai-issue-13-101 runner PID still exists",
		"KEEP ai-pr-17-123456789012 runner PID still exists",
		"KEEP tmux-ai-issue-3-103 client attached",
		"KEEP tmux-ai-pr-2-102 pane process still running",
		"KEEP tmux-ai-pr-5-105 runner PID could not be verified",
		"KEEP tmux-ai-pr-6-106 pane or client state could not be verified",
		"KEEP tmux-ai-pr-7-2147483648 runner PID could not be verified",
		"KEEP tmux-ai-pr-8-repo-0123456789abcdef01234567 runner PID still exists",
		"KEEP tmux-ai-review-4-104 runner PID still exists",
	}
	if !slices.Equal(lines, want) {
		t.Fatalf("got:\n%s\nwant:\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
}

func TestPrintLoopSessionsWithoutMatches(t *testing.T) {
	var out bytes.Buffer
	if err := printLoopSessions(context.Background(), nil, &out, "personal\t0\t1\n", nil); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != "No loop sessions found.\n" {
		t.Fatalf("unexpected output %q", got)
	}
}

func TestGroupedSessionKeepsFailedArchive(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	rec, err := agentsession.Create("codex", t.TempDir(), "PR #2 ready agent")
	if err != nil {
		t.Fatal(err)
	}
	rec.TmuxSocket, rec.TmuxStarted, rec.Pane = "/socket", "123", "%1"
	if err := rec.Fail(errors.New("missing notification")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ groupAttached, started, id, want string }{
		{"0", "123", rec.ID, "archive failed: \"missing notification\""},
		{"1", "123", "", "client attached"},
		{"0", "456", rec.ID, "unverified launch"},
		{"0", "123", "", "CANDIDATE"},
	} {
		raw := strings.Join([]string{"ai-pr-2-work", "0", "1", "101", strings.Repeat("a", 64), "ai-pr-2-work,ai-issue-1-work-eink", tc.groupAttached, "/socket", tc.started, "%1", tc.id}, "\t")
		var out bytes.Buffer
		if err := printLoopSessions(context.Background(), nil, &out, raw, func(int) error { return os.ErrProcessDone }); err != nil {
			t.Fatal(err)
		}
		got := out.String()
		if !strings.Contains(got, tc.want) || !strings.Contains(got, "ai-issue-1-work-eink") || !strings.Contains(got, "%1 exited, runner gone") || strings.Contains(got, "CANDIDATE") != (tc.want == "CANDIDATE") {
			t.Fatalf("%+v: %s", tc, got)
		}
	}
}

func TestLoopPaneActivity(t *testing.T) {
	ex, _ := agentPaneExecutor("%3", new(string))
	for screen, want := range map[string]string{"› Ask Codex to do anything": "agent at prompt", "Working (esc to interrupt)": "agent working", "Waiting for input": "agent needs input", "unknown": "live, activity unknown"} {
		ex.Captures["%3"] = screen
		if got := loopPaneActivity(context.Background(), ex, "%3"); got != want {
			t.Fatalf("%q: %s, want %s", screen, got, want)
		}
	}
	if countCalls(ex, "send-keys", "%3") != 0 {
		t.Fatal("sessions sent keys")
	}
}
