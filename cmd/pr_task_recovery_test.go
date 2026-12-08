package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/llmore/tmux-ai/internal/tmux"
)

func TestDraftTaskRecoveryPinsTaskAndExcludesSecondRunner(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const url = "https://github.com/owner/repo/pull/333"
	r, err := openDraftTaskRecovery(url)
	if err != nil {
		t.Fatal(err)
	}
	defer r.lock.Close()
	taskDir := filepath.Join(t.TempDir(), "tmux-ai-pr-task-example")
	if err := os.Mkdir(taskDir, 0o700); err != nil {
		t.Fatal(err)
	}
	prompt := filepath.Join(taskDir, "prompt.txt")
	if err := os.WriteFile(prompt, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	hash, err := draftPromptHash(taskDir)
	if err != nil {
		t.Fatal(err)
	}
	record := &draftTaskRecord{URL: url, Pane: "%1", Identity: "/tmp/socket|123|%1|456|$0", TaskDir: taskDir, Submitted: time.Now(), PromptHash: hash}
	if err := r.save(record); err != nil {
		t.Fatal(err)
	}
	if competing, err := openDraftTaskRecovery(url); err == nil {
		competing.lock.Close()
		t.Fatal("allowed two runners to take the same Draft task")
	}
	r.lock.Close()
	resumed, err := openDraftTaskRecovery(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.lock.Close()
	ex := tmux.NewFakeExecutor()
	key := "display-message -p -t %1 " + draftPaneIdentityFormat
	ex.ExecResult[key] = record.Identity
	if task, err := resumed.record.restore(ex, "%1", nil, 333); err != nil || task.dir != taskDir {
		t.Fatalf("restore: %v, %v", task, err)
	}
	ex.ExecResult[key] = "/tmp/socket|123|%1|999|$0"
	if _, err := resumed.record.restore(ex, "%1", nil, 333); err == nil || !strings.Contains(err.Error(), "pane %1 has changed") {
		t.Fatalf("accepted replaced pane: %v", err)
	}
	ex.ExecResult[key] = record.Identity
	if err := os.WriteFile(prompt, []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := resumed.record.restore(ex, "%1", nil, 333); err == nil || !strings.Contains(err.Error(), "prompt for pane %1 has changed") {
		t.Fatalf("accepted replaced prompt: %v", err)
	}
}
