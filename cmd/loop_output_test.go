package cmd

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestLoopOutputLeavesNonTerminalsPlain(t *testing.T) {
	var buffer bytes.Buffer
	if got := newLoopOutput(&buffer); got != &buffer {
		t.Fatalf("buffer was wrapped in %T", got)
	}
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("NO_COLOR", "")
	file, err := os.Create(filepath.Join(t.TempDir(), "log"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if got := newLoopOutput(file); got != file {
		t.Fatalf("regular file was wrapped in %T", got)
	}
}

func TestStylingAllowed(t *testing.T) {
	for _, tc := range []struct {
		term, noColor string
		want          bool
	}{{"tmux-256color", "", true}, {"tmux-256color", "1", false}, {"dumb", "", false}, {"", "", false}} {
		env := map[string]string{"TERM": tc.term, "NO_COLOR": tc.noColor}
		if got := stylingAllowed(func(key string) string { return env[key] }); got != tc.want {
			t.Errorf("TERM=%q NO_COLOR=%q: got %v", tc.term, tc.noColor, got)
		}
	}
}

func TestLoopStyleFor(t *testing.T) {
	for line, want := range map[string]loopLineStyle{
		"[2/3] Issue #13": loopHeading,
		"PR #30: independent review and checks accepted HEAD 8e2557a8fd62; marked Ready.":                                 loopSuccess,
		"PR github.com/o/r#30: merged; stopped.":                                                                          loopSuccess,
		"Archived PR #30 draft agent, claude (launch x)":                                                                  loopSuccess,
		"Verified Draft PR https://github.com/o/r/pull/32 for issue #13; waiting for the issue agent to finish.":          loopSuccess,
		"Issue #13 -> PR https://github.com/o/r/pull/32":                                                                  loopSuccess,
		"PR github.com/o/r#32: draft -> claude --model m: built-in draft prompt":                                          loopAction,
		"PR #32 draft agent claude --model m started in pane %986.":                                                       loopAction,
		"Waiting for a Draft PR for issue #13.":                                                                           loopWaiting,
		"PR #32: pane %987 confirmed receipt; waiting for the independent Draft review verdict.":                          loopWaiting,
		"Admission: waiting, o/r: 2 of 2 write slots in use; 1 waiting":                                                   loopWaiting,
		"Admission: admitted, o/r: 1 of 2 write slots in use":                                                             loopInfo,
		"PR query failed (1/3): timeout":                                                                                  loopWarning,
		"Session archive skipped for Issue #13 issue agent (launch x): no session adapter for \"agy\"; closing the pane.": loopWarning,
		"Session archive failed for PR #1 draft agent (launch x): boom":                                                   loopFailure,
		"Issue #13 triage: System One ready (0.30): the last build failed (2 times); Could not verify.":                   loopInfo,
		"Checked out PR branch \"could not retrying in\" in \"/tmp/x\".":                                                  loopInfo,
	} {
		if got := loopStyleFor(line); got != want {
			t.Errorf("%q: got %q, want %q", line, got.marker, want.marker)
		}
	}
}

func TestLoopOutputWrite(t *testing.T) {
	var buffer bytes.Buffer
	out := &loopOutput{out: &buffer}
	write := func(text string) {
		t.Helper()
		if n, err := fmt.Fprint(out, text); err != nil || n != len(text) {
			t.Fatalf("write %q: n=%d err=%v", text, n, err)
		}
	}
	write("[1/2] PR #1\n")
	write("PR #1 draft agent x started in pane %5.\n")
	write("  View: tmux-ai x\n")
	write("\a")
	write("Waiting for a.\nsecond line\n")
	write("part")
	write("ial\n")
	write("[2/2] PR #2\n")

	raw := buffer.String()
	if want := "\x1b[36m▶\x1b[0m PR \x1b[1m#1\x1b[22m draft agent x started in \x1b[1mpane %5\x1b[22m.\n"; !bytes.Contains(buffer.Bytes(), []byte(want)) {
		t.Errorf("missing styled action in %q", raw)
	}
	plain := regexp.MustCompile("\x1b\\[[0-9]*m").ReplaceAllString(raw, "")
	want := "━━ [1/2] PR #1\n▶ PR #1 draft agent x started in pane %5.\n    View: tmux-ai x\n\a… Waiting for a.\n  second line\npartial\n\n━━ [2/2] PR #2\n"
	if plain != want {
		t.Errorf("got  %q\nwant %q", plain, want)
	}
}

func TestLoopOutputTitle(t *testing.T) {
	var buffer bytes.Buffer
	out := &loopOutput{out: &buffer, title: true}
	title := func(write func()) string {
		t.Helper()
		buffer.Reset()
		write()
		m := regexp.MustCompile(`\x1b\]2;([^\a]*)\a`).FindAllStringSubmatch(buffer.String(), -1)
		switch len(m) {
		case 0:
			return ""
		case 1:
			return m[0][1]
		}
		t.Fatalf("several titles in %q", buffer.String())
		return ""
	}
	print := func(text string) func() { return func() { fmt.Fprint(out, text) } }
	for _, tc := range []struct{ text, want string }{
		{"[1/2] PR #1\n", "[1/2] PR #1"},
		{"PR #1 draft agent x started in pane %5.\n", "▶ [1/2] PR #1 draft agent x started in pane %5."},
		// Details, general information and model text keep the title.
		{"  View: tmux-ai x\n", ""},
		{"Admission: admitted, o/r: 1 of 2 write slots in use\n", ""},
		{"Issue #13 triage: System One ready (0.30): Could not verify.\n", ""},
		{"Waiting for a.\nWaiting for b.\n", "… [1/2] Waiting for a."},
		// An unchanged state is not sent again.
		{"Waiting for a.\n", ""},
		{"PR query failed (1/3): \"a\x07b\u009c\"\n", `! [1/2] PR query failed (1/3): "ab"`},
		{"[1/1] Issue #2\n", "[1/1] Issue #2"},
		{"Waiting for " + string(bytes.Repeat([]byte("é"), 200)) + "\n", "… Waiting for " + string(bytes.Repeat([]byte("é"), 85)) + "…"},
	} {
		if got := title(print(tc.text)); got != tc.want {
			t.Errorf("%q: title %q, want %q", tc.text, got, tc.want)
		}
	}
	if got := title(func() { finishLoopTitle(out, nil) }); got != "" {
		t.Errorf("success changed the title to %q", got)
	}
	if got := title(func() { finishLoopTitle(out, errors.New("PR #2: boom\nRerun: x")) }); got != "✗ PR #2: boom" {
		t.Errorf("failure title %q", got)
	}

	// Without a terminal title, nothing is added to the output.
	plain := &loopOutput{out: &buffer}
	if got := title(func() {
		fmt.Fprint(plain, "Waiting for a.\n")
		finishLoopTitle(plain, errors.New("x"))
		finishLoopTitle(&buffer, errors.New("x"))
	}); got != "" {
		t.Errorf("title %q written without a terminal title", got)
	}
}

func TestLoopTitleClearsHumanInputAfterAgentResumes(t *testing.T) {
	for _, label := range []string{"", issueAgentWait(12, 40).label} {
		var b strings.Builder
		out := &loopOutput{out: &b, title: true}
		w := agentWait{label: label, started: time.Now()}
		w.report(out, "%1", "needs human input, respond in this pane")
		w.report(out, "%1", "working, waiting for input prompt")
		if !strings.Contains(out.lastName, "working") {
			t.Errorf("label %q: title stuck at %q", label, out.lastName)
		}
	}
}
