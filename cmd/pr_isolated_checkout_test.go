package cmd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/llmore/tmux-ai/internal/tmux"
)

func TestPRLoopIsolatedCheckoutFollowsRewrittenForkHead(t *testing.T) {
	for _, race := range []bool{false, true} {
		t.Run(fmt.Sprintf("head moves during startup=%t", race), func(t *testing.T) {
			dir := fakePRGH(t)
			base := initPRCheckoutRepository(t, filepath.Join(dir, "base"))
			fork := filepath.Join(dir, "fork")
			checkoutGit(t, dir, "clone", "-q", "--bare", base, fork)
			useManagedPRWorkingDirectory(t, base)
			t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))
			t.Setenv("TMUXAI_TEST_PR_SOURCE", base)
			t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(dir, "git-config"))
			checkoutGit(t, base, "config", "--global", "url."+base+".insteadOf", "https://github.com/owner/repo")
			checkoutGit(t, base, "config", "--global", "url."+fork+".insteadOf", "https://github.com/fork/repo")
			mainHead := checkoutGit(t, base, "rev-parse", "HEAD")
			checkoutGit(t, base, "switch", "pr-333")
			oldHead := commitIsolatedPRTest(t, base, "original head")
			checkoutGit(t, base, "push", "-q", fork, "pr-333")
			checkoutGit(t, base, "update-ref", "refs/pull/333/head", oldHead)
			checkoutGit(t, base, "switch", "main")
			t.Setenv("TMUXAI_TEST_PR_HEAD", oldHead)
			callerStatus := checkoutGit(t, base, "status", "--porcelain")

			ex := tmux.NewFakeExecutor()
			ex.ExecResult["display-message -p -t %1 "+paneStateFormat] = "0|0||claude"
			ex.ExecResult["display-message -p -t %2 "+paneStateFormat] = "0|0||codex"
			ex.CaptureHook = func(string, int) (string, error) { return "> ", nil }
			ex.ExecHook = func(args []string) (string, bool, error) {
				switch args[0] {
				case "start-server":
					if len(args) == 7 && args[2] == "if-shell" && strings.HasPrefix(args[6], "'new-session' ") {
						return "$1 %1", true, nil
					}
					return "", true, fmt.Errorf("unexpected tmux session launch: %q", args)
				case "new-window":
					if race {
						t.Setenv("TMUXAI_TEST_PR_HEAD", oldHead)
					}
					return "%2", true, nil
				default:
					return "", false, nil
				}
			}
			shortenPRStartupStable(t)
			opts := testPRLoopOptions()
			opts.Repo, opts.DraftAgent, opts.ReadyAgent = "owner/repo", "test-draft", "test-ready"
			opts.AgentStartTimeout, opts.IsolatedCheckout = time.Second, true
			agents := managedPRAgents{executor: ex, options: opts, out: io.Discard}
			ctx := context.Background()
			var oldBranch, unpublished string
			if err := agents.send(ctx, 333, prDraft, "draft", func(_ context.Context, pane, _ string) error {
				if pane != "%1" || agents.checkout == base || checkoutGit(t, agents.checkout, "rev-parse", "HEAD") != oldHead {
					t.Fatalf("Draft launched in pane %s at checkout %q", pane, agents.checkout)
				}
				oldBranch = checkoutGit(t, agents.checkout, "branch", "--show-current")
				pushed := commitIsolatedPRTest(t, agents.checkout, "agent pushed change")
				checkoutGit(t, agents.checkout, "push")
				if got := checkoutGit(t, fork, "rev-parse", "refs/heads/pr-333"); got != pushed {
					t.Fatalf("plain git push put %s on fork, want %s", got, pushed)
				}
				unpublished = commitIsolatedPRTest(t, agents.checkout, "agent local work")
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			checkoutGit(t, base, "switch", "-c", "replacement", mainHead)
			newHead := commitIsolatedPRTest(t, base, "rewritten head")
			checkoutGit(t, base, "push", "-q", "--force", fork, "HEAD:refs/heads/pr-333")
			checkoutGit(t, base, "update-ref", "refs/pull/333/head", newHead)
			checkoutGit(t, base, "switch", "main")
			t.Setenv("TMUXAI_TEST_PR_HEAD", newHead)

			delivered := false
			err := agents.send(ctx, 333, prReady, "ready", func(_ context.Context, pane, _ string) error {
				delivered = true
				if got := checkoutGit(t, agents.checkout, "rev-parse", "HEAD"); pane != "%2" || got != newHead {
					t.Fatalf("Ready dispatched to %s at %s, want %%2 at %s", pane, got, newHead)
				}
				return nil
			})
			if race {
				if err == nil || !strings.Contains(err.Error(), "PR head changed") || delivered {
					t.Fatalf("head change during startup: delivered=%t err=%v", delivered, err)
				}
			} else if !delivered || err != nil {
				t.Fatalf("Ready dispatch: delivered=%t err=%v", delivered, err)
			}
			if got := checkoutGit(t, agents.checkout, "rev-parse", oldBranch); got != unpublished {
				t.Fatalf("earlier local branch at %s, want %s", got, unpublished)
			}
			if got := checkoutGit(t, base, "rev-parse", "pr-333"); got != oldHead {
				t.Fatalf("caller's PR branch at %s, want %s", got, oldHead)
			}
			if got := checkoutGit(t, base, "rev-parse", "HEAD"); got != mainHead {
				t.Fatalf("caller's HEAD at %s, want %s", got, mainHead)
			}
			if got := checkoutGit(t, base, "status", "--porcelain"); got != callerStatus {
				t.Fatalf("caller's status = %q, want %q", got, callerStatus)
			}
			agents.cleanupCheckout(ctx)
			if _, err := os.Stat(agents.checkout); err != nil {
				t.Fatalf("clone containing unpublished work was removed: %v", err)
			}
			checkoutGit(t, agents.checkout, "branch", "-D", oldBranch)
			agents.cleanupCheckout(ctx)
			if _, err := os.Stat(agents.checkout); !os.IsNotExist(err) {
				t.Fatalf("clone containing only published work was kept: %v", err)
			}
		})
	}
}

