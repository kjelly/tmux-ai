package cmd

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/llmore/tmux-ai/internal/tmux"
)

// paneState is the tmux-reported state that decides whether a pane can receive
// input at all. Two of these states discard everything the runner sends.
type paneState struct {
	runSocket string
	InMode    bool
	Dead      bool
	Mode      string
	Command   string
	// Known is false when tmux could not be asked. No gate may act on that:
	// a state the runner cannot read is not evidence of a broken pane.
	Known bool

	OutputGeneration     uint64
	HasOutputGeneration  bool
	LastOutputTime       time.Time
	HasLastOutputTime    bool
	HistoryGeneration    uint64
	HasHistoryGeneration bool
	HistoryCollected     uint64
	HasHistoryCollected  bool
	Width                int
	Height               int
	HasDimensions        bool
	AlternateOn          bool
	HasAlternateOn       bool
	// PID identifies the pane's process: respawn-pane keeps the pane ID and can
	// keep every other field while replacing the process and clearing the grid.
	PID    int
	HasPID bool
}

// Command is last in paneStateBaseFormat so a value containing "|" cannot shift
// the fields parsed as flags; optional tmux 3.8+ metadata follows after "\t".
const (
	paneStateBaseFormat = "#{pane_in_mode}|#{pane_dead}|#{pane_mode}|#{pane_current_command}"
	paneStateMetaFormat = "#{pane_output_generation}\t#{pane_last_output_time}\t#{history_generation}\t#{history_collected}\t#{pane_width}\t#{pane_height}\t#{alternate_on}\t#{pane_pid}"
	paneStateFormat     = paneStateBaseFormat + "\t" + paneStateMetaFormat + "\t#{" + loopRunOption + "}"
)

func readPaneState(ex tmux.Executor, paneID string) paneState {
	return readPaneStateContext(context.Background(), ex, paneID)
}

func readPaneStateContext(ctx context.Context, ex tmux.Executor, paneID string) paneState {
	out, err := ex.ExecContext(ctx, "display-message", "-p", "-t", paneID, paneStateFormat)
	if err != nil {
		return paneState{}
	}
	return parsePaneState(out)
}

const stallPaneStateTimeout = 2 * time.Second

func parsePaneState(out string) paneState {
	// Keep trailing tabs intact so empty metadata fields from older tmux
	// versions are not dropped before splitting.
	trimmed := strings.TrimRight(out, "\r\n")
	base, meta, hasMeta := strings.Cut(trimmed, "\t")
	fields := strings.SplitN(strings.TrimSpace(base), "|", 4)
	if len(fields) < 4 {
		return paneState{}
	}
	state := paneState{
		InMode:  fields[0] == "1",
		Dead:    fields[1] == "1",
		Mode:    fields[2],
		Command: fields[3],
		Known:   true,
	}
	if !hasMeta {
		return state
	}
	parts := strings.Split(meta, "\t")
	if len(parts) == 9 {
		state.runSocket = parts[8]
		parts = parts[:8]
	}
	// The trailing pane_pid is optional so 7-field output still parses.
	if len(parts) != 7 && len(parts) != 8 {
		return state
	}
	if len(parts) == 8 {
		if pid, err := strconv.Atoi(parts[7]); err == nil && pid > 0 {
			state.PID = pid
			state.HasPID = true
		}
	}
	if v, ok := parseUint64Field(parts[0]); ok {
		state.OutputGeneration = v
		state.HasOutputGeneration = true
	}
	if sec, err := strconv.ParseInt(parts[1], 10, 64); err == nil && parts[1] != "" && sec > 0 {
		state.LastOutputTime = time.Unix(sec, 0)
		state.HasLastOutputTime = true
	}
	if v, ok := parseUint64Field(parts[2]); ok {
		state.HistoryGeneration = v
		state.HasHistoryGeneration = true
	}
	if v, ok := parseUint64Field(parts[3]); ok {
		state.HistoryCollected = v
		state.HasHistoryCollected = true
	}
	if w, errW := strconv.Atoi(parts[4]); errW == nil && w > 0 {
		if h, errH := strconv.Atoi(parts[5]); errH == nil && h > 0 {
			state.Width = w
			state.Height = h
			state.HasDimensions = true
		}
	}
	switch parts[6] {
	case "0", "1":
		state.AlternateOn = parts[6] == "1"
		state.HasAlternateOn = true
	}
	return state
}

func parseUint64Field(raw string) (uint64, bool) {
	if raw == "" {
		return 0, false
	}
	v, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}
func isShellCommand(command string) bool {
	switch strings.ToLower(strings.TrimPrefix(strings.TrimSpace(command), "-")) {
	case "bash", "sh", "zsh", "fish", "nu", "nushell", "dash", "ash", "ksh", "mksh", "csh", "tcsh", "elvish", "xonsh", "pwsh", "powershell":
		return true
	}
	return false
}

var promptEchoTimeout = 3 * time.Second
