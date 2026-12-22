package agentsession

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// piAdapter starts Pi with a session directory private to the launch
// (`--session-dir`) and a session ID chosen by the launch (`--session-id`), so
// the session file is named after the ID instead of being guessed as the
// newest one. Archiving keeps a verified copy of the native JSONL, which
// `pi --session <path>` opens.
type piAdapter struct{}

func (piAdapter) Name() string        { return "pi" }
func (piAdapter) ExitCommand() string { return "/quit" }

func piSessionDir(rec *Record) string { return filepath.Join(rec.Dir(), "pi-sessions") }

func (piAdapter) LaunchArgs(rec *Record, _ []string) ([]string, error) {
	id, err := newUUID()
	if err != nil {
		return nil, err
	}
	dir := piSessionDir(rec)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	rec.ExpectedID = id
	return []string{"--session-dir", dir, "--session-id", id}, nil
}

func piExecutable(rec *Record) string {
	if rec.Executable != "" {
		return rec.Executable
	}
	return "pi"
}

// piHeaderID returns the session ID in the first line of a Pi session file.
func piHeaderID(data []byte) (string, error) {
	line, _, _ := bytes.Cut(data, []byte("\n"))
	var header struct {
		Type string `json:"type"`
		ID   string `json:"id"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(line), &header); err != nil || header.Type != "session" {
		return "", errors.New("the file does not start with a Pi session header")
	}
	return header.ID, nil
}

func verifyPiSession(data []byte, id string) error {
	got, err := piHeaderID(data)
	if err != nil {
		return err
	}
	if got != id {
		return fmt.Errorf("the Pi session file is for session %q, expected %s", got, id)
	}
	return nil
}

// NextPiSession creates a fresh Pi or OMP conversation. Only archived Pi
// launches have a private --session-dir. Record each additional ID before
// dispatch so archive retries can identify it even after the helper exits.
func NextPiSession(sessionDir string) (string, error) {
	id, err := newUUID()
	if err != nil || sessionDir == "" {
		return id, err
	}
	rec := &Record{dir: filepath.Dir(sessionDir)}
	if piSessionDir(rec) != sessionDir {
		return "", fmt.Errorf("unexpected Pi session directory %q", sessionDir)
	}
	return id, appendEvent(rec.BindingPath(), Event{Time: time.Now().UTC(), Event: "pi-task", SessionID: id})
}

var piSessionID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func findPiSession(rec *Record, id string) (string, error) {
	if !piSessionID.MatchString(id) {
		return "", fmt.Errorf("invalid Pi session ID %q", id)
	}
	matches, _ := filepath.Glob(filepath.Join(piSessionDir(rec), "*_"+id+".jsonl"))
	if len(matches) == 0 {
		return "", fmt.Errorf("Pi saved no session %s for this launch", id)
	}
	if len(matches) > 1 {
		return "", fmt.Errorf("found %d Pi session files for %s", len(matches), id)
	}
	return matches[0], nil
}

func (piAdapter) Sessions(_ context.Context, rec *Record) ([]Session, error) {
	if rec.ExpectedID == "" {
		return nil, errors.New("the launch did not record a Pi session ID")
	}
	events, err := ReadEvents(rec.BindingPath())
	if err != nil {
		return nil, err
	}
	ids := []string{rec.ExpectedID}
	for _, event := range events {
		if event.Event == "pi-task" {
			ids = append(ids, event.SessionID)
		}
	}
	var sessions []Session
	var incomplete error
	for _, id := range ids {
		if s := rec.Session(id); s != nil && s.Archive != nil {
			if _, err := os.Stat(s.Archive.Location); err == nil {
				sessions = append(sessions, *s)
				continue
			}
			s.Archive = nil
		}
		path, err := findPiSession(rec, id)
		if err != nil {
			incomplete = errors.Join(incomplete, err)
			continue
		}
		sessions = append(sessions, Session{ID: id, Source: path})
	}
	return sessions, incomplete
}

func (piAdapter) Archive(_ context.Context, rec *Record, s Session) (Archive, error) {
	// Find the file again: the path recorded by an earlier attempt may be stale.
	source, err := findPiSession(rec, s.ID)
	if err != nil {
		return Archive{}, err
	}
	data, err := os.ReadFile(source)
	if err != nil {
		return Archive{}, err
	}
	if err := verifyPiSession(data, s.ID); err != nil {
		return Archive{}, fmt.Errorf("%s: %w", source, err)
	}
	dir := filepath.Join(rec.Dir(), "pi")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return Archive{}, err
	}
	dst := filepath.Join(dir, s.ID+".jsonl")
	if err := writeFileAtomic(dst, data); err != nil {
		return Archive{}, err
	}
	copied, err := os.ReadFile(dst)
	if err != nil {
		return Archive{}, err
	}
	if sha256.Sum256(copied) != sha256.Sum256(data) {
		return Archive{}, fmt.Errorf("copy of %s does not match the session file", source)
	}
	return Archive{Kind: KindExport, Location: dst, ArchivedAt: time.Now().UTC()}, nil
}

// Resume opens the archived file. Pi asks whether to continue in the current
// directory when the session's original working directory no longer exists.
func (piAdapter) Resume(rec *Record, s Session, _ string) [][]string {
	return [][]string{rec.sessionArgs(true, piExecutable(rec), "--session", s.Archive.Location)}
}

// piLastTurn reads the last turn from a Pi session JSONL file.
func piLastTurn(f *os.File, path string) (Turn, error) {
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 64<<20)
	type piEntry struct {
		ID       string `json:"id"`
		ParentID string `json:"parentId"`
		Type     string `json:"type"`
		Message  struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	var entries []piEntry
	for scanner.Scan() {
		var entry piEntry
		if json.Unmarshal(scanner.Bytes(), &entry) == nil {
			entries = append(entries, entry)
		}
	}
	if err := scanner.Err(); err != nil {
		return Turn{}, err
	}
	entries = piActiveBranch(entries, func(e piEntry) (string, string) { return e.ID, e.ParentID })
	var turn Turn
	var assistant []string
	for _, entry := range entries {
		if entry.Type != "message" {
			continue
		}
		switch text := texts(entry.Message.Content, "text"); {
		case text == "":
		case entry.Message.Role == "user":
			turn.User, assistant = text, nil
		case entry.Message.Role == "assistant":
			assistant = append(assistant, text)
		}
	}
	if turn.User == "" {
		return Turn{}, fmt.Errorf("no user prompt found in %s", path)
	}
	turn.Assistant = strings.Join(assistant, "\n")
	return turn, nil
}

// piActiveBranch returns the entries on the path from the session's root to its
// current leaf, in order. Pi stores a tree: /tree moves the leaf to an earlier
// entry and later entries hang off it, so the file's append order also holds
// abandoned branches. The leaf is the last entry written. A file whose entries
// carry no parentId (older format) is returned unchanged.
func piActiveBranch[T any](entries []T, link func(T) (id, parent string)) []T {
	byID := map[string]int{}
	linked := false
	leaf := -1
	for i, e := range entries {
		id, parent := link(e)
		if parent != "" {
			linked = true
		}
		if id != "" {
			byID[id] = i
			leaf = i
		}
	}
	if !linked || leaf < 0 {
		return entries
	}
	var chain []T
	seen := map[int]bool{}
	for i := leaf; !seen[i]; {
		seen[i] = true
		chain = append(chain, entries[i])
		_, parent := link(entries[i])
		next, ok := byID[parent]
		if !ok {
			break
		}
		i = next
	}
	for l, r := 0, len(chain)-1; l < r; l, r = l+1, r-1 {
		chain[l], chain[r] = chain[r], chain[l]
	}
	return chain
}
