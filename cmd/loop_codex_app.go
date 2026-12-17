package cmd

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"
)

// One stdio server per turn. Closing stdin requests a clean shutdown so
// Codex can persist the thread before a later process resumes it.
func runCodexApp(cancel context.CancelFunc, cmd *exec.Cmd, previous, prompt string, out io.Writer) (string, error) {
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return "", err
	}
	defer stdin.Close()
	r, w := io.Pipe()
	cmd.Stdout = w
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Start(); err != nil {
		return "", err
	}
	done := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		w.CloseWithError(err)
		done <- err
	}()
	thread, protocolErr := codexAppTurn(r, stdin, previous, prompt, out)
	stdin.Close()
	// Drain any shutdown notifications while waiting for the process.
	go io.Copy(io.Discard, r)
	var exitErr error
	select {
	case exitErr = <-done:
	case <-time.After(5 * time.Second):
		cancel()
		exitErr = errors.Join(errors.New("Codex app-server shutdown timed out"), <-done)
	}
	if err := errors.Join(protocolErr, exitErr); err != nil {
		return "", err
	}
	return thread, nil
}

type appMessage struct {
	ID     json.RawMessage
	Method string
	Params json.RawMessage
	Result *struct {
		Thread struct{ ID string }
		Turn   struct{ ID string }
	}
	Error *struct{ Message string }
}

type appClient struct {
	scan *bufio.Scanner
	send *json.Encoder
}

func (c appClient) next() (appMessage, error) {
	var m appMessage
	if !c.scan.Scan() {
		if err := c.scan.Err(); err != nil {
			return m, err
		}
		return m, errors.New("Codex app-server closed before turn completion")
	}
	if err := json.Unmarshal(c.scan.Bytes(), &m); err != nil {
		return m, fmt.Errorf("invalid Codex app-server message: %w", err)
	}
	if m.Method != "" && len(m.ID) > 0 {
		// Never grant an approval or fabricate interactive user input.
		return m, fmt.Errorf("Codex app-server requires client interaction: %s", loopDisplayText(m.Method))
	}
	return m, nil
}

func (c appClient) call(id int, method string, params any) (appMessage, error) {
	if err := c.send.Encode(map[string]any{"id": id, "method": method, "params": params}); err != nil {
		return appMessage{}, err
	}
	for {
		m, err := c.next()
		if err != nil {
			return m, err
		}
		if m.Method != "" {
			continue
		}
		if string(m.ID) != fmt.Sprint(id) {
			return m, fmt.Errorf("unexpected Codex response to %s", method)
		}
		if m.Error != nil {
			return m, fmt.Errorf("Codex %s: %s", method, loopDisplayText(m.Error.Message))
		}
		if m.Result == nil {
			return m, fmt.Errorf("missing Codex response to %s", method)
		}
		return m, nil
	}
}

func codexAppTurn(in io.Reader, requests io.Writer, previous, prompt string, out io.Writer) (string, error) {
	c := appClient{bufio.NewScanner(in), json.NewEncoder(requests)}
	c.scan.Buffer(nil, 32<<20)
	if _, err := c.call(1, "initialize", map[string]any{"clientInfo": map[string]string{"name": "tmux_ai", "version": "1"}}); err != nil {
		return "", err
	}
	if err := c.send.Encode(map[string]string{"method": "initialized"}); err != nil {
		return "", err
	}
	method, params := "thread/start", map[string]any{}
	if previous != "" {
		method = "thread/resume"
		params["threadId"] = previous
		params["excludeTurns"] = true
	}
	response, err := c.call(2, method, params)
	if err != nil {
		return "", err
	}
	thread := response.Result.Thread.ID
	if strings.TrimSpace(thread) == "" || (previous != "" && previous != thread) {
		return "", errors.New("Codex app-server returned a missing or changed thread ID")
	}
	response, err = c.call(3, "turn/start", map[string]any{"threadId": thread, "input": []map[string]string{{"type": "text", "text": prompt}}})
	if err != nil {
		return "", err
	}
	turn := response.Result.Turn.ID
	if strings.TrimSpace(turn) == "" {
		return "", errors.New("Codex app-server returned no turn ID")
	}
	if err := c.stream(thread, turn, out); err != nil {
		return "", err
	}
	return thread, nil
}

func (c appClient) stream(thread, turn string, out io.Writer) error {
	streamed := map[string]bool{}
	midLine := false
	newline := func() {
		if midLine {
			fmt.Fprintln(out)
			midLine = false
		}
	}
	defer newline()
	for {
		m, err := c.next()
		if err != nil {
			return err
		}
		if m.Method == "" {
			return errors.New("unexpected Codex response during turn")
		}
		switch m.Method {
		case "item/agentMessage/delta", "item/started", "item/completed", "turn/completed":
		default:
			continue
		}
		var p struct {
			ThreadID, TurnID, ItemID, Delta string
			Item                            struct{ ID, Type, Text, Status string }
			Turn                            struct {
				ID, Status string
				Error      *struct{ Message string }
			}
		}
		if err := json.Unmarshal(m.Params, &p); err != nil {
			return err
		}
		if p.ThreadID != thread {
			continue
		}
		if m.Method == "turn/completed" {
			if p.Turn.ID != turn {
				continue
			}
			if p.Turn.Status == "completed" && p.Turn.Error == nil {
				return nil
			}
			detail := ""
			if p.Turn.Error != nil {
				detail = loopDisplayText(p.Turn.Error.Message)
			}
			return fmt.Errorf("Codex turn %q: %s", p.Turn.Status, detail)
		}
		if p.TurnID != turn {
			continue
		}
		if m.Method == "item/agentMessage/delta" {
			if text := loopDisplayText(p.Delta); text != "" {
				fmt.Fprint(out, text)
				midLine = !strings.HasSuffix(text, "\n")
				streamed[p.ItemID] = true
			}
			continue
		}
		item := p.Item
		switch item.Type {
		case "agentMessage":
			if m.Method == "item/completed" {
				newline()
				if !streamed[item.ID] && item.Text != "" {
					fmt.Fprintln(out, loopDisplayText(item.Text))
				}
			}
		case "commandExecution", "fileChange", "mcpToolCall", "dynamicToolCall", "collabAgentToolCall", "webSearch":
			newline()
			status := "started"
			if m.Method == "item/completed" {
				status = "completed"
				if item.Status != "" {
					status = loopDisplayText(item.Status)
				}
			}
			fmt.Fprintf(out, "[%s] %s\n", item.Type, status)
		}
	}
}
