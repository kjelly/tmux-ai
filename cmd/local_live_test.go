package cmd

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/llmore/tmux-ai/internal/localforge"
)

// Run a real CLI in each interactive pane. No provider, network or credentials.
// Each instance reads one paste and one Enter from its PTY.
const localAgentScript = `
import json, os, pathlib, re, subprocess, sys, time, traceback, tty
tty.setraw(0)
print("> ", flush=True)
prompt = b""
while True:
    ch = os.read(0, 1)
    if ch in (b"\r",b"\n"):
        break
    prompt += ch
p = prompt.decode()
root = pathlib.Path(__file__).parent
def run(*argv):
    subprocess.run(argv, check=True, stdout=log, stderr=log)
def cli(*args):
    run(str(root / "tmux-ai"), *args, "--forge", "local")
def commit(name):
    pathlib.Path(name).write_text("implemented\n")
    run("git", "add", name)
    run("git", "-c", "user.name=Fake", "-c", "user.email=test@example.org", "commit", "-m", name)
with open(root / "events", "a") as log:
    print(os.getpid(),p,file=log,flush=True)
    try:
        assert "gh " not in p and "--forge local" in p
        stage = re.search(r"operation=([^/ ]+)",p)[1]
        if stage == "implement":
            cli("issue","view","1","--json")
            commit("change")
            cli("pr","publish","--head","tmux-ai/issue-1")
            cli("pr","create","--head","tmux-ai/issue-1","--draft","--title","change","--closes","1","--operation-id","issue/1/implement")
        elif stage == "review":
            cli("pr","view","1","--json")
            cli("pr","diff","1")
            receipt=pathlib.Path(p.split("verdict to ")[1].split(" as JSON")[0])
            result="passed" if pathlib.Path("repair").exists() else "needs_fix"
            tmp=receipt.with_suffix(".partial")
            tmp.write_text(json.dumps(dict(outcome=result,reason="verify repair",checks=["read diff"])))
            tmp.replace(receipt)
        elif stage == "fix":
            commit("repair")
            cli("pr","publish","1","--expected-head",re.search(r"--expected-head ([0-9a-f]+)",p)[1])
        elif stage == "ready":
            cli("pr","ready","1","--operation-id",p.split("--operation-id ")[1])
        elif stage == "merge":
            cli("pr","merge","1","--json")
        else:
            raise Exception(stage)
    except Exception:
        traceback.print_exc(file=log)
time.sleep(1)
`

func localLiveAgent(t *testing.T) string {
	t.Helper()
	if os.Getenv("TMUXAI_LIVE_TMUX") != "1" {
		t.Skip("requires live tmux")
	}
	bin := t.TempDir()
	sock, err := os.MkdirTemp("", "lf-")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMUX_TMPDIR", sock)
	t.Setenv("TMUX", "")
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	t.Cleanup(func() {
		if t.Failed() {
			data, _ := os.ReadFile(filepath.Join(bin, "events"))
			t.Log(string(data))
		}
		if _, err := os.Stat(filepath.Join(bin, "gh-called")); !os.IsNotExist(err) {
			t.Error("unexpected gh call")
		}
		_ = exec.Command("tmux", "-S", filepath.Join(sock, fmt.Sprintf("tmux-%d", os.Getuid()), "default"), "kill-server").Run()
		os.RemoveAll(sock)
	})
	if out, err := exec.Command("go", "build", "-o", filepath.Join(bin, "tmux-ai"), "..").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\ntouch "+shellQuote(filepath.Join(bin, "gh-called"))+"\nexit 99\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	path := filepath.Join(bin, "agent.py")
	if err := os.WriteFile(path, []byte(localAgentScript), 0600); err != nil {
		t.Fatal(err)
	}
	return "exec python3 " + shellQuote(path)
}

func TestLiveDeliveryLocalPR(t *testing.T) {
	for _, state := range []string{"draft", "ready"} {
		t.Run(state, func(t *testing.T) {
			program := localLiveAgent(t)
			s, rev, dir, _ := evidenceFixture(t)
			if state == "ready" {
				if _, err := s.Apply(t.Context(), localforge.Request{Kind: "pr", Action: "ready", Number: 1}, ""); err != nil {
					t.Fatal(err)
				}
			}
			t.Chdir(dir)
			for range 2 {
				cmd := newPRLoopCommand()
				cmd.SetArgs([]string{"1", "--forge", "local", "--agent", program, "--phase-timeout", "35s", "--submit-delay", "20ms", "--poll-interval", "75ms"})
				if err := cmd.ExecuteContext(t.Context()); err != nil {
					t.Fatal(err)
				}
				verifyLocalPR(t, s, rev)
			}
		})
	}
}