func TestPRLoopOwnedCheckoutPreservesInheritedIndex(t *testing.T) {
	dir := fakePRGH(t)
	source := initPRCheckoutRepository(t, filepath.Join(dir, "source"))
	caller := initPRCheckoutRepository(t, filepath.Join(dir, "caller"))
	staged := filepath.Join(caller, "staged.txt")
	if err := os.WriteFile(staged, []byte("local work"), 0o600); err != nil {
		t.Fatal(err)
	}
	checkoutGit(t, caller, "add", "staged.txt")
	index := filepath.Join(caller, ".git", "index")
	before, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_INDEX_FILE", index)
	t.Setenv("TMUXAI_TEST_PR_SOURCE", source)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))

	ctx := context.Background()
	agents := managedPRAgents{out: io.Discard}
	if err := agents.cloneRepository(ctx, "https://github.com/owner/repo", "PR"); err != nil {
		t.Fatal(err)
	}
	status, err := agents.runCheckoutCommand(ctx, "git", "status", "--porcelain")
	if err != nil || len(status) != 0 {
		t.Fatalf("dedicated status = %q, err = %v", status, err)
	}
	after, err := os.ReadFile(index)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("caller's index changed during dedicated clone or status: %v", err)
	}
}

func commitIsolatedPRTest(t *testing.T, dir, message string) string {
	t.Helper()
	checkoutGit(t, dir, "-c", "user.name=PR loop test", "-c", "user.email=pr-loop@example.invalid",
		"-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", message)
	return checkoutGit(t, dir, "rev-parse", "HEAD")
}
