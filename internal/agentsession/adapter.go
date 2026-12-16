package agentsession

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Adapter connects one kind of coding agent to the shared archive flow.
// Third-party agents can join by calling Register from an init function.
type Adapter interface {
	// Name is the agent name stored in records.
	Name() string
	// LaunchArgs returns options appended to the agent command so that the
	// launched agent uses, or reports, sessions bound to rec. recorder is the
	// argv of a command that appends a hook or notifier payload to
	// rec.BindingPath(): it reads the payload from its last argument, or from
	// standard input when there is none.
	LaunchArgs(rec *Record, recorder []string) ([]string, error)
	// ExitCommand is typed into the agent's prompt to end it before archiving.
	ExitCommand() string
	// Sessions returns the native sessions that this launch verifiably created.
	Sessions(ctx context.Context, rec *Record) ([]Session, error)
	// Archive archives one session. It reuses an archive that already exists.
	Archive(ctx context.Context, rec *Record, s Session) (Archive, error)
	// Resume returns the native commands, run in order from dir, that reopen
	// an archived session.
	Resume(rec *Record, s Session, dir string) [][]string
}

var (
	registryMu sync.RWMutex
	registry   = map[string]Adapter{}
)

// Register makes an adapter available by its name. The executable name in a
// launch command selects the adapter.
func Register(adapter Adapter) {
	registryMu.Lock()
	defer registryMu.Unlock()
	registry[adapter.Name()] = adapter
}

// Lookup returns the adapter registered under name.
func Lookup(name string) Adapter {
	registryMu.RLock()
	defer registryMu.RUnlock()
	return registry[name]
}

func init() {
	Register(claudeAdapter{})
	Register(codexAdapter{})
	Register(opencodeAdapter{})
	Register(piAdapter{})
}

// Detect returns the adapter for a launch command and the executable it runs.
// When no adapter applies, it explains why.
func Detect(program string) (adapter Adapter, executable string, reason string) {
	program = strings.TrimSpace(program)
	if path, err := exec.LookPath(program); err == nil {
		// A literal executable path, possibly containing spaces.
		executable = path
	} else {
		if strings.ContainsAny(program, "'\"\\;|&<>()`$*?[]{}#~\n") {
			return nil, "", fmt.Sprintf("launch command %q uses shell syntax, so tmux-ai cannot add session options to it", program)
		}
		fields := strings.Fields(program)
		for len(fields) > 0 && (fields[0] == "env" || strings.Contains(fields[0], "=")) {
			fields = fields[1:]
		}
		if len(fields) == 0 {
			return nil, "", fmt.Sprintf("launch command %q names no executable", program)
		}
		executable = fields[0]
	}
	name := filepath.Base(executable)
	if resolved, err := exec.LookPath(executable); err == nil {
		if target, err := filepath.EvalSymlinks(resolved); err == nil && Lookup(name) == nil {
			name = filepath.Base(target)
		}
	}
	if adapter = Lookup(name); adapter == nil {
		return nil, executable, fmt.Sprintf("no session adapter for %q (supported: %s)", name, strings.Join(Supported(), ", "))
	}
	return adapter, executable, ""
}

// Supported lists the registered agent names.
func Supported() []string {
	registryMu.RLock()
	defer registryMu.RUnlock()
	names := make([]string, 0, len(registry))
	for name := range registry {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// AgentVersion asks the agent executable for its version.
func AgentVersion(ctx context.Context, executable string) string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, executable, "--version").Output()
	if err != nil {
		return ""
	}
	line, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	return strings.TrimSpace(line)
}

// Prepare binds a new record to the adapter and returns the extra launch
// arguments. The binding file is created here so that the recorder only ever
// appends to a file the runner made.
func Prepare(ctx context.Context, rec *Record, adapter Adapter, executable string, recorder []string) ([]string, error) {
	rec.Agent, rec.Executable = adapter.Name(), executable
	rec.AgentVersion = AgentVersion(ctx, executable)
	f, err := os.OpenFile(rec.BindingPath(), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	args, err := adapter.LaunchArgs(rec, recorder)
	if err != nil {
		return nil, err
	}
	return args, rec.Save()
}

// ArchiveAll archives every session the launch verifiably created, reusing
// archives finished by an earlier attempt, and saves progress after each one.
func ArchiveAll(ctx context.Context, rec *Record) error {
	adapter := Lookup(rec.Agent)
	if adapter == nil {
		reason := rec.Unsupported
		if reason == "" {
			reason = fmt.Sprintf("no session adapter for %q", rec.Agent)
		}
		return errors.New(reason)
	}
	// A non-nil err with sessions means the thread list may be incomplete:
	// archive the threads that are certain, then still report err.
	sessions, incomplete := adapter.Sessions(ctx, rec)
	if incomplete != nil && len(sessions) == 0 {
		return incomplete
	}
	if len(sessions) == 0 {
		return errors.New("the agent reported no saved session for this launch")
	}
	for _, found := range sessions {
		if rec.Session(found.ID) == nil {
			rec.Sessions = append(rec.Sessions, found)
		}
	}
	// Save the confirmed set before archiving anything, so a retry can finish
	// it even when an archived rollout can no longer be read.
	rec.SessionsComplete = incomplete == nil
	if err := rec.Save(); err != nil {
		return err
	}
	for i := range rec.Sessions {
		s := &rec.Sessions[i]
		if s.Archive != nil {
			continue
		}
		archive, err := adapter.Archive(ctx, rec, *s)
		if err != nil {
			return fmt.Errorf("archive %s session %s: %w", rec.Agent, s.ID, err)
		}
		s.Archive = &archive
		if err := rec.Save(); err != nil {
			return err
		}
	}
	if incomplete != nil {
		return incomplete
	}
	rec.Status, rec.Error = StatusArchived, ""
	return rec.Save()
}

// ResumeDir chooses the directory to resume from: the original working
// directory while it exists, otherwise fallback.
func ResumeDir(rec *Record, fallback string) string {
	if info, err := os.Stat(rec.WorkDir); err == nil && info.IsDir() {
		return rec.WorkDir
	}
	return fallback
}

// RunSessionArgs pins follow-up turns even when no archive is requested.
func RunSessionArgs(name string) ([]string, error) {
	switch name {
	case "pi":
		id, err := newUUID()
		return []string{"--session-id", id}, err
	case "opencode":
		id, err := newOpencodeSessionID()
		return []string{"--session", id}, err
	}
	return nil, fmt.Errorf("unsupported run agent %q", name)
}
