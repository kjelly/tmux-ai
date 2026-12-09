package agentsession

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// claudeAdapter starts Claude Code with a chosen session UUID and records the
// SessionStart hook, which reports the transcript path of every session the
// process starts. Archiving keeps a verified copy of the native JSONL
// transcript, which `claude --resume <path>` opens from any directory.
type claudeAdapter struct{}

func (claudeAdapter) Name() string        { return "claude" }
func (claudeAdapter) ExitCommand() string { return "/exit" }

func (claudeAdapter) LaunchArgs(rec *Record, recorder []string) ([]string, error) {
	id, err := newUUID()
	if err != nil {
		return nil, err
	}
	rec.ExpectedID = id
	quoted := make([]string, len(recorder))
	for i, arg := range recorder {
		quoted[i] = shellQuote(arg)
	}
	settings, err := json.Marshal(map[string]any{
		"hooks": map[string]any{
			"SessionStart": []any{map[string]any{
				"hooks": []any{map[string]any{"type": "command", "command": strings.Join(quoted, " ")}},
			}},
		},
	})
	if err != nil {
		return nil, err
	}
	return []string{"--session-id", id, "--settings", string(settings)}, nil
}

func (claudeAdapter) Sessions(_ context.Context, rec *Record) ([]Session, error) {
	events, err := ReadEvents(rec.BindingPath())
	if err != nil {
		return nil, err
	}
	paths := map[string]string{}
	var order []string
	for _, event := range events {
		_, seen := paths[event.SessionID]
		// /clear starts a new conversation inside this launch; other sources
		// such as /resume may open a conversation created elsewhere.
		if event.SessionID != rec.ExpectedID && !seen && event.Source != "clear" {
			return nil, fmt.Errorf("the agent switched to Claude Code session %s (%s), which this launch did not create; archive or close it yourself", event.SessionID, event.Source)
		}
		if _, ok := paths[event.SessionID]; !ok {
			order = append(order, event.SessionID)
		}
		if event.Transcript != "" {
			paths[event.SessionID] = event.Transcript
		} else if paths[event.SessionID] == "" {
			paths[event.SessionID] = "-"
		}
	}
	if _, ok := paths[rec.ExpectedID]; !ok && rec.ExpectedID != "" {
		// Hooks can be disabled by settings. The UUID was chosen for this
		// launch, so its transcript can be found by name instead.
		order = append([]string{rec.ExpectedID}, order...)
		paths[rec.ExpectedID] = "-"
	}
	var sessions []Session
	for _, id := range order {
		path := paths[id]
		if path == "-" || path == "" {
			path = findClaudeTranscript(id)
		}
		if path == "" {
			if id == rec.ExpectedID {
				return nil, fmt.Errorf("no transcript was saved for Claude Code session %s", id)
			}
			continue // a cleared session that never received a message
		}
		if _, err := os.Stat(path); err != nil {
			if id != rec.ExpectedID && errors.Is(err, os.ErrNotExist) {
				continue
			}
			if s := rec.Session(id); s != nil && s.Archive != nil {
				sessions = append(sessions, *s)
				continue
			}
			return nil, fmt.Errorf("read transcript of Claude Code session %s: %w", id, err)
		}
		sessions = append(sessions, Session{ID: id, Source: path})
	}
	return sessions, nil
}

func claudeConfigDir() string {
	if dir := os.Getenv("CLAUDE_CONFIG_DIR"); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".claude")
}

func findClaudeTranscript(id string) string {
	dir := claudeConfigDir()
	if dir == "" {
		return ""
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "projects", "*", id+".jsonl"))
	if len(matches) != 1 {
		return ""
	}
	return matches[0]
}

func (claudeAdapter) Archive(_ context.Context, rec *Record, s Session) (Archive, error) {
	if s.Source == "" {
		return Archive{}, errors.New("transcript path is unknown")
	}
	dir := filepath.Join(rec.Dir(), "claude")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return Archive{}, err
	}
	dst := filepath.Join(dir, s.ID+".jsonl")
	data, err := os.ReadFile(s.Source)
	if err != nil {
		return Archive{}, err
	}
	if err := verifyClaudeTranscript(data, s.ID); err != nil {
		return Archive{}, fmt.Errorf("%s: %w", s.Source, err)
	}
	if err := writeFileAtomic(dst, data); err != nil {
		return Archive{}, err
	}
	copied, err := os.ReadFile(dst)
	if err != nil {
		return Archive{}, err
	}
	if sha256.Sum256(copied) != sha256.Sum256(data) {
		return Archive{}, fmt.Errorf("copy of %s does not match the transcript", s.Source)
	}
	return Archive{Kind: KindExport, Location: dst, ArchivedAt: time.Now().UTC()}, nil
}

// verifyClaudeTranscript checks that a transcript belongs to the session: at
// least one entry names it, and no entry names another session.
func verifyClaudeTranscript(data []byte, id string) error {
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 64*1024), 64<<20)
	found := false
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var entry struct {
			SessionID string `json:"sessionId"`
		}
		if err := json.Unmarshal(line, &entry); err != nil {
			return fmt.Errorf("transcript is not JSONL: %w", err)
		}
		if entry.SessionID == "" {
			continue
		}
		if entry.SessionID != id {
			return fmt.Errorf("transcript contains session %s, expected %s", entry.SessionID, id)
		}
		found = true
	}
	if err := scanner.Err(); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if !found {
		return fmt.Errorf("transcript does not name session %s", id)
	}
	return nil
}

func (claudeAdapter) Resume(rec *Record, s Session, _ string) [][]string {
	executable := rec.Executable
	if executable == "" {
		executable = "claude"
	}
	return [][]string{{executable, "--resume", s.Archive.Location}}
}

func newUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}
