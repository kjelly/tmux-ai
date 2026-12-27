package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/llmore/tmux-ai/internal/localforge"
	"github.com/llmore/tmux-ai/internal/tmux"
)

type interruptOutput struct {
	bytes.Buffer
	trigger string
}

func (o *interruptOutput) Write(p []byte) (int, error) {
	n, err := o.Buffer.Write(p)
	if o.trigger != "" && bytes.Contains(p, []byte(o.trigger)) {
		o.trigger = ""
		process, _ := os.FindProcess(os.Getpid())
		err = process.Signal(os.Interrupt)
	}
	return n, err
}

func TestForegroundInterruptAdmission(t *testing.T) {
	fakePRGH(t)
	t.Setenv("XDG_STATE_HOME", admissionState(t))
	dir, err := loopStateDir()
	if err != nil {
		t.Fatal(err)
	}
	holder, err := newLoopAdmission(dir, admissionRepo("repo-id"), 1, "")
	if err != nil {
		t.Fatal(err)
	}
	mustAdmit(t, holder, "pr#1")
	defer holder.release()
	terminal, entry := loopTerminal, pickLoopEntry
	t.Cleanup(func() { loopTerminal, pickLoopEntry = terminal, entry })
	loopTerminal = func(io.Reader) bool { return true }
	for _, issues := range []bool{false, true} {
		for _, menu := range []bool{false, true} {
			t.Run(fmt.Sprintf("issues=%t/menu=%t", issues, menu), func(t *testing.T) {
				cmd := newLoopCommand(issues)
				name := cmd.Name()
				if menu {
					pickLoopEntry = func() (bool, bool, error) { return issues, true, nil }
					cmd = newLoopEntryCommand()
				}
				cmd.SetArgs([]string{"333", "334", "-R", "owner/repo", "-A", "codex"})
				out := &interruptOutput{trigger: "Admission: waiting"}
				cmd.SetOut(out)
				cmd.SetErr(out)
				ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				defer cancel()
				err := cmd.ExecuteContext(ctx)
				if err != nil || !strings.Contains(out.String(), "Stop requested") || !strings.Contains(out.String(), "Not started: [333 334]") || !strings.Contains(out.String(), "Rerun: tmux-ai "+name+" 333 334 --agent codex --repo owner/repo") || strings.Contains(out.String(), "--observe") {
					t.Fatalf("error %v, output %s", err, out.String())
				}
				if scan := mustScan(t, holder); len(scan.leases) != 1 || scan.waiters != 0 {
					t.Fatalf("after stop: %+v", scan)
				}
			})
		}
	}
}

func interruptLoop(t *testing.T, ctx context.Context) {
	t.Helper()
	process, err := os.FindProcess(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if err := process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	select {
	case <-stopSignal(ctx):
	case <-time.After(2 * time.Second):
		t.Fatal("SIGINT not acknowledged")
	}
	if ctx.Err() != nil {
		t.Fatal("first interrupt canceled the operation")
	}
}

func TestForegroundForceCancel(t *testing.T) {
	ctx, _, finish := listenForLoopStop(t.Context(), io.Discard, "pr-loop", 17)
	defer finish()
	interruptLoop(t, ctx)
	process, _ := os.FindProcess(os.Getpid())
	if err := process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("second interrupt did not cancel")
	}
}

type interruptedReadyForge struct {
	candidateLoopForge
	t *testing.T
}

func (f *interruptedReadyForge) setReady(ctx context.Context, _ string, ready bool) error {
	if !ready {
		f.t.Fatal("unexpected rollback")
	}
	f.ready++
	interruptLoop(f.t, ctx)
	return errors.New("response lost")
}

