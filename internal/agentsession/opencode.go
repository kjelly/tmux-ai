package agentsession

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// opencodeAdapter starts OpenCode with a session ID chosen by the launch
// (`--session`, which creates the session when it does not exist), so the
// binding is the ID itself rather than a guess about the newest session.
// Archiving keeps the JSON that `opencode session export` prints, and resuming
// imports it again when the session is no longer in OpenCode's storage.
type opencodeAdapter struct{}

func (opencodeAdapter) Name() string        { return "opencode" }
func (opencodeAdapter) ExitCommand() string { return "/exit" }

func (opencodeAdapter) LaunchArgs(rec *Record, _ []string) ([]string, error) {
	id, err := newOpencodeSessionID()
	if err != nil {
		return nil, err
	}
	rec.ExpectedID = id
	return []string{"--session", id}, nil
}

// newOpencodeSessionID returns an ID that OpenCode accepts: it must start
// with "ses".
func newOpencodeSessionID() (string, error) {
	const alphabet = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	var b [26]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	id := make([]byte, len(b))
	for i, v := range b {
		id[i] = alphabet[int(v)%len(alphabet)]
	}
	return "ses_" + string(id), nil
}

func opencodeExecutable(rec *Record) string {
	if rec.Executable != "" {
		return rec.Executable
	}
	return "opencode"
}

// opencodeExport asks OpenCode for the native JSON of a session.
func opencodeExport(ctx context.Context, rec *Record, id string) ([]byte, error) {
	// Stdout goes to a file, not a pipe: OpenCode truncates large exports
	// written to a pipe (anomalyco/opencode#57266), which would make long
	// sessions fail JSON verification.
	tmp, err := os.CreateTemp("", "tmux-ai-opencode-export-*.json")
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	cmd := rec.nativeCommand(ctx, opencodeExecutable(rec), "session", "export", id)
	var stderr strings.Builder
	cmd.Stdout = tmp
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("opencode session export: %w", ctx.Err())
		}
		return nil, fmt.Errorf("opencode session export %s: %w: %s", id, err, strings.TrimSpace(stderr.String()))
	}
	out, err := os.ReadFile(tmp.Name())
	if err != nil {
		return nil, err
	}
	if err := verifyOpencodeExport(out, id); err != nil {
		return nil, err
	}
	return out, nil
}

// verifyOpencodeExport checks that an export is the session's own JSON.
func verifyOpencodeExport(data []byte, id string) error {
	var export struct {
		Info struct {
			ID string `json:"id"`
		} `json:"info"`
	}
	if err := json.Unmarshal(data, &export); err != nil {
		return fmt.Errorf("the OpenCode export is not JSON: %w", err)
	}
	if export.Info.ID != id {
		return fmt.Errorf("the OpenCode export is for session %q, expected %s", export.Info.ID, id)
	}
	return nil
}

func (opencodeAdapter) Sessions(ctx context.Context, rec *Record) ([]Session, error) {
	if rec.ExpectedID == "" {
		return nil, errors.New("the launch did not record an OpenCode session ID")
	}
	// An earlier attempt may have archived it before the session left
	// OpenCode's storage.
	if s := rec.Session(rec.ExpectedID); s != nil && s.Archive != nil {
		if _, err := os.Stat(s.Archive.Location); err == nil {
			return []Session{*s}, nil
		}
		// The recorded archive file is gone: drop the stale metadata so
		// ArchiveAll exports again instead of trusting a missing file.
		s.Archive = nil
	}
	if _, err := opencodeExport(ctx, rec, rec.ExpectedID); err != nil {
		if strings.Contains(err.Error(), "not found") {
			return nil, fmt.Errorf("OpenCode saved no session %s for this launch", rec.ExpectedID)
		}
		return nil, err
	}
	return []Session{{ID: rec.ExpectedID}}, nil
}

func (opencodeAdapter) Archive(ctx context.Context, rec *Record, s Session) (Archive, error) {
	data, err := opencodeExport(ctx, rec, s.ID)
	if err != nil {
		return Archive{}, err
	}
	dir := filepath.Join(rec.Dir(), "opencode")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return Archive{}, err
	}
	dst := filepath.Join(dir, s.ID+".json")
	if err := writeFileAtomic(dst, data); err != nil {
		return Archive{}, err
	}
	copied, err := os.ReadFile(dst)
	if err != nil {
		return Archive{}, err
	}
	if err := verifyOpencodeExport(copied, s.ID); err != nil || string(copied) != string(data) {
		return Archive{}, fmt.Errorf("the saved copy %s does not match the export", dst)
	}
	return Archive{Kind: KindExport, Location: dst, ArchivedAt: time.Now().UTC()}, nil
}

// Resume imports the archive and opens the session. Importing a session that
// OpenCode still has is a no-op that reports "Session already exists".
func (opencodeAdapter) Resume(rec *Record, s Session, dir string) [][]string {
	executable := opencodeExecutable(rec)
	return [][]string{
		rec.sessionArgs(false, executable, "session", "import", "--directory", dir, s.Archive.Location),
		rec.sessionArgs(true, executable, "--session", s.ID),
	}
}

// opencodeLastTurn reads the last turn from an exported OpenCode session.
func opencodeLastTurn(path string) (Turn, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Turn{}, err
	}
	var export struct {
		Messages []struct {
			Type    string          `json:"type"`
			Text    string          `json:"text"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(data, &export); err != nil {
		return Turn{}, fmt.Errorf("read %s: %w", path, err)
	}
	var turn Turn
	var assistant []string
	for _, m := range export.Messages {
		switch m.Type {
		case "user":
			if strings.TrimSpace(m.Text) != "" {
				turn.User, assistant = m.Text, nil
			}
		case "assistant":
			if text := texts(m.Content, "text"); text != "" {
				assistant = append(assistant, text)
			}
		}
	}
	if turn.User == "" {
		return Turn{}, fmt.Errorf("no user prompt found in %s", path)
	}
	turn.Assistant = strings.Join(assistant, "\n")
	return turn, nil
}
