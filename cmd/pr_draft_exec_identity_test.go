package cmd

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// A launch shell can exec a replacement with the identical command line. The
// PID, process group, start time and arguments then stay the same, so the
// recorded identity must still change.
func TestDraftPaneProcessDetectsSameCommandExec(t *testing.T) {
	if _, err := os.Stat("/proc/self/auxv"); err != nil {
		t.Skip("needs /proc")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "agent.sh")
	body := `#!/bin/sh
if [ ! -e first ]; then
  : > first
  : > blocked-first
  read x
  exec /bin/sh ./agent.sh
fi
: > blocked-second
read y
`
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", "./agent.sh")
	cmd.Dir = dir
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	wait := func(name string) {
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
				return
			}
		}
		t.Fatalf("agent never reached %s", name)
	}
	identity := fmt.Sprintf("/tmp/tmux/socket\n$1\n%d", cmd.Process.Pid)
	wait("blocked-first")
	ctx := context.Background()
	before, err := draftPaneProcess(ctx, identity)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := draftPaneProcess(ctx, identity); err != nil || again != before {
		t.Fatalf("identity of one unchanged process is not stable: %q vs %q, %v", before, again, err)
	}
	if _, err := fmt.Fprintln(stdin); err != nil {
		t.Fatal(err)
	}
	wait("blocked-second")
	after, err := draftPaneProcess(ctx, identity)
	if err != nil {
		t.Fatal(err)
	}
	if after == before {
		t.Fatalf("a same-command exec kept the recorded agent identity: %q", after)
	}
}
