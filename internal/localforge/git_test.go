package localforge

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func commitRevision(t *testing.T, dir, content string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "file"), []byte(content+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", "file")
	runGit(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.org", "commit", "-m", content)
	return runGit(t, dir, "rev-parse", "HEAD")
}

func checkoutRevision(t *testing.T, r Repository, branch, oid string) *Workspace {
	t.Helper()
	w, err := r.Checkout(t.Context(), branch, oid)
	if err != nil {
		t.Fatal(err)
	}
	if got := runGit(t, w.Path(), "rev-parse", "HEAD"); got != oid {
		t.Fatalf("checkout %s; want %s", got, oid)
	}
	t.Cleanup(func() { os.RemoveAll(w.Path()) })
	return w
}

func TestPublishAndReview(t *testing.T) {
	ctx := t.Context()
	dir := source(t)
	runGit(t, dir, "remote", "add", "origin", "https://example.invalid/never")
	r := mustInit(t, dir)
	base := runGit(t, dir, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(dir, "dirty"), []byte("untouched"), 0600); err != nil {
		t.Fatal(err)
	}
	before := runGit(t, dir, "status", "--porcelain", "--branch")
	config := runGit(t, dir, "config", "--local", "--list")
	first := filepath.Join(t.TempDir(), "user worktree")
	runGit(t, dir, "worktree", "add", "--detach", first, base)
	v1 := commitRevision(t, first, "one")
	const branch = "tmux-ai/issue-9"
	if err := r.Publish(ctx, first, branch, "", v1); err != nil {
		t.Fatal(err)
	}
	second := checkoutRevision(t, r, branch, v1)
	v2 := commitRevision(t, second.Path(), "two")
	if err := r.Publish(ctx, second.Path(), branch, v1, v2); err != nil {
		t.Fatal(err)
	}
	if err := r.Publish(ctx, first, branch, v1, v1); err == nil {
		t.Fatal("stale publish succeeded")
	}
	if err := r.Publish(ctx, first, branch, v2, v1); err == nil {
		t.Fatal("rewind succeeded")
	}
	if err := r.Publish(ctx, first, branch, "", v1); err == nil {
		t.Fatal("duplicate create succeeded")
	}
	if err := r.Publish(ctx, first, "main", base, v1); err == nil {
		t.Fatal("published to base")
	}
	if err := r.Publish(ctx, first, "other", "", v2); err == nil {
		t.Fatal("wrong source HEAD")
	}
	if _, err := r.Checkout(ctx, branch, v1); err == nil {
		t.Fatal("checked out stale revision")
	}
	if got, err := r.BranchOID(ctx, branch); err != nil || got != v2 {
		t.Fatalf("wrong tip %s: %v", got, err)
	}
	if got, err := r.Diff(ctx, v1, v2); err != nil || !strings.HasSuffix(got, "-one\n+two\n") {
		t.Fatalf("diff %q: %v", got, err)
	}
	if _, err := r.Diff(ctx, "HEAD", v2); err == nil {
		t.Fatal("mutable revision accepted")
	}
	if _, err := r.BranchOID(ctx, "../main"); err == nil {
		t.Fatal("invalid branch accepted")
	}
	foreign := source(t)
	if err := r.Publish(ctx, foreign, "foreign", "", runGit(t, foreign, "rev-parse", "HEAD")); err == nil {
		t.Fatal("published a foreign checkout")
	}
	if err := second.Remove(ctx); err != nil {
		t.Fatal(err)
	}
	if runGit(t, first, "rev-parse", "HEAD") != v1 || runGit(t, dir, "rev-parse", "HEAD") != base || runGit(t, dir, "status", "--porcelain", "--branch") != before || runGit(t, dir, "config", "--local", "--list") != config {
		t.Fatal("changed user repository")
	}
}

func TestConcurrentPublish(t *testing.T) {
	ctx := t.Context()
	dir := source(t)
	r := mustInit(t, dir)
	base := runGit(t, dir, "rev-parse", "HEAD")
	left, right := checkoutRevision(t, r, "main", base), checkoutRevision(t, r, "main", base)
	for _, w := range []*Workspace{left, right} {
		commitRevision(t, w.Path(), w.Path())
	}
	for _, old := range []string{"", base} {
		branch := "new"
		if old != "" {
			branch = "existing"
			runGit(t, r.BareDir, "branch", branch, base)
		}
		var wg sync.WaitGroup
		results := make(chan error, 2)
		for _, w := range []*Workspace{left, right} {
			oid := runGit(t, w.Path(), "rev-parse", "HEAD")
			wg.Go(func() { results <- r.Publish(ctx, w.Path(), branch, old, oid) })
		}
		wg.Wait()
		if (<-results == nil) == (<-results == nil) {
			t.Fatalf("want one winner for %s", branch)
		}
	}
}

func TestFastForward(t *testing.T) {
	for _, mode := range []string{"clean", "dirty", "diverged", "stale", "wrong branch", "different repo"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			dir := source(t)
			r := mustInit(t, dir)
			base := runGit(t, dir, "rev-parse", "HEAD")
			w := checkoutRevision(t, r, "main", base)
			next := commitRevision(t, w.Path(), "new")
			runGit(t, r.BareDir, "update-ref", "refs/heads/main", next, base)
			want := next
			switch mode {
			case "dirty":
				if err := os.WriteFile(filepath.Join(dir, "extra"), []byte("keep"), 0600); err != nil {
					t.Fatal(err)
				}
			case "diverged":
				commitRevision(t, dir, "mine")
			case "stale":
				want = base
			case "wrong branch":
				runGit(t, dir, "switch", "-c", "not-main")
			case "different repo":
				dir = source(t)
			}
			before := runGit(t, dir, "rev-parse", "HEAD")
			status := runGit(t, dir, "status", "--porcelain", "--branch")
			err := r.FastForward(ctx, dir, want)
			if mode == "clean" {
				if err != nil || runGit(t, dir, "rev-parse", "HEAD") != next || runGit(t, dir, "status", "--porcelain") != "" {
					t.Fatalf("not fast-forwarded: %v", err)
				}
			} else if err == nil || runGit(t, dir, "rev-parse", "HEAD") != before || runGit(t, dir, "status", "--porcelain", "--branch") != status {
				t.Fatalf("expected rejection without edits: %v", err)
			}
			if err := w.Remove(ctx); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCheckoutRetainsWork(t *testing.T) {
	ctx := t.Context()
	dir := source(t)
	r := mustInit(t, dir)
	w := checkoutRevision(t, r, "main", runGit(t, dir, "rev-parse", "HEAD"))
	if err := os.WriteFile(filepath.Join(w.Path(), "extra"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := w.Remove(ctx); err == nil {
		t.Fatal("removed dirty checkout")
	}
	if err := os.Remove(filepath.Join(w.Path(), "extra")); err != nil {
		t.Fatal(err)
	}
	moved := w.Path() + "-moved"
	if err := os.Rename(w.Path(), moved); err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(moved)
	if err := os.Mkdir(w.Path(), 0700); err != nil {
		t.Fatal(err)
	}
	if err := w.Remove(ctx); err == nil || !strings.Contains(err.Error(), "replaced") {
		t.Fatalf("replacement directory not protected: %v", err)
	}
}

func TestCheckoutRetainsIgnoredWork(t *testing.T) {
	ctx := t.Context()
	dir := source(t)
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(".env\n"), 0600); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", ".gitignore")
	runGit(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.org", "commit", "-m", "ignore secrets")
	r := mustInit(t, dir)
	w := checkoutRevision(t, r, "main", runGit(t, dir, "rev-parse", "HEAD"))
	secret := filepath.Join(w.Path(), ".env")
	if err := os.WriteFile(secret, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := w.Remove(ctx); err == nil || !strings.Contains(err.Error(), "ignored") {
		t.Fatalf("removed ignored work: %v", err)
	}
	if got, err := os.ReadFile(secret); err != nil || string(got) != "keep" {
		t.Fatalf("ignored file lost: %q, %v", got, err)
	}
	if err := os.Remove(secret); err != nil {
		t.Fatal(err)
	}
	if err := w.Remove(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestPublishRejectsBrokenBareStore(t *testing.T) {
	dir := source(t)
	r := mustInit(t, dir)
	base := runGit(t, dir, "rev-parse", "HEAD")
	if err := os.Remove(filepath.Join(r.BareDir, "HEAD")); err != nil {
		t.Fatal(err)
	}
	if err := r.Publish(t.Context(), dir, "topic", "", base); err == nil {
		t.Fatal("published into broken repo")
	}
	if got := runGit(t, dir, "branch", "--list", "topic"); got != "" {
		t.Fatal("modified parent repo")
	}
}
