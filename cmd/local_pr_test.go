package cmd

import (
	"context"
	"database/sql"
	"encoding/json"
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

func testLocalPR(t *testing.T) (*localRunner, localforge.Revision, string) {
	s, rev, dir, _ := evidenceFixture(t)
	o := prLoopOptions{Forge: "local", ForgeRepoID: s.Repo.ID, MaxActions: 10, MaxReviewRounds: 3, PhaseTimeout: 10 * time.Second, PollInterval: time.Millisecond, GenericPrompts: true, Reviewer: reviewAgent{Program: "reviewer"}, DraftAgent: "author", ReadyAgent: "merger"}
	return &localRunner{s: s, o: o, out: io.Discard}, rev, dir
}

func localTestEffect(t *testing.T, task localTask, verdict string) error {
	t.Helper()
	ctx := t.Context()
	s, err := localforge.Open(ctx, task.Dir)
	if err != nil {
		return err
	}
	defer s.Close()
	stage, _, _ := strings.Cut(task.Operation, "/")
	switch stage {
	case "review":
		return os.WriteFile(task.Receipt, []byte(fmt.Sprintf(`{"outcome":%q,"reason":"test finding","checks":["unit"]}`, verdict)), 0600)
	case "fix":
		checkoutGit(t, task.Dir, "-c", "user.name=Test", "-c", "user.email=t@example.org", "commit", "--allow-empty", "-m", "fix")
		_, err = s.PublishHead(ctx, task.Dir, "", task.Number, task.OID)
	case "ready":
		_, err = s.Apply(ctx, localforge.Request{Kind: "pr", Action: "ready", Number: task.Number}, "")
	case "merge":
		_, err = s.Merge(ctx, task.Number, localMergeGate(s))
	default:
		t.Fatal(stage)
	}
	return err
}

func TestLocalPRFlow(t *testing.T) {
	for _, state := range []string{"draft", "ready"} {
		t.Run(state, func(t *testing.T) {
			r, rev, dir := testLocalPR(t)
			ctx := t.Context()
			if state == "ready" {
				if _, err := r.s.Apply(ctx, localforge.Request{Kind: "pr", Action: "ready", Number: 1}, ""); err != nil {
					t.Fatal(err)
				}
			}
			seen := map[string]bool{}
			r.send = func(ctx context.Context, task localTask) error {
				if seen[task.Dir] || !strings.Contains(task.Prompt, rev.RepoID) || !strings.Contains(task.Prompt, task.OID) || !strings.Contains(task.Prompt, "--forge local") || strings.Contains(task.Prompt, "gh ") {
					t.Fatal(task)
				}
				seen[task.Dir] = true
				if strings.HasPrefix(task.Operation, "review/") && task.Program != "reviewer" {
					t.Fatal(task)
				}
				if len(seen) == 1 {
					return localTestEffect(t, task, "needs_fix")
				}
				return localTestEffect(t, task, "passed")
			}
			if err := r.runPR(ctx, 1); err != nil {
				t.Fatal(err)
			}
			verifyLocalPR(t, r.s, rev)
			r.send = func(context.Context, localTask) error { t.Fatal("redispatched"); return nil }
			if err := r.runPR(ctx, 1); err != nil {
				t.Fatal(err)
			}
			if checkoutGit(t, dir, "rev-parse", "HEAD") != rev.Head {
				t.Fatal("changed caller")
			}
		})
	}
}

func verifyLocalPR(t *testing.T, s *localforge.Store, rev localforge.Revision) {
	t.Helper()
	pr, err := s.Apply(t.Context(), localforge.Request{Kind: "pr", Action: "view", Number: 1}, "")
	if err != nil || pr.State != "merged" || pr.HeadOID == rev.Head || pr.MergeOID != checkoutGit(t, s.Repo.BareDir, "rev-parse", "refs/heads/main") {
		t.Fatal(pr, err)
	}
	gate, err := (prLoopOptions{Forge: "local", ForgeRepoID: s.Repo.ID}).reviewGate("", 1)
	if err != nil {
		t.Fatal(err)
	}
	rounds, err := gate.reviewRounds()
	if err != nil || len(rounds) != 2 || rounds[0].Outcome != reviewNeedsFix || rounds[0].Head != rev.Head || rounds[1].Outcome != reviewPassed || rounds[1].Head != pr.HeadOID || rounds[1].Base != rev.Base {
		t.Fatal(rounds, err)
	}
	t.Logf("head=%s base=%s merged=%s", pr.HeadOID, pr.BaseOID, pr.MergeOID)
}

func TestLocalPRChangedBaseAndChecks(t *testing.T) {
	r, rev, dir := testLocalPR(t)
	pass := filepath.Join(t.TempDir(), "pass")
	specs := []localforge.CheckSpec{{Name: "unit", Argv: []string{"/bin/test", "-f", pass}, Required: true, Timeout: time.Second}}
	data, _ := json.Marshal(specs)
	if err := os.WriteFile(filepath.Join(filepath.Dir(r.s.Repo.BareDir), "checks.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	calls := 0
	r.send = func(ctx context.Context, task localTask) error {
		calls++
		if calls == 1 {
			checkoutGit(t, dir, "checkout", "--detach", rev.Base)
			checkoutGit(t, dir, "-c", "user.name=Test", "-c", "user.email=t@example.org", "commit", "--allow-empty", "-m", "advance")
			checkoutGit(t, r.s.Repo.BareDir, "fetch", dir, "HEAD:refs/heads/main")
		} else if task.Base == rev.Base {
			t.Fatal("reused stale base")
		}
		if calls <= 2 && !strings.HasPrefix(task.Operation, "review/") {
			t.Fatal(task)
		}
		return localTestEffect(t, task, "passed")
	}
	if err := r.runPR(t.Context(), 1); err == nil || !strings.Contains(err.Error(), "required check") || calls != 2 {
		t.Fatal(err, calls)
	}
	if err := os.WriteFile(pass, nil, 0600); err != nil {
		t.Fatal(err)
	}
	r.o.GenericPrompts = false
	r.o.DraftCommand = "/ready {pr}"
	r.o.ReadyCommand = "/merge {pr}"
	r.send = func(ctx context.Context, task localTask) error {
		if task.Prompt != "/ready 1" && task.Prompt != "/merge 1" {
			t.Fatal(task)
		}
		return localTestEffect(t, task, "passed")
	}
	if err := r.runPR(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
}

func TestLocalPRKeepsFixClaimAfterBaseAdvance(t *testing.T) {
	r, rev, dir := testLocalPR(t)
	r.o.PhaseTimeout = 500 * time.Millisecond
	fixDir := ""
	var unexpected []string
	r.send = func(ctx context.Context, task localTask) error {
		stage, _, _ := strings.Cut(task.Operation, "/")
		switch {
		case stage == "review" && task.OID == rev.Head && task.Base == rev.Base:
			return localTestEffect(t, task, "needs_fix")
		case stage == "fix" && task.OID == rev.Head && fixDir == "":
			checkoutGit(t, dir, "checkout", "--detach", rev.Base)
			checkoutGit(t, dir, "-c", "user.name=Test", "-c", "user.email=t@example.org", "commit", "--allow-empty", "-m", "advance base")
			checkoutGit(t, r.s.Repo.BareDir, "fetch", dir, "HEAD:refs/heads/main")
			fixDir = task.Dir
			return nil
		default:
			unexpected = append(unexpected, task.Operation)
			return errors.New("dispatch while the fix claim was active")
		}
	}
	// The phase ends while the fix agent is still working, so await must keep
	// the claim instead of starting a review of the unchanged head.
	err := r.runPR(t.Context(), 1)
	newBase := checkoutGit(t, r.s.Repo.BareDir, "rev-parse", "refs/heads/main")
	if len(unexpected) != 0 || !errors.Is(err, context.DeadlineExceeded) || fixDir == "" {
		t.Fatalf("dispatched %v before publication: %v", unexpected, err)
	}
	db, err := sql.Open("sqlite", filepath.Join(filepath.Dir(r.s.Repo.BareDir), "forge.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var done int
	if err = db.QueryRow("SELECT done FROM task_claims WHERE kind='pr' AND number=1").Scan(&done); err != nil || done != 0 {
		t.Fatalf("fix claim done=%d: %v", done, err)
	}

	// Publish the delayed fix and reconcile the expired claim. The next review
	// must use the published head and the base that advanced meanwhile.
	checkoutGit(t, fixDir, "-c", "user.name=Test", "-c", "user.email=t@example.org", "commit", "--allow-empty", "-m", "fix")
	head, err := r.s.PublishHead(t.Context(), fixDir, "", 1, rev.Head)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("UPDATE task_claims SET expires=0"); err != nil {
		t.Fatal(err)
	}
	reviewed := ""
	r.send = func(ctx context.Context, task localTask) error {
		if strings.HasPrefix(task.Operation, "review/") {
			if task.OID != head || task.Base != newBase {
				t.Fatalf("reviewed %s/%s, want %s/%s", task.OID, task.Base, head, newBase)
			}
			reviewed = task.Operation
		}
		return localTestEffect(t, task, "passed")
	}
	if err = r.runPR(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	if reviewed == "" {
		t.Fatal("published fix was not reviewed")
	}
	pr, err := r.s.Apply(t.Context(), localforge.Request{Kind: "pr", Action: "view", Number: 1}, "")
	if err != nil || pr.State != "merged" || pr.HeadOID != head || pr.MergeOID == "" {
		t.Fatal(pr, err)
	}
	gate, err := (prLoopOptions{Forge: "local", ForgeRepoID: r.s.Repo.ID}).reviewGate("", 1)
	if err != nil {
		t.Fatal(err)
	}
	rounds, err := gate.reviewRounds()
	if err != nil || len(rounds) != 2 || rounds[0].Outcome != reviewNeedsFix || rounds[0].Head != rev.Head || rounds[0].Base != rev.Base || rounds[1].Outcome != reviewPassed || rounds[1].Head != head || rounds[1].Base != newBase {
		t.Fatal(rounds, err)
	}
}

func TestLocalPRReceiptRecovery(t *testing.T) {
	r, _, _ := testLocalPR(t)
	stop := errors.New("interrupted")
	r.send = func(ctx context.Context, task localTask) error {
		if err := localTestEffect(t, task, "passed"); err != nil {
			return err
		}
		return stop
	}
	if err := r.runPR(t.Context(), 1); !errors.Is(err, stop) {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(filepath.Dir(r.s.Repo.BareDir), "forge.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec("UPDATE task_claims SET expires=0"); err != nil {
		t.Fatal(err)
	}
	r.send = func(ctx context.Context, task localTask) error {
		if strings.HasPrefix(task.Operation, "review/") {
			t.Fatal("duplicate review")
		}
		return localTestEffect(t, task, "passed")
	}
	if err = r.runPR(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
}
