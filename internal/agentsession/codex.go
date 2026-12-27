package agentsession

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/llmore/tmux-ai/internal/procgroup"
)

// codexAdapter configures the launched Codex TUI's notifier, which reports
// the thread and turn IDs after each turn. A reported thread belongs to the
// launch only when its rollout was created after the launch, in the launch
// directory, and its first turn ran in the launch.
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
	// ForkedFromID and Source name the thread a forked or sub-agent thread
	// was spawned from. Source is a plain string for ordinary threads.
	ForkedFromID string          `json:"forked_from_id"`
	Source       json.RawMessage `json:"source"`
}

// parents returns the threads this thread was forked or spawned from. Codex
// records no process that created a thread, so a parent link alone does not
// prove the launch created it; see codexRunsContain.
func (m codexSessionMeta) parents() []string {
	var source struct {
		Subagent struct {
			ThreadSpawn struct {
				ParentThreadID string `json:"parent_thread_id"`
			} `json:"thread_spawn"`
		} `json:"subagent"`
	}
	_ = json.Unmarshal(m.Source, &source) // a string source has no parent
	var ids []string
	for _, id := range []string{m.ForkedFromID, source.Subagent.ThreadSpawn.ParentThreadID} {
		if id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

// openCodexRollout opens a rollout, decompressing an archived .zst one.
func openCodexRollout(path string) (io.ReadCloser, error) {
	f, err := os.Open(path)
	if err != nil || !strings.HasSuffix(path, ".zst") {
		return f, err
	}
	d, err := zstd.NewReader(f)
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("read compressed rollout %s: %w", path, err)
	}
	return zstdReader{d, f}, nil
}

type zstdReader struct {
	*zstd.Decoder
	f *os.File
}

func (z zstdReader) Close() error {
	z.Decoder.Close()
	return z.f.Close()
}

func readCodexSessionMeta(path string) (codexSessionMeta, error) {
	f, err := openCodexRollout(path)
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

// codexFirstTurn returns the ID of the first turn saved in a rollout.
func codexFirstTurn(path string) (string, error) {
	f, err := openCodexRollout(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	reader := bufio.NewReaderSize(f, 1<<20)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			var entry struct {
				Type    string `json:"type"`
				Payload struct {
					Type   string `json:"type"`
					TurnID string `json:"turn_id"`
				} `json:"payload"`
			}
			if json.Unmarshal(line, &entry) == nil && entry.Payload.TurnID != "" &&
				(entry.Type == "turn_context" || entry.Type == "event_msg" && entry.Payload.Type == "task_started") {
				return entry.Payload.TurnID, nil
			}
		}
		if errors.Is(err, io.EOF) {
			return "", nil
		}
		if err != nil {
			return "", fmt.Errorf("read %s: %w", path, err)
		}
	}
}

// codexSpawnTurns returns the parent_turn_id of every turn in a rollout that
// has one. Codex records it on the turn an agent starts in a thread it spawned.
// A forked rollout begins with its parent's copied history, so it also holds
// the turns that created its ancestors, but those name turns of strict
// ancestors, never of the thread's own parent. A thread forked by another
// process names none of the launch's turns.
func codexSpawnTurns(path string) (map[string]bool, error) {
	f, err := openCodexRollout(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	spawned := map[string]bool{}
	reader := bufio.NewReaderSize(f, 1<<20)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			var entry struct {
				Type    string `json:"type"`
				Payload struct {
					Type        string `json:"type"`
					Attribution struct {
						ParentTurnID string `json:"parent_turn_id"`
					} `json:"turn_attribution"`
				} `json:"payload"`
			}
			if json.Unmarshal(line, &entry) == nil && entry.Type == "event_msg" &&
				entry.Payload.Type == "task_started" && entry.Payload.Attribution.ParentTurnID != "" {
				spawned[entry.Payload.Attribution.ParentTurnID] = true
			}
		}
		if errors.Is(err, io.EOF) {
			return spawned, nil
		}
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", path, err)
		}
	}
}

