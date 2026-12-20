package cmd

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/llmore/tmux-ai/internal/localforge"
)

func localIssueFixture(t *testing.T) (*localRunner, string) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	bin := t.TempDir()
	marker := filepath.Join(bin, "gh-called")
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\ntouch "+shellQuote(marker)+"\nexit 99\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Cleanup(func() {
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Error("gh called")
		}
	})
	dir := initPRCheckoutRepository(t, filepath.Join(t.TempDir(), "source"))
	ctx := t.Context()
	repo, err := localforge.Init(ctx, dir, "main")
	if err != nil {
		t.Fatal(err)
	}
	s, err := localforge.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	for _, title := range []string{"implement", "keep open"} {
		if _, err := s.Apply(ctx, localforge.Request{Kind: "issue", Action: "create", Title: title}, ""); err != nil {
			t.Fatal(err)
		}
	}
	o := prLoopOptions{Forge: "local", ForgeRepoID: repo.ID, PhaseTimeout: 15 * time.Second, PollInterval: time.Millisecond, MaxActions: 10, GenericPrompts: true}
	return &localRunner{s: s, o: o, out: io.Discard, issueAgent: "issue-agent"}, dir
}

// Model writes from the agent's own checkout, including the actual publication
// and merge transactions, while keeping the default test suite tmux-free.
func localIssueAgent(t *testing.T, task localTask) error {
	t.Helper()
	if task.Kind == "pr" {
		return localTestEffect(t, task, "passed")
	}
	ctx := t.Context()
	s, err := localforge.Open(ctx, task.Dir)
	if err != nil {
		return err
	}
	defer s.Close()

	if task.Kind != "issue" || task.Program != "issue-agent" || !strings.Contains(task.Prompt, "tmux-ai issue view 1 --forge local") || !strings.Contains(task.Prompt, "tmux-ai pr publish --forge local --head tmux-ai/issue-1") || !strings.Contains(task.Prompt, "--draft --head tmux-ai/issue-1 --closes 1 --operation-id issue/1/implement") {
		return fmt.Errorf("incorrect issue task: %+v", task)
	}
	if checkoutGit(t, task.Dir, "rev-parse", "HEAD") != task.OID {
		return errors.New("wrong worktree base")
	}
	if err = os.WriteFile(filepath.Join(task.Dir, "change"), []byte("implemented\n"), 0600); err != nil {
		return err
	}
	checkoutGit(t, task.Dir, "add", "change")
	checkoutGit(t, task.Dir, "-c", "user.name=Agent", "-c", "user.email=agent@example.invalid", "commit", "-qm", "change")
	if _, err = s.PublishHead(ctx, task.Dir, "tmux-ai/issue-1", 0, ""); err != nil {
		return err
	}
	_, err = s.Apply(ctx, localforge.Request{Kind: "pr", Action: "create", Head: "tmux-ai/issue-1", Title: "change", Draft: true, Closes: []int{1}, References: []int{2}}, "issue/1/implement")

	return err
}

func verifyIssueMerge(t *testing.T, r *localRunner, dir, before string) {
	t.Helper()
	ctx := t.Context()
	prs, err := r.s.List(ctx, "pr", "all")
	if err != nil || len(prs) != 1 || prs[0].State != "merged" {
		t.Fatal(prs, err)
	}
	pr := prs[0]
	got, err := r.s.Repo.BranchOID(ctx, "main")
	if err != nil || got != pr.MergeOID || got == before || checkoutGit(t, r.s.Repo.BareDir, "show", "-s", "--format=%P", got) != before+" "+pr.HeadOID {
		t.Fatal(pr, got, err)
	}
	t.Logf("base=%s head=%s merged=%s", before, pr.HeadOID, got)
	for n, want := range []string{"closed", "open"} {
		issue, err := r.s.Apply(ctx, localforge.Request{Kind: "issue", Action: "view", Number: n + 1}, "")
		if err != nil || issue.State != want {
			t.Fatal(issue, err)
		}
	}
	if checkoutGit(t, dir, "remote") != "" || checkoutGit(t, dir, "rev-parse", "HEAD") != before || checkoutGit(t, dir, "branch", "--show-current") != "main" {
		t.Fatal("source repo changed")
	}
	if err = r.s.Repo.FastForward(ctx, dir, got); err != nil {
		t.Fatal(err)
	}
	if checkoutGit(t, dir, "rev-parse", "HEAD") != got {
		t.Fatal("unable to retrieve merge")
	}
}

