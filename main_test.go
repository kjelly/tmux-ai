package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCLIExitStatus(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	dir := t.TempDir()
	binary := filepath.Join(dir, "tmux-ai.exe")
	build := exec.CommandContext(ctx, "go", "build", "-p", "2", "-o", binary, ".")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build tmux-ai: %v\n%s", err, output)
	}

	t.Run("local forge init", func(t *testing.T) {
		repo := t.TempDir()
		t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
		t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
		t.Setenv("GIT_ALLOW_PROTOCOL", "file")
		for _, args := range [][]string{{"init", "-b", "dev"}, {"-c", "user.name=Test", "-c", "user.email=test@example.org", "commit", "--allow-empty", "-m", "first"}} {
			git := exec.CommandContext(ctx, "git", args...)
			git.Dir = repo
			if out, err := git.CombinedOutput(); err != nil {
				t.Fatalf("%s: %v", out, err)
			}
		}
		var first string
		for range 2 {
			cmd := exec.CommandContext(ctx, binary, "--config", filepath.Join(dir, "missing.yaml"), "forge", "init", "--base", "dev")
			cmd.Dir = repo
			out, err := cmd.CombinedOutput()
			if err != nil || !bytes.HasPrefix(out, []byte("Local forge ")) || !bytes.Contains(out, []byte("Base: dev")) || (first != "" && first != string(out)) {
				t.Fatalf("forge init: %s (%v)", out, err)
			}
			first = string(out)
		}
		// Every call starts a new process, so retries must survive a restart.
		invoke := func(wantErr string, args ...string) string {
			t.Helper()
			cmd := exec.CommandContext(ctx, binary, append([]string{"--config", filepath.Join(dir, "missing.yaml")}, args...)...)
			cmd.Dir = repo
			out, err := cmd.CombinedOutput()
			if wantErr != "" {
				if err == nil || !bytes.Contains(out, []byte(wantErr)) {
					t.Fatalf("%v: %s %v", args, out, err)
				}
			} else if err != nil || !json.Valid(out) {
				t.Fatalf("%v: %s %v", args, out, err)
			}
			return string(out)
		}
		invoke("invalid_input", "issue", "list")
		issue := []string{"issue", "create", "--forge", "local", "--json", "--title", "test", "--operation-id", "create"}
		if invoke("", issue...) != invoke("", issue...) {
			t.Fatal("duplicate issue")
		}
		git := exec.CommandContext(ctx, "git", "--git-dir=.git/tmux-ai-forge/repo.git", "branch", "feature", "dev")
		git.Dir = repo
		if out, err := git.CombinedOutput(); err != nil {
			t.Fatalf("%s %v", out, err)
		}
		pr := []string{"pr", "create", "--forge", "local", "--json", "--head", "feature", "--title", "PR", "--draft", "--closes", "1", "--operation-id", "draft"}
		if invoke("", pr...) != invoke("", pr...) {
			t.Fatal("duplicate PR")
		}
		for _, kind := range []string{"issue", "pr"} {
			comment := []string{kind, "comment", "1", "--forge", "local", "--json", "--body", "test comment", "--operation-id", kind + "-comment"}
			invoke("", comment...)
			invoke("", comment...)
			if view := invoke("", kind, "view", "1", "--forge", "local", "--json"); strings.Count(view, "test comment") != 1 || !strings.Contains(view, `"relation":"closes"`) {
				t.Fatal(view)
			}
			invoke("not_found", kind, "view", "99", "--forge", "local")
		}
		invoke("invalid_transition", "pr", "draft", "1", "--forge", "local")
		invoke("invalid_ref", "pr", "create", "--forge", "local", "--title", "bad", "--head", "missing")
		invoke("operation_conflict", "issue", "create", "--forge", "local", "--title", "different", "--operation-id", "create")
		invoke("", "pr", "ready", "1", "--forge", "local", "--json")
		if r := invoke("", "issue", "resolve-pr", "1", "--forge", "local", "--json"); !strings.Contains(r, `"state":"ready"`) {
			t.Fatal(r)
		}
		invoke("", "pr", "draft", "1", "--forge", "local", "--json")
		for _, kind := range []string{"pr", "issue"} {
			invoke("", kind, "close", "1", "--forge", "local", "--json")
			if got := invoke("", kind, "list", "--forge", "local", "--json"); strings.TrimSpace(got) != "[]" {
				t.Fatal(got)
			}
			if got := invoke("", kind, "list", "--state", "all", "--forge", "local", "--json"); strings.Count(got, `"state":"closed"`) != 1 {
				t.Fatal(got)
			}
		}

	})

	t.Run("failed command", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		command := exec.CommandContext(ctx, binary, "--config", filepath.Join(dir, "missing.yaml"), "pr-loop", "0")
		command.Stdout = &stdout
		command.Stderr = &stderr
		err := command.Run()
		if got := command.ProcessState.ExitCode(); got != 1 {
			t.Errorf("exit code = %d, want 1 (error: %v)", got, err)
		}
		const want = "Error: PR number must be a positive integer: \"0\"\n"
		if got := stderr.String(); got != want {
			t.Errorf("stderr = %q, want %q", got, want)
		}
		if stdout.Len() != 0 {
			t.Errorf("stdout = %q, want no output", stdout.String())
		}
	})

	t.Run("successful command", func(t *testing.T) {
		command := exec.CommandContext(ctx, binary, "pr-loop", "--help")
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("pr-loop --help: %v\n%s", err, output)
		}
		if !strings.Contains(string(output), "Usage:") {
			t.Errorf("pr-loop --help did not show usage: %s", output)
		}
	})
}
