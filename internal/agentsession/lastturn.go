package agentsession

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
)

// Turn is the last user prompt of an archived conversation and the
// assistant text that followed it.
type Turn struct {
	User, Assistant string
}

type turnContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// texts accepts either a plain string or a list of typed content blocks.
func texts(raw json.RawMessage, kinds ...string) string {
	var plain string
	if json.Unmarshal(raw, &plain) == nil {
		return plain
	}
	var blocks []turnContent
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	var parts []string
	for _, block := range blocks {
		for _, kind := range kinds {
			if block.Type == kind && block.Text != "" {
				parts = append(parts, block.Text)
			}
		}
	}
	return strings.Join(parts, "\n")
}

// localCommand reports Claude Code entries that record slash commands, such
// as the /exit the runner types, rather than a prompt.
func localCommand(text string) bool {
	text = strings.TrimSpace(text)
	return strings.HasPrefix(text, "<command-") || strings.HasPrefix(text, "<local-command")
}

// LastTurn reads the last turn of an archived conversation in Claude Code or
// Codex or Pi JSONL format, or an OpenCode JSON export. Compressed archives are not read.
func LastTurn(agent, path string) (Turn, error) {
	if strings.HasSuffix(path, ".zst") {
		return Turn{}, errors.New("the archive is compressed; open it with the resume command")
	}
	f, err := os.Open(path)
	if err != nil {
		return Turn{}, err
	}
	defer f.Close()
	if agent == "pi" {
		return piLastTurn(f, path)
	}
	if agent == "opencode" {
		return opencodeLastTurn(path)
	}
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 64<<20)
	var turn Turn
	var assistant []string
	for scanner.Scan() {
		role, text := turnLine(agent, scanner.Bytes())
		switch {
		case text == "":
		case role == "user":
			turn.User, assistant = text, nil
		case role == "assistant":
			assistant = append(assistant, text)
		}
	}
	if err := scanner.Err(); err != nil {
		return Turn{}, err
	}
	if turn.User == "" {
		return Turn{}, fmt.Errorf("no user prompt found in %s", path)
	}
	turn.Assistant = strings.Join(assistant, "\n")
	return turn, nil
}

func turnLine(agent string, line []byte) (role, text string) {
	switch agent {
	case "claude":
		var entry struct {
			Type    string `json:"type"`
			IsMeta  bool   `json:"isMeta"`
			Message struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &entry) != nil || entry.IsMeta || len(entry.Message.Content) == 0 {
			return "", ""
		}
		switch entry.Type {
		case "user":
			text = texts(entry.Message.Content, "text")
			if localCommand(text) {
				return "", ""
			}
			return "user", text
		case "assistant":
			return "assistant", texts(entry.Message.Content, "text")
		}
	case "codex":
		var entry struct {
			Type    string `json:"type"`
			Payload struct {
				Type    string          `json:"type"`
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"payload"`
		}
		if json.Unmarshal(line, &entry) != nil || entry.Type != "response_item" || entry.Payload.Type != "message" {
			return "", ""
		}
		switch entry.Payload.Role {
		case "user":
			text = texts(entry.Payload.Content, "input_text")
			// Codex injects workspace context as user messages before the prompt.
			if strings.HasPrefix(strings.TrimSpace(text), "<") {
				return "", ""
			}
			return "user", text
		case "assistant":
			return "assistant", texts(entry.Payload.Content, "output_text")
		}
	}
	return "", ""
}
