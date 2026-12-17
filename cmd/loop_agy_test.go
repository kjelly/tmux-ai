package cmd

import (
	"io"
	"os/exec"
	"strings"
	"testing"
)

const agySuccess = `{"event":"result","result":{"status":"SUCCESS","conversation_id":"expected","response":"hello"}}`

func TestAGYProgressBeforeResult(t *testing.T) {
	var out strings.Builder
	stream := agyStream{out: &out}
	lines := jsonLineWriter{render: stream.render}
	for _, part := range []string{
		`{"event":"init","conversation_id":"expected"}
{"event":"step_update","step_update":{"step_type":"user_input","text_delta":"private"}}
{"event":"step_update","step_update":{"step_type":"agent_response","state":"ACTIVE","text_delta":"he`,
		`l"}}
`,
	} {
		io.WriteString(&lines, part)
	}
	if out.String() != "hel" {
		t.Fatalf("before DONE: %q", out.String())
	}
	io.WriteString(&lines, `{"event":"step_update","step_update":{"step_type":"agent_response","state":"DONE","text_delta":"lo\u001b"}}
{"event":"step_update","step_update":{"step_type":"tool","state":"ACTIVE","tool_name":"run_command","tool_info":{"parameters":{"CommandLine":"private"}}}}
{"event":"step_update","step_update":{"step_type":"tool","state":"DONE","tool_name":"run_command","tool_info":{"output":"private"}}}
{"event":"step_update","step_update":{"step_type":"tool","state":"DONE","tool_info":{"name":"read","error":{"message":"private"}}}}
`)
	if want := "hello\n[run_command] started\n[run_command] done\n[read] failed\n"; out.String() != want {
		t.Fatalf("before result: %q", out.String())
	}
}

func TestAGYTurnResponseOnce(t *testing.T) {
	for _, prefix := range []string{"", `{"event":"step_update","step_update":{"step_type":"agent_response","state":"DONE","text_delta":"hello"}}
`} {
		var out strings.Builder
		id, err := runAGYTurn(exec.Command("printf", "%s", prefix+agySuccess), "expected", &out)
		if err != nil || id != "expected" || out.String() != "hello\n" {
			t.Fatalf("id=%q err=%v output=%q", id, err, out.String())
		}
	}
}

func TestAGYTurnRejectsInvalidResult(t *testing.T) {
	for _, output := range []string{
		"not JSON\n" + agySuccess,
		`{"event":"init","conversation_id":"expected"}`,
		`{"event":"result","result":{"status":"SUCCESS"}}`,
		`{"event":"result","result":{"status":"ERROR","conversation_id":"expected"}}`,
		`{"event":"result","result":{"status":"SUCCESS","conversation_id":"different"}}`,
		agySuccess + "\n" + agySuccess,
		agySuccess + "\n{",
	} {
		if id, err := runAGYTurn(exec.Command("printf", "%s", output), "expected", io.Discard); err == nil || id != "" {
			t.Errorf("accepted %s", output)
		}
	}
	cmd := exec.Command("sh", "-c", `printf '%s\n' "$1"; exit 17`, "sh", agySuccess)
	if id, err := runAGYTurn(cmd, "", io.Discard); err == nil || id != "" {
		t.Error("accepted failed process")
	}
}