// verifyCodexLaunch checks that a rollout was created in this launch's
// directory after the launch started, and returns its metadata. Another Codex
// session created in the same directory after the launch passes these checks.
func verifyCodexLaunch(rec *Record, id, path string) (codexSessionMeta, error) {
	meta, err := readCodexSessionMeta(path)
	if err != nil {
		return meta, err
	}
	if meta.ID != id {
		return meta, fmt.Errorf("%s belongs to thread %s, expected %s", path, meta.ID, id)
	}
	// Rollout timestamps have millisecond precision; the launch time is
	// recorded before tmux starts the agent.
	if meta.Timestamp.Before(rec.StartedAt.Add(-time.Second)) {
		return meta, fmt.Errorf("the agent opened Codex thread %s, created at %s before this launch; archive or close it yourself", id, meta.Timestamp.Format(time.RFC3339))
	}
	if !samePath(meta.Cwd, rec.WorkDir) {
		return meta, fmt.Errorf("Codex thread %s runs in %q, not in the launch directory %q", id, meta.Cwd, rec.WorkDir)
	}
	return meta, nil
}

// codexCandidate is a thread the launch reported, with what decides whether
// the launch owns it.
type candidate struct {
	session Session
	parents []string
	first   string
	// spawnedBy holds the turns its rollout names as spawning a turn in it.
	spawnedBy map[string]bool
	created   time.Time
	owned     bool
	// unreported marks a launch's root thread that the launch never reported:
	// the notifier fires when a turn completes, and the agent exited before
	// the root turn did. Its turns have no completion time to bound a child.
	unreported bool
	// blind is why an archived thread's parents could not be read on a launch
	// that never saved its thread list.
	blind error
}

func (codexAdapter) Sessions(_ context.Context, rec *Record) ([]Session, error) {
	events, err := ReadEvents(rec.BindingPath())
	if err != nil {
		return nil, err
	}
	// turns holds, per thread, the turns the launch reported and when.
	turns := map[string]map[string]time.Time{}
	for _, event := range events {
		if turns[event.SessionID] == nil {
			turns[event.SessionID] = map[string]time.Time{}
		}
		if event.TurnID != "" {
			turns[event.SessionID][event.TurnID] = event.Time
		}
	}
	seen := map[string]bool{}
	var candidates []*candidate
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
		var path string
		switch {
		case active != "":
			path = active
		case archived != "":
			// An earlier attempt may have archived it before saving the record.
			if s := rec.Session(id); s != nil {
				c := &candidate{session: *s, owned: true}
				// Keep its parent links, so a retry still finds an unreported
				// root the earlier attempt left unarchived. A launch that saved
				// its thread list needs none; otherwise unreadable links are an
				// error the caller reports after archiving what is certain.
				if err := codexArchivedLinks(archived, c); err != nil && !rec.SessionsComplete {
					c.blind = fmt.Errorf("archived Codex thread %s cannot be read to find its parent, and this launch did not save its full thread list: %w", id, err)
				}
				candidates = append(candidates, c)
				continue
			}
			if strings.HasSuffix(archived, ".zst") {
				return nil, fmt.Errorf("Codex thread %s is already archived at %s and was not archived by this launch", id, archived)
			}
			path = archived
		default:
			// Codex also reports internal threads, such as title generation
			// or a temporary auto-review session, that it never saves. They
			// have nothing to archive.
			continue
		}
		meta, err := verifyCodexLaunch(rec, id, path)
		if err != nil {
			return nil, err
		}
		first, err := codexFirstTurn(path)
		if err != nil {
			return nil, err
		}
		c := &candidate{
			session: Session{ID: id, Source: path},
			created: meta.Timestamp,
			parents: meta.parents(),
			first:   first,
			owned:   first != "" && !turns[id][first].IsZero(),
		}
		if !c.owned && len(c.parents) > 0 {
			if c.spawnedBy, err = codexSpawnTurns(path); err != nil {
				return nil, err
			}
		}
		candidates = append(candidates, c)
	}
	// The notifier reports a turn only when it completes. A sub-agent's turn
	// can complete, and be reported, while the root turn that spawned it never
	// does, so the root thread is absent from the launch's reports.
	for _, c := range candidates {
		if c.spawnedBy == nil {
			continue
		}
		for _, parent := range c.parents {
			if seen[parent] {
				continue
			}
			p, err := codexUnreportedRoot(rec, parent, c)
			if err != nil {
				return nil, err
			}
			if p != nil {
				seen[parent] = true
				candidates = append(candidates, p)
				break
			}
		}
	}
	// A thread that the launch's thread forked or spawned as a sub-agent
	// belongs to the launch, even though its first turn ran under the parent.
	byID := map[string]*candidate{}
	for _, c := range candidates {
		byID[c.session.ID] = c
	}
	owned := map[string]bool{}
	for _, c := range candidates {
		if c.owned {
			owned[c.session.ID] = true
		}
	}
	for changed := true; changed; {
		changed = false
		for _, c := range candidates {
			if c.owned {
				continue
			}
			for _, parent := range c.parents {
				// The thread's own creation turn must be a launch turn of the
				// parent, and the thread must have been created while it ran.
				// Copied parent history never names a turn of the parent.
				if owned[parent] && codexCreatedDuringLaunchTurn(byID[parent], c, turns[parent]) {
					c.owned, changed = true, true
					owned[c.session.ID] = true
					break
				}
			}
		}
	}
	var sessions []Session
	var blind error
	for _, c := range candidates {
		if !c.owned {
			return nil, fmt.Errorf("the agent opened Codex thread %s, whose first turn was not run by this launch; archive or close it yourself", c.session.ID)
		}
		sessions = append(sessions, c.session)
		if blind == nil {
			blind = c.blind
		}
	}
	// With blind set, sessions holds only the threads the launch's own
	// evidence accounts for; the caller archives them and still reports it.
	return sessions, blind
}

