package tmux

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/llmore/tmux-ai/internal/ansi"

	"github.com/llmore/tmux-ai/internal/procgroup"
)

type PaneInfo struct {
	SessionName  string
	WindowName   string
	WindowIndex  int
	PaneIndex    int
	PaneID       string
	Command      string
	PaneActive   bool
	WindowActive bool
}

// ErrClientNotStarted marks a tmux command whose client process never ran, so
// the tmux server cannot have received it.
var ErrClientNotStarted = errors.New("tmux client did not start")

type executorImpl struct {
	options Options
	command func(args ...string) (string, error)
	// guard runs before each tmux command; when it fails, the command is not
	// run.
	guard func(ctx context.Context, args []string) error
}

// Options tunes how a prompt is pasted into a pane. The defaults are
// deliberately slow: an interactive TUI that receives a large paste in one
// burst can drop part of it or submit early. Agents differ widely in what they
// tolerate, though, and at the default rate a 32 KB relay spends over a minute
// pasting — a long window in which the destination can mishandle the input.
type Options struct {
	// PasteChunkRunes is the paste size in runes, not bytes, so a CJK prompt
	// is chunked the same way an ASCII one is.
	PasteChunkRunes int
	PasteChunkDelay time.Duration
}

const (
	defaultPasteChunkRunes = 500
	defaultPasteChunkDelay = time.Second
)

func DefaultOptions() Options {
	return Options{PasteChunkRunes: defaultPasteChunkRunes, PasteChunkDelay: defaultPasteChunkDelay}
}

func (o Options) normalized() Options {
	if o.PasteChunkRunes <= 0 {
		o.PasteChunkRunes = defaultPasteChunkRunes
	}
	if o.PasteChunkDelay < 0 {
		o.PasteChunkDelay = defaultPasteChunkDelay
	}
	return o
}

func NewExecutor() Executor {
	return NewExecutorWithOptions(DefaultOptions())
}

func NewExecutorWithOptions(options Options) Executor {
	return &executorImpl{options: options.normalized()}
}

// NewGuardedExecutor returns an executor that calls guard with the arguments
// of each tmux command before running it, and does not run a command that
// guard refuses. Every method runs its commands through ExecContext.
func NewGuardedExecutor(options Options, guard func(ctx context.Context, args []string) error) Executor {
	return &executorImpl{options: options.normalized(), guard: guard}
}

func (e *executorImpl) exec(args ...string) (string, error) {
	return e.ExecContext(context.Background(), args...)
}

func (e *executorImpl) ExecContext(ctx context.Context, args ...string) (string, error) {
	if e.guard != nil {
		if err := e.guard(ctx, args); err != nil {
			return "", err
		}
	}
	if e.command != nil {
		return e.command(args...)
	}
	cmd := exec.CommandContext(ctx, "tmux", args...)
	procgroup.Isolate(cmd)
	if ctx.Done() != nil {
		cmd.WaitDelay = 100 * time.Millisecond
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("tmux %s: %w: %w", strings.Join(args, " "), ErrClientNotStarted, err)
	}
	if err := cmd.Wait(); err != nil {
		if ctx.Err() != nil {
			err = errors.Join(ctx.Err(), err)
		}
		return "", fmt.Errorf("tmux %s: %w, output: %s", strings.Join(args, " "), err, out.String())
	}
	return out.String(), nil
}

func (e *executorImpl) Exec(args ...string) (string, error) {
	return e.exec(args...)
}

func (e *executorImpl) CapturePane(paneID string, lines int) (string, error) {
	if lines <= 0 {
		lines = 100
	}
	// -J rejoins lines the terminal hard-wrapped at the pane width. Without it
	// a receipt marker split across the wrap boundary becomes unmatchable, so
	// a completed turn looks like a missing receipt.
	out, err := e.exec("capture-pane", "-p", "-J", "-t", paneID, "-S", fmt.Sprintf("-%d", lines))
	if err != nil {
		return "", err
	}
	return trimLineEnds(strings.TrimRight(out, "\n")), nil
}

// trimLineEnds restores the trailing-space trimming that capture-pane applies
// on its own but -J turns off. Keeping captures free of padding preserves the
// previous relay content and keeps screen-stability comparisons meaningful.
func trimLineEnds(content string) string {
	lines := strings.Split(content, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimRight(line, " \t")
	}
	return strings.Join(lines, "\n")
}

func (e *executorImpl) CapturePaneClean(paneID string, lines int) (string, error) {
	raw, err := e.CapturePane(paneID, lines)
	if err != nil {
		return "", err
	}
	return ansi.Strip(raw), nil
}

