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

// Only the current invocation's JSON stream can select the next thread.
// Transient errors may precede a successful retry within the same turn.
func runCodexTurn(command *exec.Cmd, previous string, out io.Writer) (string, error) {
	var thread string
	var completed bool
	var failure error
	command.Stdout = &jsonLineWriter{render: func(line []byte) {
		var event struct {
			Type     string
			ThreadID string `json:"thread_id"`
			Item     struct{ Type, Text, Message string }
			Error    struct{ Message string }
		}
		if json.Unmarshal(line, &event) != nil {
			return
		}
		switch event.Type {
		case "thread.started":
			thread = event.ThreadID
			if strings.TrimSpace(thread) == "" || strings.HasPrefix(thread, "-") || (previous != "" && previous != thread) {
				failure = errors.New("Codex returned a missing or changed thread ID")
			}
			previous = thread
		case "item.completed":
			switch event.Item.Type {
			case "agent_message":
				fmt.Fprintln(out, loopDisplayText(event.Item.Text))
			case "error":
				fmt.Fprintln(out, loopDisplayText(event.Item.Message))
			}
		case "turn.failed":
			failure = fmt.Errorf("Codex turn failed: %s", loopDisplayText(event.Error.Message))
		case "turn.completed":
			completed = true
		}
	}}
	command.WaitDelay = 2 * time.Second
	err := command.Run()
	if err != nil || failure != nil {
		return "", errors.Join(err, failure)
	}
	if thread == "" || !completed {
		return "", errors.New("incomplete Codex exec result: expected thread.started and turn.completed")
	}
	return thread, nil
}