func (codexAdapter) Archive(ctx context.Context, rec *Record, s Session) (Archive, error) {
	active, archived, err := codexRollouts(s.ID)
	if err != nil {
		return Archive{}, err
	}
	if active != "" {
		cmd := exec.CommandContext(ctx, codexExecutable(rec), "archive", s.ID)
		procgroup.Isolate(cmd)
		out, err := cmd.CombinedOutput()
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

// codexRunSlack absorbs clock and timestamp rounding between Codex and the
// launch's hook.
const codexRunSlack = time.Second

// codexCreatedDuringLaunchTurn reports whether a child thread names a turn the
// launch ran in its parent as its creation turn, and was created while that
// turn was running: after the turn started in the parent's rollout and before
// the launch's report of its completion.
//
// Known limit: Codex does not record which process created a thread, so a fork
// made by another Codex process during such a turn and resumed in this launch
// is indistinguishable and is archived with the launch.
func codexCreatedDuringLaunchTurn(parent, child *candidate, reported map[string]time.Time) bool {
	for turn := range child.spawnedBy {
		end := reported[turn]
		if end.IsZero() && !parent.unreported {
			continue
		}
		start, err := codexTurnStart(parent.session.Source, turn)
		if err != nil || start.IsZero() {
			continue
		}
		if !child.created.Before(start.Add(-codexRunSlack)) && (end.IsZero() || !child.created.After(end.Add(codexRunSlack))) {
			return true
		}
	}
	return false
}

// codexUnreportedRoot returns the launch's root thread when a reported child
// names it as its parent although the launch never reported that thread. The
// child's turn was reported by this launch's notifier, so the child ran in this
// launch, and a sub-agent runs in its spawner's process. The parent counts only
// when it is a top-level thread created after the launch started in the launch
// directory, and the turn the child names as its creation turn started in the
// parent after the launch began. It returns nil when any of that fails, which
// leaves the child unowned and the archive refused.
//
// Known limit: Codex records no creating process, so a top-level thread that
// another process created in the launch directory after the launch started, and
// whose sub-agent the launch resumed, is indistinguishable.
func codexArchivedLinks(path string, c *candidate) error {
	meta, err := readCodexSessionMeta(path)
	if err != nil {
		return err
	}
	c.created, c.parents = meta.Timestamp, meta.parents()
	if len(c.parents) == 0 {
		return nil
	}
	if c.first, err = codexFirstTurn(path); err != nil {
		return err
	}
	c.spawnedBy, err = codexSpawnTurns(path)
	return err
}

func codexUnreportedRoot(rec *Record, id string, child *candidate) (*candidate, error) {
	active, _, err := codexRollouts(id)
	if err != nil || active == "" {
		return nil, err
	}
	meta, err := verifyCodexLaunch(rec, id, active)
	if err != nil || len(meta.parents()) > 0 {
		return nil, nil // not a thread of this launch; the child stays unowned
	}
	p := &candidate{session: Session{ID: id, Source: active}, created: meta.Timestamp, owned: true, unreported: true}
	for turn := range child.spawnedBy {
		start, err := codexTurnStart(active, turn)
		if err != nil {
			return nil, err
		}
		if !start.IsZero() && !start.Before(rec.StartedAt.Add(-codexRunSlack)) {
			return p, nil
		}
	}
	return nil, nil
}

// codexTurnStart returns when a turn started, per its task_started line.
func codexTurnStart(path, turn string) (time.Time, error) {
	_, start, err := codexTurn(path, turn)
	return start, err
}

// An empty target selects the latest turn, including an unfinished one.
func codexTurn(path, turn string) (string, time.Time, error) {
	var latest string
	var started time.Time
	f, err := os.Open(path)
	if err != nil {
		return "", time.Time{}, err
	}
	defer f.Close()
	reader := bufio.NewReaderSize(f, 1<<20)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			var entry struct {
				Timestamp time.Time `json:"timestamp"`
				Type      string    `json:"type"`
				Payload   struct {
					Type   string `json:"type"`
					TurnID string `json:"turn_id"`
				} `json:"payload"`
			}
			if json.Unmarshal(line, &entry) == nil && entry.Type == "event_msg" &&
				entry.Payload.Type == "task_started" {
				latest, started = entry.Payload.TurnID, entry.Timestamp
				if turn != "" && latest == turn {
					return latest, started, nil
				}
			}
		}
		if errors.Is(err, io.EOF) {
			if turn != "" {
				return "", time.Time{}, nil
			}
			return latest, started, nil
		}
		if err != nil {
			return "", time.Time{}, fmt.Errorf("read %s: %w", path, err)
		}
	}
}