func TestForegroundDraftReviewStop(t *testing.T) {
	for _, when := range []string{"before candidate", "before review", "during review", "Ready response lost"} {
		t.Run(when, func(t *testing.T) {
			g, task, ex := candidateFixture(t)
			f := &interruptedReadyForge{t: t}
			var forge loopForge = &f.candidateLoopForge
			if when == "Ready response lost" {
				forge = f
			}
			parent := context.WithValue(t.Context(), forgeContextKey{}, forge)
			ctx, _, finish := listenForLoopStop(parent, io.Discard, "pr-loop", 17)
			defer finish()
			if when == "before candidate" {
				interruptLoop(t, ctx)
			}
			for _, action := range []string{"begin", "submit"} {
				if err := g.draftCandidate(parent, task.dir, action, "verified", "", io.Discard); err != nil {
					t.Fatal(err)
				}
			}
			if when == "before review" {
				interruptLoop(t, ctx)
			}
			reviews := 0
			review := func(ctx context.Context, c draftReadyCandidate, _ string) (draftReadyReview, error) {
				reviews++
				if when == "during review" {
					interruptLoop(t, ctx)
				}
				approved := true
				return draftReadyReview{draftReadyCandidate: c, Approved: &approved, Reason: "verified"}, nil
			}
			accepted, err := g.accept(ctx, task, review, io.Discard)
			if when != "Ready response lost" {
				if accepted || !errors.Is(err, errLoopStopped) || f.ready != 0 || when != "during review" && reviews != 0 {
					t.Fatalf("accepted %t reviews %d ready %d err %v", accepted, reviews, f.ready, err)
				}
				if err := task.verifyStopPane(ctx, ex, testPRLoopOptions()); err != nil {
					t.Fatal(err)
				}
				resumed, err := g.resumeDraftTask(parent, ex, task.pane, nil, testPRLoopOptions(), io.Discard)
				if err != nil {
					t.Fatal(err)
				}
				accepted, err = g.accept(parent, resumed, review, io.Discard)
				if err != nil {
					t.Fatal(err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			rounds, err := g.reviewRounds()
			if !accepted || reviews != 1 || f.ready != 1 || err != nil || len(rounds) != 1 || rounds[0].Outcome != reviewPassed {
				t.Fatalf("accepted %t reviews %d ready %d rounds %+v err %v", accepted, reviews, f.ready, rounds, err)
			}
		})
	}
}

func TestForegroundStopPendingReceipt(t *testing.T) {
	g, task, ex := candidateFixture(t)
	receipt := filepath.Join(task.dir, "received")
	if err := os.Remove(receipt); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(task.dir, "prompt.txt"), []byte("published"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, _, finish := listenForLoopStop(t.Context(), io.Discard, "pr-loop", 17)
	defer finish()
	interruptLoop(t, ctx)
	o := testPRLoopOptions()
	partial, err := g.resumeDraftTask(ctx, ex, task.pane, nil, o, io.Discard)
	if !errors.Is(err, errLoopStopped) || partial == nil || partial.dir != task.dir {
		t.Fatalf("pending: %+v, %v", partial, err)
	}
	if err := os.Mkdir(receipt, 0700); err != nil {
		t.Fatal(err)
	}
	resumed, err := g.resumeDraftTask(t.Context(), ex, task.pane, nil, o, io.Discard)
	if err != nil || resumed.dir != task.dir {
		t.Fatalf("resume: %+v %v", resumed, err)
	}
	ex.ExecResult["display-message -p -t %33 #{socket_path}\n#{pane_id}\n#{pane_pid}"] = "socket\n%33\n402"
	if err := resumed.verifyStopPane(ctx, ex, o); err == nil {
		t.Fatal("would recommend observing a replaced pane")
	}
}

func TestForegroundStopBeforeEnter(t *testing.T) {
	ctx, _, finish := listenForLoopStop(t.Context(), io.Discard, "pr-loop", 17)
	defer finish()
	ex := tmux.NewFakeExecutor()
	ex.ExecResult["display-message -p -t %33 "+paneStateFormat] = "0|0||claude"
	err := submitNativePRCommand(ctx, ex, "%33", "/review 17", 0, func() error {
		interruptLoop(t, ctx)
		return nil
	}, nil)
	if !errors.Is(err, errLoopStopped) || stopState(ctx).unsent != "%33" || len(ex.SendLinesCalls) != 1 {
		t.Fatalf("delivery: %v, calls %v", err, ex.ExecCalls)
	}
	for _, args := range ex.ExecCalls {
		if args[0] == "send-keys" {
			t.Fatalf("unexpected Enter: %v", args)
		}
	}
}

type unavailableLoopForge struct{ memoryLoopForge }

func (f *unavailableLoopForge) issue(_ context.Context, _ issueLoopRepository, n int, _ time.Duration) (issueLoopStatus, error) {
	f.reads = append(f.reads, n)
	return issueLoopStatus{}, context.DeadlineExceeded
}

func TestForegroundInterruptBackoff(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for _, issues := range []bool{false, true} {
		cmd := newLoopCommand(issues)
		t.Run(cmd.Name(), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			f := &unavailableLoopForge{memoryLoopForge{fail: &prQueryError{context.DeadlineExceeded}}}
			ctx = context.WithValue(ctx, forgeContextKey{}, f)
			cmd.SetArgs([]string{"7", "9", "--agent", "codex", "--repo", "demo", "--poll-interval", "1m", "--dry-run"})
			out := &interruptOutput{trigger: "retrying in"}
			cmd.SetOut(out)
			cmd.SetErr(out)
			err := cmd.ExecuteContext(ctx)
			if err != nil || !strings.Contains(out.String(), "Rerun: tmux-ai "+cmd.Name()+" 7 9 ") || len(f.reads) != 1 || f.reads[0] != 7 {
				t.Fatalf("reads=%v err=%v output=%s", f.reads, err, out.String())
			}
		})
	}
}

// A terminal delivers Ctrl+C to the runner's whole process group. Helpers must
// not be in it, or the first interrupt kills a check, write or pane probe.
func TestForegroundHelpersLeaveTerminalGroup(t *testing.T) {
	ctx, _, finish := listenForLoopStop(t.Context(), io.Discard, "pr-loop", 17)
	defer finish()
	for name, run := range map[string]func(){
		"gh":   func() { _, _ = (githubForge{}).checks(ctx, "https://github.com/o/r/pull/1", true) },
		"ps":   func() { _, _ = paneForegroundGroup(ctx, os.Getpid()) },
		"ps-2": func() { _, _ = draftPaneProcess(ctx, fmt.Sprintf("s\n%%1\n%d", os.Getpid())) },
		"tmux": func() { _, _ = tmux.NewExecutor().ExecContext(ctx, "list-panes") },
		"git":  func() { _, _ = localforge.Open(ctx, t.TempDir()) },
		"git-2": func() {
			_, _ = runPRCheckoutCommand(ctx, "", "git", "status")
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			group := filepath.Join(dir, "group")
			tool, _, _ := strings.Cut(name, "-")
			script := "#!/bin/sh\nPATH=/usr/bin:/bin ps -o pgid= -p $$ > '" + group + "'\nexit 1\n"
			if err := os.WriteFile(filepath.Join(dir, tool), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			run()
			data, err := os.ReadFile(group)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.TrimSpace(string(data)); got == "" || got == strconv.Itoa(syscall.Getpgrp()) {
				t.Fatalf("%s runs in terminal group %q", tool, got)
			}
		})
	}
}
