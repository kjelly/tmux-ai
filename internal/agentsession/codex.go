package agentsession

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// codexAdapter configures the launched Codex TUI's notifier, which reports
// the thread ID after each turn. A reported thread belongs to the launch only
// when its rollout was created after the launch, in the launch directory.
// Codex archives threads natively with `codex archive`.
type codexAdapter struct{}

func (codexAdapter) Name() string        { return "codex" }
func (codexAdapter) ExitCommand() string { return "/exit" }

func (codexAdapter) LaunchArgs(_ *Record, recorder []string) ([]string, error) {
	quoted := make([]string, len(recorder))
	for i, arg := range recorder {
		quoted[i] = tomlString(arg)
	}
	return []string{"-c", "notify=[" + strings.Join(quoted, ",") + "]"}, nil
}

func tomlString(value string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range value {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\u%04X`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func codexHome() string {
	if dir := os.Getenv("CODEX_HOME"); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".codex")
}

// codexRollouts finds the active and archived rollout files of a thread.
func codexRollouts(id string) (active, archived string, err error) {
	home := codexHome()
	if home == "" {
		return "", "", errors.New("cannot locate CODEX_HOME")
	}
	name := "rollout-*-" + id + ".jsonl"
	if matches, _ := filepath.Glob(filepath.Join(home, "sessions", "*", "*", "*", name)); len(matches) > 0 {
		active = matches[0]
	}
	for _, pattern := range []string{name, name + ".zst"} {
		if matches, _ := filepath.Glob(filepath.Join(home, "archived_sessions", pattern)); len(matches) > 0 {
			archived = matches[0]
			break
		}
	}
	return active, archived, nil
}

type codexSessionMeta struct {
	ID        string    `json:"id"`
	Timestamp time.Time `json:"timestamp"`
	Cwd       string    `json:"cwd"`
}

func readCodexSessionMeta(path string) (codexSessionMeta, error) {
	f, err := os.Open(path)
	if err != nil {
		return codexSessionMeta{}, err
	}
	defer f.Close()
	reader := bufio.NewReaderSize(f, 1<<20)
	line, err := reader.ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return codexSessionMeta{}, fmt.Errorf("read %s: %w", path, err)
	}
	var entry struct {
		Type    string           `json:"type"`
		Payload codexSessionMeta `json:"payload"`
	}
	if err := json.Unmarshal(line, &entry); err != nil || entry.Type != "session_meta" {
		return codexSessionMeta{}, fmt.Errorf("%s does not start with session metadata", path)
	}
	return entry.Payload, nil
}

func samePath(a, b string) bool {
	if resolved, err := filepath.EvalSymlinks(a); err == nil {
		a = resolved
	}
	if resolved, err := filepath.EvalSymlinks(b); err == nil {
		b = resolved
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

// verifyCodexOwner checks that a rollout was created by this launch.
func verifyCodexOwner(rec *Record, id, path string) error {
	meta, err := readCodexSessionMeta(path)
	if err != nil {
		return err
	}
	if meta.ID != id {
		return fmt.Errorf("%s belongs to thread %s, expected %s", path, meta.ID, id)
	}
	// Rollout timestamps have millisecond precision; the launch time is
	// recorded before tmux starts the agent.
	if meta.Timestamp.Before(rec.StartedAt.Add(-time.Second)) {
		return fmt.Errorf("the agent opened Codex thread %s, created at %s before this launch; archive or close it yourself", id, meta.Timestamp.Format(time.RFC3339))
	}
	if !samePath(meta.Cwd, rec.WorkDir) {
		return fmt.Errorf("Codex thread %s runs in %q, not in the launch directory %q", id, meta.Cwd, rec.WorkDir)
	}
	return nil
}

func (codexAdapter) Sessions(_ context.Context, rec *Record) ([]Session, error) {
	events, err := ReadEvents(rec.BindingPath())
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var sessions []Session
	for _, event := range events {
		id := event.SessionID
		if seen[id] {
			continue
		}
		seen[id] = true
		active, archived, err := codexRollouts(id)
		if err != nil {
			return nil, err
		}
		switch {
		case active != "":
			if err := verifyCodexOwner(rec, id, active); err != nil {
				return nil, err
			}
			sessions = append(sessions, Session{ID: id, Source: active})
		case archived != "":
			// An earlier attempt may have archived it before saving the record.
			if s := rec.Session(id); s != nil {
				sessions = append(sessions, *s)
				continue
			}
			if strings.HasSuffix(archived, ".zst") {
				return nil, fmt.Errorf("Codex thread %s is already archived at %s and was not archived by this launch", id, archived)
			}
			if err := verifyCodexOwner(rec, id, archived); err != nil {
				return nil, err
			}
			sessions = append(sessions, Session{ID: id, Source: archived})
		default:
			// Codex also reports internal threads, such as title generation,
			// that it never saves. They have nothing to archive.
		}
	}
	return sessions, nil
}

func (codexAdapter) Archive(ctx context.Context, rec *Record, s Session) (Archive, error) {
	active, archived, err := codexRollouts(s.ID)
	if err != nil {
		return Archive{}, err
	}
	if active != "" {
		out, err := exec.CommandContext(ctx, codexExecutable(rec), "archive", s.ID).CombinedOutput()
		if err != nil {
			if ctx.Err() != nil {
				return Archive{}, fmt.Errorf("codex archive: %w", ctx.Err())
			}
			return Archive{}, fmt.Errorf("codex archive: %w: %s", err, strings.TrimSpace(string(out)))
		}
		if active, archived, err = codexRollouts(s.ID); err != nil {
			return Archive{}, err
		}
	}
	if active != "" || archived == "" {
		return Archive{}, fmt.Errorf("Codex did not move thread %s to its archived sessions", s.ID)
	}
	return Archive{Kind: KindNative, Location: archived, ArchivedAt: time.Now().UTC()}, nil
}

func codexExecutable(rec *Record) string {
	if rec.Executable != "" {
		return rec.Executable
	}
	return "codex"
}

func (codexAdapter) Resume(rec *Record, s Session, dir string) [][]string {
	executable := codexExecutable(rec)
	resume := []string{executable, "resume", s.ID, "-C", dir}
	if active, _, _ := codexRollouts(s.ID); active != "" {
		return [][]string{resume} // already unarchived
	}
	return [][]string{{executable, "unarchive", s.ID}, resume}
}