// CaptureScreenClean returns only what the pane currently displays. Whether a
// pasted prompt is still sitting in an agent's input area is a property of the
// visible screen: a TUI that redraws by scrolling pushes identical frames into
// the scrollback, and including that history would read a repaint as output.
func (e *executorImpl) CaptureScreenClean(paneID string) (string, error) {
	return e.CaptureScreenCleanContext(context.Background(), paneID)
}

func (e *executorImpl) CaptureScreenCleanContext(ctx context.Context, paneID string) (string, error) {
	out, err := e.ExecContext(ctx, "capture-pane", "-p", "-J", "-t", paneID)
	if err != nil {
		return "", err
	}
	return ansi.Strip(trimLineEnds(strings.TrimRight(out, "\n"))), nil
}

func (e *executorImpl) SendKeys(paneID, keys string) error {
	return e.SendKeysContext(context.Background(), paneID, keys)
}

func (e *executorImpl) SendLines(paneID, content string) error {
	return e.SendLinesContext(context.Background(), paneID, content)
}

func (e *executorImpl) SendKeysContext(ctx context.Context, paneID, keys string) error {
	if err := e.sendTextChunks(ctx, paneID, keys); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := e.ExecContext(ctx, "send-keys", "-t", paneID, "Enter")
	return err
}

func (e *executorImpl) SendLinesContext(ctx context.Context, paneID, content string) error {
	return e.sendTextChunks(ctx, paneID, content)
}

func (e *executorImpl) SendTextContext(ctx context.Context, paneID, content string) error {
	return e.sendTextChunks(ctx, paneID, content)
}

func (e *executorImpl) sendTextChunks(ctx context.Context, paneID, content string) error {
	return sendMixedTextWith(
		ctx, content, e.options.PasteChunkRunes, e.options.PasteChunkDelay,
		func(chunk string) error { return e.pasteTextChunk(ctx, paneID, chunk) },
		func(control rune) error {
			_, err := e.ExecContext(ctx, "send-keys", "-t", paneID, string(control))
			return err
		},
	)
}

func sendTextChunksWith(ctx context.Context, content string, size int, delay time.Duration, send func(string) error) error {
	chunks := splitTextChunks(content, size)
	for i, chunk := range chunks {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := send(chunk); err != nil {
			return err
		}
		if i == len(chunks)-1 || delay == 0 {
			continue
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return nil
}

func sendMixedTextWith(
	ctx context.Context,
	content string,
	size int,
	delay time.Duration,
	sendText func(string) error,
	sendControl func(rune) error,
) error {
	var text []rune
	flush := func() error {
		if len(text) == 0 {
			return nil
		}
		err := sendTextChunksWith(ctx, string(text), size, delay, sendText)
		text = text[:0]
		return err
	}
	for _, r := range content {
		if !isControlRune(r) {
			text = append(text, r)
			continue
		}
		if err := flush(); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := sendControl(r); err != nil {
			return err
		}
	}
	return flush()
}

func (e *executorImpl) pasteTextChunk(ctx context.Context, paneID, content string) error {
	tmpfile, err := os.CreateTemp("", "tmux-ai-*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	defer os.Remove(tmpfile.Name())

	if _, err := tmpfile.WriteString(content); err != nil {
		_ = tmpfile.Close()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmpfile.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}

	bufferName, err := newBufferName()
	if err != nil {
		return fmt.Errorf("create buffer name: %w", err)
	}
	cleanupBuffer := func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 100*time.Millisecond)
		defer cancel()
		_, _ = e.ExecContext(cleanup, "delete-buffer", "-b", bufferName)
	}
	if _, err := e.ExecContext(ctx, "load-buffer", "-b", bufferName, tmpfile.Name()); err != nil {
		// An interrupted client may have loaded the buffer before exiting.
		if ctx.Err() != nil && !errors.Is(err, ErrClientNotStarted) {
			cleanupBuffer()
		}
		return fmt.Errorf("load buffer: %w", err)
	}
	// Preserve newlines and use bracketed-paste mode when the destination TUI
	// requests it. Agent editors can otherwise treat a large multi-line relay as
	// individually typed lines and swallow the subsequent submit key.
	if _, err := e.ExecContext(ctx, "paste-buffer", "-b", bufferName, "-d", "-p", "-r", "-t", paneID); err != nil {
		cleanupBuffer()
		return fmt.Errorf("paste buffer: %w", err)
	}
	return nil
}

func newBufferName() (string, error) {
	bytes := make([]byte, 12)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}
	return "tmux-ai-" + hex.EncodeToString(bytes), nil
}

