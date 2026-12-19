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
		{"omp -p", "auto", true},
		{"direnv exec . /bin/omp --print {prompt}", "auto", true},
		{"ollama launch omp --model glm-5.4:cloud -- -p {prompt}", "auto", true},
		{"omp", "omp", true},
		{"ollama launch omp --model glm-5.4:cloud", "omp", true},
		{"omp -p --mode text", "auto", false},
		{"omp --print {prompt} --mode=json", "auto", false},
		{"ollama launch omp --model demo -- -p --mode text", "auto", false},
		{"ollama launch omp --model demo -- --print {prompt} --mode=json", "auto", false},
		{"wrapper {prompt}", "omp", false},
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

func TestOMPStreamRedaction(t *testing.T) {
	var out strings.Builder
	stream := &piStreamWriter{out: &out}
	w := &jsonLineWriter{render: stream.render}
	events := strings.Join([]string{
		`{"type":"session","version":3,"id":"SECRET_SESSION_ID","cwd":"/secret/cwd"}`,
		`{"type":"agent_start"}`,
		`{"type":"turn_start"}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"thinking_delta","delta":"SECRET_THINKING_DELTA"}}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"toolcall_delta","delta":"SECRET_TOOLCALL_DELTA"}}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"Public step 1"}}`,
		`{"type":"tool_execution_start","toolCallId":"call_1","toolName":"bash","args":{"command":"SECRET_BASH_ARG"},"intent":"SECRET_INTENT"}`,
		`{"type":"tool_execution_update","toolCallId":"call_1","toolName":"bash","partialResult":{"content":[{"type":"text","text":"SECRET_PARTIAL"}]}}`,
		`{"type":"tool_stream_update","toolCallId":"call_1","toolName":"bash","update":"SECRET_STREAM_UPDATE"}`,
		`{"type":"tool_execution_end","toolCallId":"call_1","toolName":"bash","isError":true,"result":{"content":[{"type":"text","text":"SECRET_FAIL_RESULT"}]}}`,
		`{"type":"tool_execution_start","toolCallId":"call_2","toolName":"read","args":{"path":"SECRET_READ_PATH"}}`,
		`{"type":"tool_execution_end","toolCallId":"call_2","toolName":"read","isError":false,"result":{"content":[{"type":"text","text":"SECRET_OK_RESULT"}]}}`,
		`{"type":"message_end","message":{"role":"toolResult","toolName":"read","content":[{"type":"text","text":"SECRET_TOOL_RESULT_MSG"}]}}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"Public step 2"}}`,
		`{"type":"message_end","message":{"role":"assistant","content":[{"type":"thinking","thinking":"SECRET_THINKING_BLOCK"},{"type":"text","text":"Public step 1Public step 2"}],"stopReason":"stop"}}`,
	}, "\n") + "\n"
	if _, err := io.WriteString(w, events); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	want := "Public step 1\n[bash] started\n[bash] failed\n[read] started\n[read] done\nPublic step 2\n"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	for _, secret := range []string{
		"SECRET_SESSION_ID", "/secret/cwd", "SECRET_THINKING_DELTA", "SECRET_TOOLCALL_DELTA",
		"SECRET_BASH_ARG", "SECRET_INTENT", "SECRET_PARTIAL", "SECRET_STREAM_UPDATE",
		"SECRET_FAIL_RESULT", "SECRET_READ_PATH", "SECRET_OK_RESULT", "SECRET_TOOL_RESULT_MSG",
		"SECRET_THINKING_BLOCK", "text_delta", "tool_execution_start",
	} {
		if strings.Contains(got, secret) {
			t.Errorf("rendered output leaked %q: %q", secret, got)
		}
	}
}

func TestLoopRunCommandOMPOptions(t *testing.T) {
	setupLoopRunTest(t)
	for _, tc := range []struct {
		program     string
		wantStream  bool
		wantOrdered []string
		forbid      []string
	}{
		{
			program:     "ollama launch omp --model glm-5.4:cloud -- -p {prompt}",
			wantStream:  true,
			wantOrdered: []string{"--pi-stream", "ollama", "launch", "omp", "--model", "glm-5.4:cloud", "--", "-p", "--mode", "json", "--session-id", "{prompt}"},
		},
		{
			program:     "direnv exec . omp --print {prompt}",
			wantStream:  true,
			wantOrdered: []string{"--pi-stream", "direnv", "exec", ".", "omp", "--print", "--mode", "json", "--session-id", "{prompt}"},
		},
		{
			program:     "omp -p",
			wantStream:  true,
			wantOrdered: []string{"--pi-stream", "omp", "-p", "--mode", "json", "--session-id"},
		},
		{
			program:     "omp -p --mode text",
			wantStream:  false,
			wantOrdered: []string{"omp", "-p", "--mode", "text", "--session-id"},
			forbid:      []string{"--pi-stream", "json"},
		},
		{
			program:     "omp --print {prompt} --mode=json",
			wantStream:  false,
			wantOrdered: []string{"omp", "--print", "--session-id", "{prompt}", "--mode=json"},
			forbid:      []string{"--pi-stream"},
		},
	} {
		run, err := agentsession.ParseRun(tc.program, "auto")
		if err != nil || run == nil {
			t.Fatalf("%s: ParseRun = %+v, %v", tc.program, run, err)
		}
		if run.StreamPi != tc.wantStream {
			t.Fatalf("%s: StreamPi = %v, want %v", tc.program, run.StreamPi, tc.wantStream)
		}
		cmdStr, err := loopRunCommand(run, nil)
		if err != nil {
			t.Fatalf("%s: loopRunCommand error: %v", tc.program, err)
		}
		pos := -1
		for _, tok := range tc.wantOrdered {
			next := strings.Index(cmdStr[pos+1:], tok)
			if next < 0 {
				t.Fatalf("%s: missing token %q after pos %d in %s", tc.program, tok, pos, cmdStr)
			}
			pos += 1 + next
		}
		for _, tok := range tc.forbid {
			if strings.Contains(cmdStr, tok) {
				t.Fatalf("%s: unexpected token %q in %s", tc.program, tok, cmdStr)
			}
		}
	}
}

func TestPiTurnOutcome(t *testing.T) {
	const failure = `{"type":"message_end","message":{"role":"assistant","stopReason":"error","errorStatus":401,"errorId":16781312,"duration":448.38,"completedAt":1797684439253,"errorMessage":"401 unauthorized"}}` + "\n"
	const success = `{"type":"message_end","message":{"role":"assistant","stopReason":"stop"}}` + "\n"
	const toolFail = `{"type":"tool_execution_end","toolName":"bash","isError":true,"result":{"content":[]}}` + "\n"
	for _, tc := range []struct{ events, exit, want string }{
		{failure, "0", "401 unauthorized"},
		{failure + success, "0", ""},
		{toolFail + success, "0", ""},
		{toolFail + failure, "0", "401 unauthorized"},
		{failure, "1", "exit status 1: 401 unauthorized"},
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
