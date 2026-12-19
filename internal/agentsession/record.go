// Package agentsession binds coding agents launched by tmux-ai to their native
// conversations, and archives those conversations once a task is finished.
//
// The local index only keeps identifiers and locations. Conversations stay in
// each agent's native storage, or in a native export copied next to the index.
package agentsession

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

const recordVersion = 1

// Status is the archive state of one launch.
type Status string

const (
	// StatusRunning means the agent was launched and has not been archived.
	StatusRunning Status = "running"
	// StatusArchived means every session bound to the launch is archived.
	StatusArchived Status = "archived"
	// StatusFailed means the last archive attempt failed; see Record.Error.
	StatusFailed Status = "failed"
)

// Archive kinds. Native archives use the agent's own archive feature; exports
// are native-format copies that the agent can open again.
const (
	KindNative = "native archive"
	KindExport = "export backup"
)

// Archive locates one archived conversation.
type Archive struct {
	Kind       string    `json:"kind"`
	Location   string    `json:"location"`
	ArchivedAt time.Time `json:"archived_at"`
}

// Session is one native conversation bound to a launch.
type Session struct {
	ID      string   `json:"id"`
	Source  string   `json:"source,omitempty"`
	Archive *Archive `json:"archive,omitempty"`
}

// Record is the index entry for one agent launch.
type Record struct {
	Version       int       `json:"version"`
	ID            string    `json:"id"`
	Agent         string    `json:"agent,omitempty"`
	AgentVersion  string    `json:"agent_version,omitempty"`
	Unsupported   string    `json:"unsupported,omitempty"`
	Program       string    `json:"program"`
	Executable    string    `json:"executable,omitempty"`
	ExpectedID    string    `json:"expected_id,omitempty"`
	WorkDir       string    `json:"workdir"`
	OwnedCheckout bool      `json:"owned_checkout,omitempty"`
	Task          string    `json:"task"`
	TmuxSession   string    `json:"tmux_session,omitempty"`
	TmuxSocket    string    `json:"tmux_socket,omitempty"`
	TmuxStarted   string    `json:"tmux_started,omitempty"`
	Pane          string    `json:"pane,omitempty"`
	RunnerPID     int       `json:"runner_pid,omitempty"`
	StartedAt     time.Time `json:"started_at"`
	DispatchedAt  time.Time `json:"dispatched_at,omitempty"`
	UpdatedAt     time.Time `json:"updated_at"`
	Status        Status    `json:"status"`
	Error         string    `json:"error,omitempty"`
	Sessions      []Session `json:"sessions,omitempty"`
	// SessionsComplete means Sessions holds every thread the launch verifiably
	// created, saved before the first archive, so a retry needs no discovery
	// from archived rollouts.
	SessionsComplete bool `json:"sessions_complete,omitempty"`

	// JobID, Item and Phase tie the launch to the loop server job item it
	// worked for, so the task projection can list its attempts. They stay
	// empty for a launch that no server job started.
	JobID string `json:"job_id,omitempty"`
	Item  int    `json:"item,omitempty"`
	Phase string `json:"phase,omitempty"`

	dir string
}

var recordID = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}-[0-9a-f]{8}$`)

// Root returns the directory that holds the launch index.
func Root() (string, error) {
	root := os.Getenv("XDG_STATE_HOME")
	if root == "" || !filepath.IsAbs(root) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		root = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(root, "tmux-ai", "agent-sessions"), nil
}

// Create writes a new running record for an agent launch.
func Create(program, workdir, task string) (*Record, error) {
	root, err := Root()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	var suffix [4]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	rec := &Record{
		Version: recordVersion, ID: fmt.Sprintf("%s-%x", now.Format("20060102T150405"), suffix),
		Program: program, WorkDir: workdir, Task: task, RunnerPID: os.Getpid(),
		StartedAt: now, Status: StatusRunning,
	}
	rec.dir = filepath.Join(root, rec.ID)
	if err := os.Mkdir(rec.dir, 0o700); err != nil {
		return nil, err
	}
	return rec, rec.Save()
}

// Load reads the record with the given launch ID.
func Load(id string) (*Record, error) {
	if !recordID.MatchString(id) {
		return nil, fmt.Errorf("invalid launch ID %q", id)
	}
	root, err := Root()
	if err != nil {
		return nil, err
	}
	return load(filepath.Join(root, id))
}

func load(dir string) (*Record, error) {
	data, err := os.ReadFile(filepath.Join(dir, "record.json"))
	if err != nil {
		return nil, err
	}
	var rec Record
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, fmt.Errorf("read %s: %w", filepath.Join(dir, "record.json"), err)
	}
	if rec.Version != recordVersion || rec.ID != filepath.Base(dir) {
		return nil, fmt.Errorf("unsupported launch record in %s", dir)
	}
	rec.dir = dir
	return &rec, nil
}

// List returns every readable record, newest first. Launch directories
// without a readable record are skipped; use ListAll to account for them.
func List() ([]*Record, error) {
	records, _, err := scan()
	return records, err
}

// ListAll returns every record, newest first. It fails when a launch
// directory has no readable record, for example one that is damaged or still
// being created, so that a caller deciding for every launch misses none.
func ListAll() ([]*Record, error) {
	records, unreadable, err := scan()
	if err != nil {
		return nil, err
	}
	if len(unreadable) > 0 {
		return nil, fmt.Errorf("cannot read launch record %s", strings.Join(unreadable, "; "))
	}
	return records, nil
}

func scan() (records []*Record, unreadable []string, err error) {
	root, err := Root()
	if err != nil {
		return nil, nil, err
	}
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	for _, entry := range entries {
		if !recordID.MatchString(entry.Name()) {
			continue
		}
		if !entry.IsDir() {
			unreadable = append(unreadable, fmt.Sprintf("%s: not a directory", entry.Name()))
			continue
		}
		rec, err := load(filepath.Join(root, entry.Name()))
		if err != nil {
			unreadable = append(unreadable, fmt.Sprintf("%s: %v", entry.Name(), err))
			continue
		}
		records = append(records, rec)
	}
	sort.Slice(records, func(i, j int) bool { return records[i].ID > records[j].ID })
	return records, unreadable, nil
}

// Dir is the record's private directory.
func (r *Record) Dir() string { return r.dir }

// BindingPath is where the agent's hook or notifier reports session IDs.
func (r *Record) BindingPath() string { return filepath.Join(r.dir, "binding.jsonl") }

// Save atomically rewrites the record.
func (r *Record) Save() error {
	r.UpdatedAt = time.Now().UTC()
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(r.dir, "record.json"), append(data, '\n'))
}

// Session returns the bound session with the given native ID.
func (r *Record) Session(id string) *Session {
	for i := range r.Sessions {
		if r.Sessions[i].ID == id {
			return &r.Sessions[i]
		}
	}
	return nil
}

// Fail records a failed archive attempt.
func (r *Record) Fail(err error) error {
	r.Status, r.Error = StatusFailed, err.Error()
	return r.Save()
}

// Label names the launch in reports.
func (r *Record) Label() string {
	if r.Agent == "" {
		return fmt.Sprintf("%s (launch %s)", r.Task, r.ID)
	}
	return fmt.Sprintf("%s, %s (launch %s)", r.Task, r.Agent, r.ID)
}

func writeFileAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}
