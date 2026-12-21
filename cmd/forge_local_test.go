package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/llmore/tmux-ai/internal/localforge"
	"github.com/spf13/cobra"
)

func TestLocalPreviewAndPublication(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("GIT_AUTHOR_NAME", "Test")
	t.Setenv("GIT_AUTHOR_EMAIL", "test@example.org")
	t.Setenv("GIT_COMMITTER_NAME", "Test")
	t.Setenv("GIT_COMMITTER_EMAIL", "test@example.org")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	bin := t.TempDir()
	marker := filepath.Join(bin, "called")
	t.Setenv("MARKER", marker)
	for _, name := range []string{"gh", "tmux"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\necho invoked >> \"$MARKER\"\nexit 1\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, "git", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s %v", args, out, err)
		}
		return strings.TrimSpace(string(out))
	}
	call := func(wantErr string, args ...string) string {
		t.Helper()
		var cmd *cobra.Command
		switch args[0] {
		case "issue-loop", "pr-loop":
			cmd = newLoopCommand(args[0] == "issue-loop")
		default:
			cmd = recordCommand(args[0])
		}
		cmd.SetArgs(args[1:])
		cmd.SetIn(strings.NewReader("1\n"))
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		err := cmd.ExecuteContext(ctx)
		if wantErr == "" && err != nil || wantErr != "" && (err == nil || !strings.Contains(err.Error(), wantErr)) {
			t.Fatalf("%v: want error %q, got %v, output %s", args, wantErr, err, out.String())
		}
		return strings.TrimSpace(out.String())
	}
	git("init", "-b", "main")
	git("commit", "--allow-empty", "-m", "start", "--author", "Example <test@example.org>", "--no-gpg-sign")
	call("forge init", "issue-loop", "1", "--dry-run", "--forge", "local")
	repo, err := localforge.Init(ctx, dir, "main")
	if err != nil {
		t.Fatal(err)
	}
	git("config", "--local", "tmux-ai.forge", "local")
	call("", "issue", "create", "--title", "example")
	if !strings.Contains(call("", "issue-loop", "1", "--dry-run"), "implement") {
		t.Fatal("no implementation plan")
	}
	call("", "pr", "publish", "--head", "topic")
	call("", "pr", "create", "--head", "topic", "--title", "demo", "--closes", "1", "--draft")
	old := git("rev-parse", "HEAD")
	checkout := call("", "pr", "checkout", "1")
	t.Chdir(checkout)
	if err := os.WriteFile("fix", []byte("updated\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git("add", "fix")
	git("commit", "-m", "fix")
	head := git("rev-parse", "HEAD")
	if got := call("", "pr", "publish", "1", "--expected-head", old); got != head {
		t.Fatal(got)
	}
	call("operation_conflict", "pr", "publish", "1", "--expected-head", old)
	t.Chdir(dir)
	for _, action := range []string{"view", "diff", "checkout"} {
		var r struct{ HeadOID, Path, Diff string }
		if err := json.Unmarshal([]byte(call("", "pr", action, "1", "--json")), &r); err != nil || r.HeadOID != head {
			t.Fatalf("%s %+v %v", action, r, err)
		}
		if action == "diff" && !strings.Contains(r.Diff, "+updated") {
			t.Fatal(r.Diff)
		}
		if action == "checkout" {
			if git("-C", r.Path, "rev-parse", "HEAD") != head {
				t.Fatal("incorrect checkout")
			}
			git("--git-dir", repo.BareDir, "worktree", "remove", r.Path)
		}
	}
	git("--git-dir", repo.BareDir, "worktree", "remove", checkout)
	snapshot := func() string {
		db, err := os.ReadFile(filepath.Join(filepath.Dir(repo.BareDir), "forge.db"))
		if err != nil {
			t.Fatal(err)
		}
		return string(db) + git("show-ref") + git("worktree", "list", "--porcelain") + git("--git-dir", repo.BareDir, "show-ref") + git("--git-dir", repo.BareDir, "worktree", "list", "--porcelain")
	}
	before := snapshot()
	s, err := localforge.OpenPreview(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, kind := range []string{"Issue", "PR"} {
		loop := strings.ToLower(kind) + "-loop"
		for _, input := range []string{"1", "-"} {
			out := call("", loop, input, "--dry-run")
			if !strings.Contains(out, head) || !strings.Contains(out, "[local "+repo.ID) || !strings.Contains(out, "review Draft") {
				t.Fatal(out)
			}
		}
		ids, err := selectForgeNumbers(ctx, localPreview{s}, kind, "", "", os.Stderr, func(_ string, rows []string) ([]string, error) { return rows, nil })
		if err != nil || len(ids) != 1 || ids[0] != 1 {
			t.Fatalf("menu: %v %v", ids, err)
		}
		o := prLoopOptions{DryRun: true, Forge: "local", ForgeRepoID: repo.ID}
		var out bytes.Buffer
		if err := executeLoop(ctx, &out, o, ids, kind == "Issue", ""); err != nil || !strings.Contains(out.String(), head) {
			t.Fatalf("resume: %v %s", err, out.String())
		}
		job := loopJob{ID: "preview", State: jobDone, Spec: loopJobSpec{Kind: loop, Numbers: ids, Options: o}}
		tasks := projectJobTasks(ctx, nil, job, loopProgress{Item: 1, PR: 1, Phase: "preview complete"}, nil)
		if len(tasks) != 1 || tasks[0].Repo != "local:"+repo.ID || tasks[0].PRURL != "" {
			t.Fatalf("local task projection: %+v", tasks)
		}
		o.ForgeRepoID = "other"
		if err := executeLoop(ctx, &out, o, ids, kind == "Issue", ""); err == nil {
			t.Fatal("wrong repo accepted")
		}
		call("not_found", loop, "99", "--dry-run")
		call("invalid forge", loop, "1", "--forge", "typo", "--dry-run")
		call("GitHub-only", loop, "1", "--dry-run", "--repo", "x/y")
		call("GitHub-only", loop, "1", "--dry-run", "--wait-draft-ci")
		call("dispatch", loop, "1")
	}
	if before != snapshot() {
		t.Fatal("preview changed refs, metadata or worktrees")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("gh or tmux called")
	}
	for _, tc := range []struct{ config, flag, want string }{{"local", "github", "github"}, {"github", "local", "local"}, {"local", "", "local"}, {"", "", "github"}} {
		if tc.config == "" {
			git("config", "--unset", "tmux-ai.forge")
		} else {
			git("config", "tmux-ai.forge", tc.config)
		}
		cmd := newPRLoopCommand()
		cmd.SetContext(ctx)
		if tc.flag != "" {
			if err := cmd.Flags().Set("forge", tc.flag); err != nil {
				t.Fatal(err)
			}
		}
		if got, err := resolveBackend(cmd); err != nil || got != tc.want {
			t.Fatalf("%+v: %s %v", tc, got, err)
		}
	}
}
