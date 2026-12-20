package localforge

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := git(t.Context(), dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func source(t *testing.T) string {
	t.Helper()
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	dir := filepath.Join(t.TempDir(), "repo #1 ? test")
	runGit(t, filepath.Dir(dir), "init", "-b", "main", dir)
	runGit(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.org", "commit", "--allow-empty", "-m", "initial")
	return dir
}

func mustInit(t *testing.T, dir string) Repository {
	t.Helper()
	r, err := Init(t.Context(), dir, "main")
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestInitSharedAndIsolated(t *testing.T) {
	dir := source(t)
	oid := runGit(t, dir, "rev-parse", "HEAD")
	linked := filepath.Join(t.TempDir(), "linked worktree")
	runGit(t, dir, "worktree", "add", "--detach", linked, "HEAD")
	first := mustInit(t, linked)
	if first.ID == "" || !filepath.IsAbs(first.BareDir) || runGit(t, first.BareDir, "rev-parse", "--is-bare-repository") != "true" || runGit(t, first.BareDir, "rev-parse", "HEAD") != oid {
		t.Fatalf("unexpected forge: %+v", first)
	}
	if runGit(t, dir, "remote") != "" || runGit(t, first.BareDir, "remote") != "" {
		t.Fatal("unexpected remote")
	}
	root := filepath.Dir(first.BareDir)
	db, err := openDB(t.Context(), root, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE marker(value TEXT); INSERT INTO marker VALUES ('kept')"); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.org", "commit", "--allow-empty", "-m", "new head")
	runGit(t, first.BareDir, "branch", "keep", oid)
	if again := mustInit(t, dir); again != first {
		t.Fatalf("changed repo: %+v", again)
	}
	for _, ref := range []string{"main", "keep"} {
		if runGit(t, first.BareDir, "rev-parse", ref) != oid {
			t.Fatalf("changed ref %s", ref)
		}
	}
	var marker string
	if err := db.QueryRow("SELECT value FROM marker").Scan(&marker); err != nil || marker != "kept" {
		t.Fatalf("lost marker: %q %v", marker, err)
	}
	if other := mustInit(t, source(t)); other.ID == first.ID || other.BareDir == first.BareDir {
		t.Fatal("shared across repositories")
	}
}

func TestInitRetryAndSourceIntegrity(t *testing.T) {
	dir := source(t)
	runGit(t, dir, "remote", "add", "origin", "https://example.invalid/never")
	runGit(t, dir, "config", "branch.main.remote", "origin")
	runGit(t, dir, "config", "branch.main.merge", "refs/heads/main")
	runGit(t, dir, "config", "tmux-ai.forge", "github")
	if err := os.WriteFile(filepath.Join(dir, "dirty"), []byte("uncommitted"), 0600); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", "dirty")
	before := runGit(t, dir, "config", "--local", "--list")
	status := runGit(t, dir, "status", "--porcelain=v1", "--branch")
	if _, err := Init(t.Context(), dir, "missing"); err == nil || !strings.Contains(err.Error(), "--base") {
		t.Fatalf("missing base: %v", err)
	}
	// Fail after bare creation but before any objects can be fetched.
	t.Setenv("GIT_ALLOW_PROTOCOL", "none")
	if _, err := Init(t.Context(), dir, "main"); err == nil || !strings.Contains(err.Error(), "fetch") {
		t.Fatalf("expected fetch failure, got %v", err)
	}
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	// A hard kill can also leave an unrenamed staging directory.
	if err := os.Mkdir(filepath.Join(dir, ".git", "tmux-ai-forge-init-abandoned"), 0700); err != nil {
		t.Fatal(err)
	}
	r := mustInit(t, dir)
	if _, err := Init(t.Context(), dir, "other"); err == nil {
		t.Fatal("silently changed base")
	}
	if runGit(t, r.BareDir, "ls-tree", "HEAD") != "" || runGit(t, dir, "config", "--local", "--list") != before || runGit(t, dir, "status", "--porcelain=v1", "--branch") != status {
		t.Fatal("changed source state or copied staged data")
	}
}

func TestMigrationsAndConnectionSettings(t *testing.T) {
	dir := t.TempDir()
	ctx := t.Context()
	db, err := openDB(ctx, dir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for range 2 {
		c, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		for k, want := range map[string]int{"foreign_keys": 1, "busy_timeout": 3000, "user_version": len(migrations)} {
			var got int
			if err := c.QueryRowContext(ctx, "PRAGMA "+k).Scan(&got); err != nil || got != want {
				t.Fatalf("%s=%d, want %d: %v", k, got, want, err)
			}
		}
	}
	if _, err := db.Exec("PRAGMA user_version=99999"); err != nil {
		t.Fatal(err)
	}
	if err := migrate(ctx, db); err == nil {
		t.Fatal("downgraded a newer schema")
	}
}

func TestConcurrentInit(t *testing.T) {
	dir := source(t)
	var wg sync.WaitGroup
	var results [3]Repository
	for i := range results {
		wg.Go(func() {
			repo, err := Init(t.Context(), dir, "main")
			if err != nil {
				t.Error(err)
				return
			}
			results[i] = repo
		})
	}
	wg.Wait()
	if results[0] != results[1] || results[0] != results[2] {
		t.Fatalf("inconsistent results: %+v", results)
	}
}

func TestInitRejectsBrokenBareStore(t *testing.T) {
	dir := source(t)
	r := mustInit(t, dir)
	if err := os.Remove(filepath.Join(r.BareDir, "HEAD")); err != nil {
		t.Fatal(err)
	}
	if _, err := Init(t.Context(), dir, "main"); err == nil {
		t.Fatal("accepted broken bare repo")
	}
}
