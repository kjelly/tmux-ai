package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Keep the real GitHub checkout path, with an existing pane and a local PR ref.
type rewrittenPRForge struct {
	candidateLoopForge
	nextHead string
	reads    int
}

func (f *rewrittenPRForge) head(context.Context, string) (string, error) {
	f.reads++
	if f.reads > 1 && f.nextHead != "" {
		return f.nextHead, nil
	}
	return os.Getenv("TEST_HEAD"), nil
}

func (*rewrittenPRForge) preparePR(ctx context.Context, a *managedPRAgents, n int) error {
	a.panes = map[prPhase]string{prDraft: "%33"}
	return (githubForge{}).preparePR(ctx, a, n)
}

func rewrittenPR(t *testing.T) (repo, local, head string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	repo = initPRCheckoutRepository(t, filepath.Join(t.TempDir(), "repo"))
	git := func(args ...string) string { return checkoutGit(t, repo, args...) }
	git("config", "user.name", "test")
	git("config", "user.email", "test@example.invalid")
	git("config", "commit.gpgsign", "false")
	git("config", "url."+repo+".insteadOf", "https://github.com/example/project")
	git("switch", "-c", "topic")
	for i := range 5 {
		publishFile(t, filepath.Join(repo, "tracked.txt"), fmt.Sprintf("patch %d\n", i))
		git("commit", "-qam", "patch")
	}
	local = git("rev-parse", "HEAD")
	git("update-ref", "refs/remotes/origin/topic", local)
	git("switch", "main")
	publishFile(t, filepath.Join(repo, "unrelated"), "new base\n")
	git("add", "unrelated")
	git("commit", "-qm", "advance base")
	t.Setenv("TEST_BASE", git("rev-parse", "HEAD"))
	git("switch", "-c", "replayed", "topic")
	git("rebase", "main")
	head = git("rev-parse", "HEAD")
	git("update-ref", "refs/pull/17/head", head)
	git("switch", "topic")
	t.Setenv("TEST_HEAD", head)
	return repo, local, head
}

func TestRewrittenPRBothLoops(t *testing.T) {
	for _, kind := range []string{"pr-loop", "issue-loop"} {
		t.Run(kind, func(t *testing.T) {
			gate, task, _ := candidateFixture(t)
			repo, local, head := rewrittenPR(t)
			t.Chdir(repo)
			f := &rewrittenPRForge{}
			ctx, cancel := context.WithTimeout(context.WithValue(t.Context(), forgeContextKey{}, f), 5*time.Second)
			defer cancel()
			root := os.TempDir()
			publishFile(t, filepath.Join(root, "tmux"), `#!/bin/sh
case "$1" in
 display-message) echo '0|0||claude';;
 load-buffer|paste-buffer) ;;
 send-keys) git rev-parse HEAD >> "$TMPDIR/sent";;
 *) exit 95;;
esac
`)
			o := testPRLoopOptions()
			o.DraftPane, o.ReadyPane = "", ""
			o.DraftAgent, o.ReadyAgent = "claude", "codex"
			o.StablePolls, o.PollInterval = 1, time.Millisecond
			var out bytes.Buffer
			var issues *issueLoop
			item := 17
			if kind == "issue-loop" {
				issues = &issueLoop{out: &out, options: o}
				item = 16
			}
			run := func() error { return runPRBatch(ctx, o, []int{item}, issues, &out) }
			read := func(path string) string {
				b, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				return string(b)
			}
			if err := gate.recordReviewRound(reviewRound{Head: local, Base: os.Getenv("TEST_BASE"), Outcome: reviewPassed}, nil); err != nil {
				t.Fatal(err)
			}
			index := read(".git/index")
			err := run()
			if !errors.Is(err, errPRBranchPreparation) {
				t.Fatalf("%v\n%s", err, &out)
			}
			for _, want := range []string{"was not sent", "topic", local[:12], head[:12], "diverged", "worktree clean", "5 equivalent", "0 unmatched", "backup", "live base", "current item"} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("missing %q in %v", want, err)
				}
			}
			if _, err := os.Stat(filepath.Join(root, "sent")); !os.IsNotExist(err) {
				t.Fatal("unexpected dispatch")
			}
			if read(".git/index") != index || read("tracked.txt") != "patch 4\n" ||
				checkoutGit(t, repo, "branch", "--show-current") != "topic" ||
				checkoutGit(t, repo, "rev-parse", "HEAD", "origin/topic") != local+"\n"+local ||
				checkoutGit(t, repo, "--no-optional-locks", "status", "--porcelain") != "" {
				t.Fatal("checkout changed")
			}
			// Simulate a manual backup and alignment. Stop polling after the first dispatch.
			checkoutGit(t, repo, "branch", "backup", local)
			checkoutGit(t, repo, "switch", "main")
			checkoutGit(t, repo, "branch", "-f", "topic", head)
			if err := run(); !errors.Is(err, errTestDispatched) {
				t.Fatalf("%v\n%s", err, &out)
			}
			if got := read(filepath.Join(root, "sent")); got != head+"\n" {
				t.Fatalf("dispatches: %q", got)
			}
			for _, action := range []string{"begin", "submit"} {
				if err := gate.draftCandidate(ctx, task.dir, action, "passed", "", io.Discard); err != nil {
					t.Fatal(err)
				}
			}
			reviewed := false
			accepted, err := gate.accept(ctx, task, func(_ context.Context, c draftReadyCandidate, _ string) (draftReadyReview, error) {
				reviewed = c.Head == head && c.Base == os.Getenv("TEST_BASE")
				return draftReadyReview{draftReadyCandidate: c, Approved: &reviewed, Reason: "verified"}, nil
			}, io.Discard)
			if err != nil || !reviewed || !accepted || f.ready != 1 {
				t.Fatalf("new review=%v: %v", reviewed, err)
			}
		})
	}
}