func TestLocalIssueHandoff(t *testing.T) {
	ctx := t.Context()
	r, dir := localIssueFixture(t)
	before := checkoutGit(t, dir, "rev-parse", "HEAD")
	dirty := filepath.Join(dir, "tracked.txt")
	if err := os.WriteFile(dirty, []byte("uncommitted"), 0600); err != nil {
		t.Fatal(err)
	}
	// Race an independent runner from a separate connection at two known
	// points, before and after creating the PR but before releasing the lease.
	other, err := localforge.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	competitor := &localRunner{s: other, o: r.o, out: io.Discard, issueAgent: r.issueAgent, send: func(context.Context, localTask) error { return errors.New("duplicate dispatch") }}
	compete := func(ctx context.Context, run func(context.Context, int) error) {
		t.Helper()
		result := make(chan error, 1)
		go func() { result <- run(ctx, 1) }()
		if err := <-result; !errors.Is(err, localforge.ErrClaimed) {
			t.Fatalf("race: %v", err)
		}
	}
	sends := 0
	r.send = func(ctx context.Context, task localTask) error {
		sends++
		if task.Dir == dir {
			t.Fatal("running in original checkout")
		}
		if task.Kind == "issue" {
			compete(ctx, competitor.runIssue)
		}
		if err := localIssueAgent(t, task); err != nil {
			return err
		}
		if task.Kind == "issue" {
			compete(ctx, competitor.runPR)
		}
		return nil
	}
	if err := r.runIssue(ctx, 1); err != nil {
		t.Fatal(err)
	}
	after := sends
	if err := r.runIssue(ctx, 1); err != nil || sends != after {
		t.Fatal(sends, err)
	}
	if got := checkoutGit(t, r.s.Repo.BareDir, "show", "main:change"); got != "implemented" {
		t.Fatal(got)
	}
	if blob, err := os.ReadFile(dirty); err != nil || string(blob) != "uncommitted" {
		t.Fatal("source worktree changed", err)
	}
	checkoutGit(t, dir, "restore", "tracked.txt")
	verifyIssueMerge(t, r, dir, before)
}

func TestLocalIssueRestart(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir()) // retained worktree after the simulated crash
	r, dir := localIssueFixture(t)
	before := checkoutGit(t, dir, "rev-parse", "HEAD")
	interrupted := errors.New("exit after create")
	r.send = func(ctx context.Context, task localTask) error {
		if task.Kind != "issue" {
			t.Fatalf("unexpected task %+v", task)
		}
		if err := localIssueAgent(t, task); err != nil {
			return err
		}
		return interrupted
	}
	if err := r.runIssue(t.Context(), 1); !errors.Is(err, interrupted) {
		t.Fatal(err)
	}
	// Simulate a restart after lease expiry without sleeping for a full TTL.
	db, err := sql.Open("sqlite", filepath.Join(filepath.Dir(r.s.Repo.BareDir), "forge.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec("UPDATE task_claims SET expires=0 WHERE kind='issue'"); err != nil {
		t.Fatal(err)
	}
	s, err := localforge.Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	restarted := &localRunner{s: s, o: r.o, out: io.Discard, issueAgent: r.issueAgent, send: func(ctx context.Context, task localTask) error {
		if task.Kind == "issue" {
			t.Fatal("repeated implementation")
		}
		return localIssueAgent(t, task)
	}}
	if err = restarted.runIssue(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	verifyIssueMerge(t, restarted, dir, before)
}

func TestLocalIssueAmbiguous(t *testing.T) {
	r, _ := localIssueFixture(t)
	r.send = func(context.Context, localTask) error { t.Fatal("unexpected dispatch"); return nil }
	r.o.Observe = true
	if err := r.runIssue(t.Context(), 1); err == nil || !strings.Contains(err.Error(), "--observe") {
		t.Fatal(err)
	}
	r.o.Observe = false
	for _, branch := range []string{"a", "b"} {
		checkoutGit(t, r.s.Repo.BareDir, "branch", branch, "main")
		if _, err := r.s.Apply(t.Context(), localforge.Request{Kind: "pr", Action: "create", Title: branch, Head: branch, Closes: []int{1}}, ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.runIssue(t.Context(), 1); !errors.Is(err, localforge.ErrAmbiguous) || !strings.Contains(err.Error(), "[1 2]") {
		t.Fatal(err)
	}
}

func TestLiveDeliveryLocalIssue(t *testing.T) {
	if os.Getenv("TMUXAI_LIVE_TMUX") != "1" {
		t.Skip("requires live tmux")
	}
	r, dir := localIssueFixture(t)
	program := localLiveAgent(t)
	before := checkoutGit(t, dir, "rev-parse", "HEAD")
	t.Chdir(dir)
	cmd := newIssueLoopCommand()
	cmd.SetArgs([]string{"1", "--forge", "local", "--agent", program, "--phase-timeout", "45s", "--submit-delay", "10ms", "--poll-interval", "50ms"})
	if err := cmd.ExecuteContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	verifyIssueMerge(t, r, dir, before)
}

func TestLocalIssueAfterClosedPR(t *testing.T) {
	r, _ := localIssueFixture(t)
	r.o.Observe = false
	for i, branch := range []string{"tmux-ai/issue-1", "mentions"} {
		checkoutGit(t, r.s.Repo.BareDir, "branch", branch, "main")
		q := localforge.Request{Kind: "pr", Action: "create", Head: branch, Title: "existing"}
		if i == 0 {
			q.Closes = []int{1}
		} else {
			q.References = []int{1}
		}
		if _, err := r.s.Apply(t.Context(), q, ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.s.Apply(t.Context(), localforge.Request{Kind: "pr", Action: "close", Number: 1}, ""); err != nil {
		t.Fatal(err)
	}
	issue, pr, err := r.localIssueRoute(t.Context(), 1)
	if err != nil || pr.Number != 0 {
		t.Fatal(pr, err)
	}
	task := r.issueTask(issue, "base")
	if task.Operation != "implement/after-1" || !strings.Contains(task.Prompt, "--head tmux-ai/issue-1-after-1 --closes 1 --operation-id issue/1/implement/after-1") {
		t.Fatal(task)
	}
}
