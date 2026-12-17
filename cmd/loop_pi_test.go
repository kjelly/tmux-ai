package cmd

import (
	"io"
	"os/exec"
	"strings"
	"testing"

	"github.com/llmore/tmux-ai/internal/agentsession"
)

func TestPiStreamSelection(t *testing.T) {
	for _, tc := range []struct {
		program, mode string
		stream        bool
	}{
		{"pi -p", "auto", true},
		{"direnv exec . /bin/pi --print {prompt}", "auto", true},
		{"ollama launch pi --model demo -- -p", "auto", true},
		{"pi", "pi", true},
		{"pi -p --mode text", "auto", false},
		{"pi --print {prompt} --mode=json", "auto", false},
		{"wrapper {prompt}", "pi", false},
		{"opencode run", "auto", false},
	} {
		run, err := agentsession.ParseRun(tc.program, tc.mode)
		if err != nil || run == nil || run.StreamPi != tc.stream {
			t.Errorf("%s: got %+v, %v", tc.program, run, err)
		}
	}
}

func TestPiStream(t *testing.T) {
	var out strings.Builder
	stream := &piStreamWriter{out: &out}
	w := &jsonLineWriter{render: stream.render}
	for _, b := range []byte(`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"你好"}}` + "\r\n") {
		w.Write([]byte{b})
	}
	if out.String() != "你好" {
		t.Fatalf("missing immediate text: %q", out.String())
	}
	io.WriteString(w, strings.Repeat("x", 8<<20)+"x")
	io.WriteString(w, `{"type":"tool_execution_start","toolName":"discarded"}
bad record
{"type":"message_update","assistantMessageEvent":{"type":"thinking_delta","delta":"hidden"}}
{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"!\u0007"}}
{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"你好!"}]}}
{"type":"tool_execution_start","toolName":"bash","args":{"command":"secret"}}
{"type":"tool_execution_end","toolName":"bash","isError":true,"result":{"content":[]}}
{"type":"tool_execution_end","toolName":"read","isError":false}
`)
	if got := out.String(); got != "你好!\n[bash] started\n[bash] failed\n[read] done\n" {
		t.Fatal(got)
	}
}

func TestPiTurnOutcome(t *testing.T) {
	const failure = `{"type":"message_end","message":{"role":"assistant","stopReason":"error","errorMessage":"401 unauthorized"}}` + "\n"
	const success = `{"type":"message_end","message":{"role":"assistant","stopReason":"stop"}}` + "\n"
	for _, tc := range []struct{ events, exit, want string }{
		{failure, "0", "401 unauthorized"},
		{failure + success, "0", ""},
		{success, "17", "exit status 17"},
		{strings.Replace(success, "stop\"", "length\"", 1), "0", "length"},
		{strings.Replace(success, "stop\"", "aborted\"", 1), "0", "aborted"},
	} {
		cmd := exec.Command("sh", "-c", `printf '%s' "$1"; exit "$2"`, "pi", tc.events, tc.exit)
		err := runPiTurn(cmd, io.Discard)
		if (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", tc.events, err)
		}
	}
}
