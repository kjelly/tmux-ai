package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	appInit   = `{"id":1,"result":{}}` + "\n"
	appThread = `{"id":2,"result":{"thread":{"id":"thread"}}}` + "\n"
	appTurn   = `{"id":3,"result":{"turn":{"id":"turn"}}}` + "\n"
	appDone   = `{"method":"turn/completed","params":{"threadId":"thread","turn":{"id":"turn","status":"completed"}}}` + "\n"
)

// Used as the managed pane's executable. The third turn deliberately
// withholds completion until the test observes its delta and cancels it.
func TestCodexAppHelper(t *testing.T) {
	i := slices.Index(os.Args, "--")
	if i < 0 {
		return
	}
	args := os.Args[i+1:]
	if slices.Equal(args, []string{"--version"}) {
		fmt.Println("codex-cli 0.178.0")
		os.Exit(0)
	}
	if len(args) != 5 || args[0] != "app-server" || args[1] != "-c" || !strings.HasPrefix(args[2], "notify=") || args[3] != "--listen" || args[4] != "stdio://" {
		t.Fatal(args)
	}
	if err := os.WriteFile("notified", nil, 0600); err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(os.Stdin)
	receive := func(method string) string {
		t.Helper()
		var m struct {
			Method string
			Params struct {
				ThreadID string
				Input    []struct{ Text string }
			}
		}
		if err := dec.Decode(&m); err != nil || m.Method != method {
			t.Fatalf("%s: %v %v", method, m, err)
		}
		if (method == "thread/resume" || method == "turn/start") && m.Params.ThreadID != "thread" {
			t.Fatal("wrong thread")
		}
		if method == "turn/start" {
			return m.Params.Input[0].Text
		}
		return ""
	}
	receive("initialize")
	fmt.Print(appInit)
	receive("initialized")
	sessions, _ := os.ReadFile("sessions")
	if len(sessions) == 0 {
		receive("thread/start")
	} else {
		receive("thread/resume")
	}
	fmt.Print(appThread)
	prompt := receive("turn/start")
	if err := os.WriteFile("sessions", append(sessions, "thread\n"...), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("message", []byte(prompt), 0600); err != nil {
		t.Fatal(err)
	}
	if strings.HasPrefix(prompt, "Read") {
		path := strings.Split(prompt, "\"")[1]
		if err := os.Mkdir(filepath.Join(filepath.Dir(path), "received"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	fmt.Print(appTurn)
	fmt.Println(`{"method":"item/agentMessage/delta","params":{"threadId":"thread","turnId":"turn","itemId":"msg","delta":"Codex streaming"}}`)
	if prompt != "wait" {
		fmt.Print(appDone)
	}
	io.Copy(io.Discard, os.Stdin)
	os.Exit(0)
}

func TestCodexAppEvents(t *testing.T) {
	input := appInit + appThread + appTurn + `{"method":"item/agentMessage/delta","params":{"threadId":"other","turnId":"turn","itemId":"msg","delta":"wrong thread"}}
{"method":"item/agentMessage/delta","params":{"threadId":"thread","turnId":"other","itemId":"msg","delta":"wrong turn"}}
{"method":"item/agentMessage/delta","params":{"threadId":"thread","turnId":"turn","itemId":"msg","delta":"你\u001b"}}
{"method":"item/agentMessage/delta","params":{"threadId":"thread","turnId":"turn","itemId":"msg","delta":"好"}}
{"method":"item/completed","params":{"threadId":"thread","turnId":"turn","item":{"type":"agentMessage","id":"msg","text":"你好"}}}
{"method":"item/started","params":{"threadId":"thread","turnId":"turn","item":{"type":"commandExecution","command":"private"}}}
{"method":"item/completed","params":{"threadId":"thread","turnId":"turn","item":{"type":"commandExecution","status":"failed","aggregatedOutput":"private"}}}
{"method":"item/completed","params":{"threadId":"thread","turnId":"turn","item":{"type":"agentMessage","id":"last","text":"done"}}}
` + appDone
	var out strings.Builder
	id, err := codexAppTurn(strings.NewReader(input), io.Discard, "thread", "hello", &out)
	if err != nil || id != "thread" || out.String() != "你好\n[commandExecution] started\n[commandExecution] failed\ndone\n" {
		t.Fatalf("id=%q err=%v output=%q", id, err, out.String())
	}
}

func TestCodexAppFailures(t *testing.T) {
	start := appInit + appThread + appTurn
	for _, input := range []string{
		"invalid", `{"id":1,"error":{"message":"failed"}}`,
		appInit + strings.Replace(appThread, `"thread"}`, `"wrong"}`, 1) + appTurn + appDone,
		start, start + strings.Replace(appDone, "completed\"}}", "failed\"}}", 1),
		start + strings.Replace(appDone, `"id":"turn"`, `"id":"previous"`, 1),
		start + appInit,
		start + `{"id":7,"method":"item/commandExecution/requestApproval","params":{}}` + "\n" + appDone,
	} {
		if id, err := codexAppTurn(strings.NewReader(input), io.Discard, "thread", "test", io.Discard); err == nil || id != "" {
			t.Errorf("accepted %q", input)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", `read -r a; echo "$1"; read -r a; read -r a; echo "$2"; read -r a; echo "$3"; echo "$4"; exit 17`, "sh", strings.TrimSpace(appInit), strings.TrimSpace(appThread), strings.TrimSpace(appTurn), strings.TrimSpace(appDone))
	if id, err := runCodexApp(cancel, cmd, "", "test", io.Discard); err == nil || id != "" || !strings.Contains(err.Error(), "exit status 17") {
		t.Fatalf("exit failure: %q %v", id, err)
	}
}
