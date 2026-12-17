package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"
	"unicode"
)

// Pi's JSON mode can exit zero on a model error. Keep only the last
// assistant outcome, since an automatic retry can recover in this turn.
func runPiTurn(command *exec.Cmd, out io.Writer) error {
	stream := &piStreamWriter{out: out}
	command.Stdout = stream
	// A descendant may inherit stdout after Pi exits.
	command.WaitDelay = 2 * time.Second
	err := command.Run()
	stream.newline()
	if err != nil {
		return err
	}
	return stream.failure
}

type piStreamWriter struct {
	out               io.Writer
	line              []byte
	skipping, midLine bool
	failure           error
}

// Always drain stdout. Large tool results and session snapshots can exceed
// the record limit. Discard through LF and resume at the next JSON event.
func (w *piStreamWriter) Write(p []byte) (int, error) {
	const maxRecord = 8 << 20
	n := len(p)
	for len(p) > 0 {
		part, rest, complete := bytes.Cut(p, []byte{'\n'})
		if len(w.line)+len(part) > maxRecord {
			w.skipping = true
		}
		if !w.skipping {
			w.line = append(w.line, part...)
			if complete {
				w.render(w.line)
			}
		}
		if complete {
			w.line = w.line[:0]
			w.skipping = false
		}
		p = rest
	}
	return n, nil
}

func (w *piStreamWriter) newline() {
	if w.midLine {
		fmt.Fprintln(w.out)
		w.midLine = false
	}
}

func piDisplayText(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, s)
}

func (w *piStreamWriter) render(line []byte) {
	var event struct {
		Type, ToolName        string
		IsError               bool
		AssistantMessageEvent struct{ Type, Delta string }
		Message               struct{ Role, StopReason, ErrorMessage string }
	}
	if json.Unmarshal(line, &event) != nil {
		return
	}
	switch event.Type {
	case "message_update":
		update := event.AssistantMessageEvent
		if update.Type == "text_delta" {
			if text := piDisplayText(update.Delta); text != "" {
				fmt.Fprint(w.out, text)
				w.midLine = !strings.HasSuffix(text, "\n")
			}
		}
	case "tool_execution_start", "tool_execution_end":
		w.newline()
		status := "started"
		if event.Type == "tool_execution_end" {
			status = "done"
			if event.IsError {
				status = "failed"
			}
		}
		fmt.Fprintf(w.out, "[%s] %s\n", piDisplayText(event.ToolName), status)
	case "message_end":
		msg := event.Message
		if msg.Role != "assistant" {
			return
		}
		w.newline()
		w.failure = nil
		switch msg.StopReason {
		case "error", "aborted", "length":
			w.failure = fmt.Errorf("Pi response stopped (%s)", msg.StopReason)
			if msg.ErrorMessage != "" {
				w.failure = errors.New(piDisplayText(msg.ErrorMessage))
			}
		}
	}
}