var errTestDispatched = errors.New("test dispatch complete")

func (*rewrittenPRForge) phase(context.Context, string, int) (prPhase, error) {
	if _, err := os.Stat(filepath.Join(os.TempDir(), "sent")); err == nil {
		return "", errTestDispatched
	}
	return prDraft, nil
}

func TestPRPatchDiagnosis(t *testing.T) {
	for _, tc := range []struct {
		name string
		want []string
	}{
		{"unpublished", []string{"5 equivalent, 1 unmatched", "Preserve the unmatched"}},
		{"dirty", []string{"worktree dirty", "Preserve uncommitted changes", "5 equivalent, 0 unmatched"}},
		{"merge", []string{"counts unknown", "merge commits"}},
		{"shallow", []string{"counts unknown", "shallow"}},
		{"failed", []string{"counts unknown", "comparison failed"}},
		{"moved", []string{"counts unknown", "PR head changed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			repo, local, _ := rewrittenPR(t)
			f := &rewrittenPRForge{}
			git := func(args ...string) string { return checkoutGit(t, repo, args...) }
			switch tc.name {
			case "unpublished":
				publishFile(t, filepath.Join(repo, "local"), "only here")
				git("add", "local")
				git("commit", "-qm", "local work")
			case "dirty":
				publishFile(t, filepath.Join(repo, "tracked.txt"), "staged")
				git("add", "tracked.txt")
				publishFile(t, filepath.Join(repo, "tracked.txt"), "unstaged")
				publishFile(t, filepath.Join(repo, "untracked"), "new")
			case "merge":
				git("merge", "--no-ff", "-qm", "merge base", "main")
			case "shallow":
				publishFile(t, filepath.Join(repo, ".git", "shallow"), git("rev-parse", "topic~4")+"\n")
			case "failed":
				real, err := exec.LookPath("git")
				if err != nil {
					t.Fatal(err)
				}
				t.Setenv("REAL_GIT", real)
				t.Setenv("PATH", root+":"+os.Getenv("PATH"))
				publishFile(t, filepath.Join(root, "git"), `#!/bin/sh
case "$*" in *--cherry-mark*) exit 128;; esac
exec "$REAL_GIT" "$@"
`)
			case "moved":
				f.nextHead = local
			}
			snapshot := func() string {
				return git("rev-parse", "HEAD") + "\n" + git("ls-files", "--stage") + "\n" + git("diff") + "\n" + git("--no-optional-locks", "status", "--porcelain")
			}
			before := snapshot()
			ctx := context.WithValue(t.Context(), forgeContextKey{}, f)
			a := &managedPRAgents{checkout: repo, out: io.Discard}
			err := a.prepareCheckout(ctx, 17)
			if err == nil || snapshot() != before {
				t.Fatalf("expected refusal without checkout changes, got %v", err)
			}
			for _, want := range append(tc.want, "do not guarantee identical trees", "stopped writing", "backup branch") {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("missing %q in %v", want, err)
				}
			}
			if strings.Contains(err.Error(), "counts unknown") && strings.Contains(err.Error(), "0 unmatched") {
				t.Fatalf("misleading counts: %v", err)
			}
		})
	}
}
