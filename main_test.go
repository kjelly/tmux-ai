package main

import (
	"bytes"
	"context"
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

	t.Run("failed command", func(t *testing.T) {
		var stderr bytes.Buffer
		command := exec.CommandContext(ctx, binary, "--config", filepath.Join(dir, "missing.yaml"), "pr-loop", "0")
		command.Stderr = &stderr
		err := command.Run()
		if got := command.ProcessState.ExitCode(); got != 1 {
			t.Errorf("exit code = %d, want 1 (error: %v)", got, err)
		}
		const want = "Error: PR number must be a positive integer: \"0\"\n"
		if got := stderr.String(); strings.Count(got, want) != 1 {
			t.Errorf("stderr = %q, want one occurrence of %q", got, want)
		}
	})

	t.Run("successful command", func(t *testing.T) {
		command := exec.CommandContext(ctx, binary, "pr-loop", "--help")
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("pr-loop --help: %v\n%s", err, output)
		}
	})
}
