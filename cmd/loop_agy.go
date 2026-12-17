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

type agyResult struct {
	ID                      string `json:"conversation_id"`
	Status, Response, Error string
}

type agyStream struct {
	out               io.Writer
	midLine, streamed bool
	result            *agyResult
	failure           error
}

// Only the final result of this invocation can authorize conversation reuse.
func runAGYTurn(command *exec.Cmd, previous string, out io.Writer) (string, error) {
	s := agyStream{out: out}
	lines := &jsonLineWriter{render: s.render}
	command.Stdout = lines
	command.WaitDelay = 2 * time.Second
	err := command.Run()
	if len(lines.line) > 0 && !lines.skipping {
		s.render(lines.line)
	}
	s.newline()
	r := s.result
	if err != nil {
		if r != nil && r.Error != "" {
			return "", fmt.Errorf("AGY print: %w: %s", err, loopDisplayText(r.Error))
		}
		return "", err
	}
	if s.failure != nil {
		return "", s.failure
	}
	if r == nil {
		return "", errors.New("missing AGY stream result")
	}
	if r.Status != "SUCCESS" {
		return "", fmt.Errorf("AGY print status %q: %s", r.Status, loopDisplayText(r.Error))
	}
	if strings.TrimSpace(r.ID) == "" || (previous != "" && previous != r.ID) {
		return "", errors.New("AGY print result has a missing or changed conversation ID")
	}
	if !s.streamed {
		s.text(r.Response)
		s.newline()
	}
	return r.ID, nil
}

func (s *agyStream) text(delta string) {
	if text := loopDisplayText(delta); text != "" {
		fmt.Fprint(s.out, text)
		s.midLine = !strings.HasSuffix(text, "\n")
		s.streamed = true
	}
}

func (s *agyStream) newline() {
	if s.midLine {
		fmt.Fprintln(s.out)
		s.midLine = false
	}
}

func (s *agyStream) render(line []byte) {
	var e struct {
		Event  string
		Result *agyResult
		Step   struct {
			Type  string `json:"step_type"`
			State string
			Delta string `json:"text_delta"`
			Tool  string `json:"tool_name"`
			Info  struct {
				Name  string
				Error *json.RawMessage
			} `json:"tool_info"`
		} `json:"step_update"`
	}
	if s.failure != nil || len(line) == 0 {
		return
	}
	if s.result != nil || json.Unmarshal(line, &e) != nil || e.Event == "" {
		s.failure = errors.New("invalid AGY stream event")
		return
	}
	switch e.Event {
	case "result":
		if e.Result == nil {
			s.failure = errors.New("empty AGY stream result")
		}
		s.result = e.Result
	case "step_update":
		step := e.Step
		switch step.Type {
		case "agent_response":
			s.text(step.Delta)
			if step.State == "DONE" {
				s.newline()
			}
		case "tool":
			name := step.Tool
			if name == "" {
				name = step.Info.Name
			}
			if name == "" {
				name = "tool"
			}
			var status string
			switch step.State {
			case "ACTIVE":
				status = "started"
			case "DONE":
				status = "done"
				if step.Info.Error != nil {
					status = "failed"
				}
			default:
				return
			}
			s.newline()
			fmt.Fprintf(s.out, "[%s] %s\n", loopDisplayText(name), status)
		}
	}
}
