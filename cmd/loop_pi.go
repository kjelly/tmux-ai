package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"
)

// Pi can exit zero on a model error. OMP exits non-zero and reports the error
// only in its JSON stream, not on stderr. Keep only the last assistant
// outcome, since an automatic retry can recover in this turn.
func runPiTurn(command *exec.Cmd, out io.Writer) error {
	stream := &piStreamWriter{out: out}
	command.Stdout = &jsonLineWriter{render: stream.render}
	// A descendant may inherit stdout after Pi exits.
	command.WaitDelay = 2 * time.Second
	err := command.Run()
	stream.newline()
	if err != nil {
		if stream.failure != nil {
			return fmt.Errorf("%w: %w", err, stream.failure)
		}
		return err
	}
	return stream.failure
}

type piStreamWriter struct {
	out     io.Writer
	midLine bool
	failure error
}

func (w *piStreamWriter) newline() {
	if w.midLine {
		fmt.Fprintln(w.out)
		w.midLine = false
	}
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
			if text := loopDisplayText(update.Delta); text != "" {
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
		fmt.Fprintf(w.out, "[%s] %s\n", loopDisplayText(event.ToolName), status)
	case "message_end":
		msg := event.Message
		if msg.Role != "assistant" {
			return
		}
		w.newline()
		w.failure = nil
		switch msg.StopReason {
		case "error", "aborted", "length":
			w.failure = fmt.Errorf("agent response stopped (%s)", msg.StopReason)
			if msg.ErrorMessage != "" {
				w.failure = errors.New(loopDisplayText(msg.ErrorMessage))
			}
		}
	}
}