// CodexTurnComplete checks the latest turn of a saved CLI thread. Internal
// notifications and completed child turns can precede the main reply.
func CodexTurnComplete(rec *Record) (bool, error) {
	events, err := ReadEvents(rec.BindingPath())
	if err != nil {
		return false, err
	}
	seen := map[string]bool{}
	for i := len(events) - 1; i >= 0; i-- {
		e := events[i]
		if e.Event != "agent-turn-complete" || e.TurnID == "" || e.Time.Before(rec.DispatchedAt) || seen[e.SessionID] {
			continue
		}
		seen[e.SessionID] = true
		path, _, err := codexRollouts(e.SessionID)
		if err != nil {
			return false, err
		}
		if path == "" {
			continue
		}
		meta, err := verifyCodexLaunch(rec, e.SessionID, path)
		if err != nil {
			return false, err
		}
		if len(meta.parents()) != 0 || string(meta.Source) != `"cli"` {
			continue
		}
		first, err := codexFirstTurn(path)
		if err != nil {
			return false, err
		}
		owned := false
		for _, event := range events {
			if event.SessionID == e.SessionID && event.Event == "agent-turn-complete" && event.TurnID == first {
				owned = true
				break
			}
		}
		if !owned {
			return false, nil
		}
		latest, started, err := codexTurn(path, "")
		return latest == e.TurnID && !started.Before(rec.DispatchedAt.Truncate(time.Millisecond)), err
	}
	return false, nil
}
