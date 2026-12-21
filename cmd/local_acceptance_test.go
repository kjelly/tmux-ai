package cmd

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/llmore/tmux-ai/internal/localforge"
)

func TestLocalLinkedWorktrees(t *testing.T) {
	ctx := t.Context()
	r, dir := localIssueFixture(t)
	for _, name := range []string{"first", "second"} {
		linked := filepath.Join(t.TempDir(), name)
		checkoutGit(t, dir, "worktree", "add", "--detach", linked, "HEAD")
		repo, err := localforge.Init(ctx, linked, "main")
		if err != nil || repo != r.s.Repo {
			t.Fatal(repo, err)
		}
		s, err := localforge.Open(ctx, linked)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		issue, err := s.Apply(ctx, localforge.Request{Kind: "issue", Action: "comment", Number: 1, Body: name}, name)
		if err != nil || issue.Number != 1 {
			t.Fatal(issue, err)
		}
	}
	issue, err := r.view(ctx, "issue", 1)
	if err != nil || len(issue.Comments) != 2 || issue.Comments[0].Body != "first" || issue.Comments[1].Body != "second" {
		t.Fatal(issue, err)
	}
	other, _ := localIssueFixture(t)
	isolated, err := other.view(ctx, "issue", 1)
	if err != nil || other.s.Repo.ID == r.s.Repo.ID || len(isolated.Comments) != 0 || isolated.Number != 1 {
		t.Fatal(isolated, err)
	}
}

// Exercise the documented cold backup. Only move the disposable fixture
// aside after closing SQLite, and check restored bytes before reopening it.
func TestLocalBackupRestore(t *testing.T) {
	ctx := t.Context()
	r, dir := localIssueFixture(t)
	r.send = func(_ context.Context, task localTask) error { return localIssueAgent(t, task) }
	if err := r.runIssue(ctx, 1); err != nil {
		t.Fatal(err)
	}
	repo := r.s.Repo
	root := filepath.Dir(repo.BareDir)
	state := os.Getenv("XDG_STATE_HOME")
	gate, err := r.o.reviewGate("", 1)
	if err != nil {
		t.Fatal(err)
	}
	refs := func() string { return checkoutGit(t, repo.BareDir, "show-ref", "--head") }
	before := refs()
	records := func() []localforge.Record {
		var rows []localforge.Record
		for _, kind := range []string{"issue", "pr"} {
			result, err := r.s.List(ctx, kind, "all")
			if err != nil {
				t.Fatal(err)
			}
			rows = append(rows, result...)
		}
		return rows
	}
	want := records()
	if err := r.s.Close(); err != nil {
		t.Fatal(err)
	}
	read := func(path string) []byte {
		b, err := os.ReadFile(path)
		if err != nil || len(b) == 0 {
			t.Fatal(path, err)
		}
		return b
	}
	db := filepath.Join(root, "forge.db")
	dbBytes, ledger := read(db), read(gate.reviewRoundsPath())
	archive := filepath.Join(t.TempDir(), "backup.tar")
	tar := func(args ...string) {
		if out, err := exec.CommandContext(ctx, "tar", args...).CombinedOutput(); err != nil {
			t.Fatalf("tar: %v %s", err, out)
		}
	}
	tar("-cf", archive, "-C", filepath.Dir(root), filepath.Base(root), "-C", state, "tmux-ai/draft-ready")
	for _, path := range []string{root, filepath.Join(state, "tmux-ai", "draft-ready")} {
		if err := os.Rename(path, path+".original"); err != nil {
			t.Fatal(err)
		}
	}
	tar("-xf", archive, "-C", filepath.Dir(root), filepath.Base(root))
	tar("-xf", archive, "-C", state, "tmux-ai/draft-ready")
	if !bytes.Equal(dbBytes, read(db)) || !bytes.Equal(ledger, read(gate.reviewRoundsPath())) || refs() != before {
		t.Fatal("restored SQLite, ledger or refs differ")
	}
	checkoutGit(t, repo.BareDir, "fsck", "--full")
	s, err := localforge.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r.s = s
	if s.Repo != repo || !reflect.DeepEqual(records(), want) {
		t.Fatal("restored repository or records differ")
	}
	r.send = func(context.Context, localTask) error { t.Fatal("redispatched after restore"); return nil }
	if err := r.runIssue(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if err := r.runPR(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if refs() != before || !reflect.DeepEqual(records(), want) {
		t.Fatal("replaying completed items changed restored state")
	}
	t.Logf("restored %s, %d records, identical database and ledger, refs:\n%s", repo.ID, len(want), before)
}