func splitTextChunks(content string, size int) []string {
	if content == "" || size <= 0 {
		return nil
	}
	runes := []rune(content)
	chunks := make([]string, 0, (len(runes)+size-1)/size)
	for start := 0; start < len(runes); start += size {
		end := start + size
		if end > len(runes) {
			end = len(runes)
		}
		chunks = append(chunks, string(runes[start:end]))
	}
	return chunks
}

func isControlRune(r rune) bool {
	return r < 0x20 && r != '\n' && r != '\r' && r != '\t'
}

func (e *executorImpl) NewWindow(name, command, cwd string) (string, error) {
	args := []string{"new-window", "-P", "-F", "#{window_id}"}
	if name != "" {
		args = append(args, "-n", name)
	}
	if cwd != "" {
		args = append(args, "-c", cwd)
	}
	if command != "" {
		args = append(args, command)
	}
	out, err := e.exec(args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

func (e *executorImpl) SplitPane(target, direction, command string) error {
	args := []string{"split-window", "-t", target}
	if direction == "horizontal" {
		args = append(args, "-h")
	} else if direction == "vertical" {
		args = append(args, "-v")
	}
	if command != "" {
		args = append(args, command)
	}
	_, err := e.exec(args...)
	return err
}

func (e *executorImpl) SelectPane(paneID string) error {
	// switch-client moves the user's view; fall back to select-pane for headless use
	if _, err := e.exec("switch-client", "-t", paneID); err == nil {
		return nil
	}
	_, err := e.exec("select-pane", "-t", paneID)
	return err
}

func (e *executorImpl) SelectWindow(windowID string) error {
	// switch-client navigates the client to the target window (including cross-session).
	// select-window only works within the already-visible session.
	if _, err := e.exec("switch-client", "-t", windowID); err == nil {
		return nil
	}
	_, err := e.exec("select-window", "-t", windowID)
	return err
}

func (e *executorImpl) KillPane(paneID string) error {
	_, err := e.exec("kill-pane", "-t", paneID)
	return err
}

func (e *executorImpl) KillWindow(windowID string) error {
	_, err := e.exec("kill-window", "-t", windowID)
	return err
}

func (e *executorImpl) ListPanes(windowID string) ([]string, error) {
	args := []string{"list-panes", "-a"}
	if windowID != "" {
		args = []string{"list-panes", "-t", windowID}
	}
	out, err := e.exec(args...)
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	result := make([]string, 0, len(lines))
	for _, line := range lines {
		if line != "" {
			parts := strings.Split(line, ":")
			if len(parts) >= 1 {
				result = append(result, parts[0])
			}
		}
	}
	return result, nil
}

func (e *executorImpl) ListWindows(sessionID string) ([]string, error) {
	args := []string{"list-windows", "-a"}
	if sessionID != "" {
		args = []string{"list-windows", "-t", sessionID}
	}
	out, err := e.exec(args...)
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	result := make([]string, 0, len(lines))
	for _, line := range lines {
		if line != "" {
			parts := strings.Fields(line)
			if len(parts) >= 1 {
				result = append(result, parts[0])
			}
		}
	}
	return result, nil
}

// ResolveTarget converts any tmux target (alias, session:window, session:window.pane, %id)
// to a canonical %pane_id by asking tmux directly.
func (e *executorImpl) ResolveTarget(target string) (string, error) {
	return e.ResolveTargetContext(context.Background(), target)
}

func (e *executorImpl) ResolveTargetContext(ctx context.Context, target string) (string, error) {
	out, err := e.ExecContext(ctx, "display-message", "-p", "-t", target, "#{pane_id}")
	if err != nil {
		return "", fmt.Errorf("cannot resolve target %q: %w", target, err)
	}
	return strings.TrimSpace(out), nil
}

func (e *executorImpl) ListPanesDetailed() ([]PaneInfo, error) {
	const sep = "|"
	format := strings.Join([]string{
		"#{session_name}",
		"#{window_name}",
		"#{window_index}",
		"#{pane_index}",
		"#{pane_id}",
		"#{pane_current_command}",
		"#{pane_active}",
		"#{window_active}",
	}, sep)
	out, err := e.exec("list-panes", "-a", "-F", format)
	if err != nil {
		return nil, err
	}
	var panes []PaneInfo
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, sep, 8)
		if len(parts) < 8 {
			continue
		}
		winIdx, _ := strconv.Atoi(parts[2])
		paneIdx, _ := strconv.Atoi(parts[3])
		panes = append(panes, PaneInfo{
			SessionName:  parts[0],
			WindowName:   parts[1],
			WindowIndex:  winIdx,
			PaneIndex:    paneIdx,
			PaneID:       parts[4],
			Command:      parts[5],
			PaneActive:   parts[6] == "1",
			WindowActive: parts[7] == "1",
		})
	}
	return panes, nil
}
