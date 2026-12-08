package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/llmore/tmux-ai/internal/tmux"
)

type prPaneSender func(context.Context, string, string) error

type genericPRTask struct {
	dir, url, pane string
	number         int
	phase          prPhase
	staleBlocker   *genericReadyBlocker
	blockerWarning string
	staleClose     *genericCloseRecommendation
	closeWarning   string
	// Repair handoff state; see pr_generic_repair.go.
	repair, pendingRepair, staleRepair *genericReadyBlocker
	repairSince                        time.Time
	repairTimeout                      time.Duration
	repairInTime                       bool
	repairWarning                      string
	now                                func() time.Time
}

// Generic reports are small, atomically published files in the active task.
func readGenericPRReport(path string) ([]byte, error) {
	const maxReportSize = 4096
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxReportSize {
		return nil, fmt.Errorf("invalid generic PR report file")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxReportSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxReportSize {
		return nil, fmt.Errorf("generic PR report is too large")
	}
	return data, nil
}

func newGenericPRTask(number int, phase prPhase, url string) (*genericPRTask, error) {
	dir, err := newAgentTaskDir("tmux-ai-pr-task-")
	if err != nil {
		return nil, err
	}
	return &genericPRTask{dir: dir, number: number, phase: phase, url: url}, nil
}

func newAgentTaskDir(prefix string) (string, error) {
	root, err := filepath.Abs(os.TempDir())
	if err != nil {
		return "", err
	}
	return os.MkdirTemp(root, prefix)
}

func (t *genericPRTask) cleanup(out io.Writer) {
	if t != nil {
		if err := os.RemoveAll(t.dir); err != nil {
			fmt.Fprintf(out, "Could not remove generic PR task directory %q: %v\n", t.dir, err)
		}
	}
}

func (t *genericPRTask) send(ctx context.Context, ex tmux.Executor, pane, prompt string, options prLoopOptions, out io.Writer, beforeEnter func() error) error {
	t.pane = pane
	prompt += t.closeRecommendationInstructions() + t.blockerInstructions() + t.repairInstructions()
	if t.phase == prReady && options.ReadyToMergeLabel != "" {
		prompt += t.readyToMergeInstructions()
	}
	return sendAgentTask(ctx, ex, pane, t.dir, "generic PR", prompt, options, out, beforeEnter)
}

const (
	defaultTaskReceiptTimeout = 5 * time.Minute
	taskReceiptWarning        = time.Minute
)

var (
	errTaskDelivery    = errors.New("task delivery")
	errTaskAgentExited = errors.New("task agent exited")
)

func sendAgentTask(ctx context.Context, ex tmux.Executor, pane, dir, kind, prompt string, options prLoopOptions, out io.Writer, beforeEnter func() error) error {
	path := filepath.Join(dir, "prompt.txt")
	receipt := filepath.Join(dir, "received")
	instructions := "\n\nAfter reading this entire task and before carrying it out, create the empty directory " +
		strconv.Quote(receipt) + " to confirm receipt. Then carry out the task.\n"
	started := time.Now()
	if err := os.WriteFile(path, []byte(prompt+instructions), 0o600); err != nil {
		return fmt.Errorf("%w: submission failed before Enter for pane %s after %s: prepare %s task: %w: %w", errTaskDelivery, pane, receiptElapsed(started), kind, errPRNotSubmitted, err)
	}
	promptKind := strings.TrimPrefix(kind, "generic ")
	if err := submitNativePRCommand(ctx, ex, pane, "Read the entire tmux-ai "+promptKind+" task at "+strconv.Quote(path)+" and follow its instructions.", options.SubmitDelay, beforeEnter); err != nil {
		status := "submission could not be confirmed; inspect the original pane before retrying"
		if errors.Is(err, errPRNotSubmitted) {
			status = "submission failed before Enter; inspect the original pane before retrying"
		}
		state := readPaneState(ex, pane)
		if state.Dead || state.Known && isShellCommand(state.Command) {
			status = "agent exited during submission; inspect the original pane before retrying"
		}
		return fmt.Errorf("%w: %s in pane %s after %s: %w", errTaskDelivery, status, pane, receiptElapsed(started), err)
	}
	return waitForTaskReceipt(ctx, ex, pane, dir, kind, options, time.Now(), taskReceiptWarning, out)
}

func waitForTaskReceipt(ctx context.Context, ex tmux.Executor, pane, dir, kind string, options prLoopOptions, submitted time.Time, warnAfter time.Duration, out io.Writer) error {
	timeout := options.TaskReceiptTimeout
	if timeout == 0 {
		timeout = defaultTaskReceiptTimeout
	}
	fmt.Fprintf(out, "Pane %s: %s task submitted; waiting for its receipt (up to %s).\n", pane, kind, timeout)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	warned := false
	var state paneState
	for ctx.Err() == nil {
		next := readPaneStateContext(ctx, ex, pane)
		if ctx.Err() != nil {
			break
		}
		state = next
		if state.Dead || state.Known && (state.Command == "" || isShellCommand(state.Command)) {
			return fmt.Errorf("%w: pane %s agent exited while waiting for the %s receipt after %s; inspect the original pane: %w", errTaskDelivery, pane, kind, receiptElapsed(submitted), errTaskAgentExited)
		}
		info, err := os.Lstat(filepath.Join(dir, "received"))
		switch {
		case err == nil && info.IsDir() && state.Known:
			return nil
		case err == nil && !info.IsDir():
			return fmt.Errorf("%w: invalid %s task receipt from pane %s after %s", errTaskDelivery, kind, pane, receiptElapsed(submitted))
		case err != nil && !os.IsNotExist(err):
			return fmt.Errorf("%w: read %s task receipt from pane %s after %s: %w", errTaskDelivery, kind, pane, receiptElapsed(submitted), err)
		}
		if !warned && time.Since(submitted) >= warnAfter {
			fmt.Fprintf(out, "Pane %s: %s task submitted %s ago; receipt still pending. Monitoring the original pane.\n", pane, kind, receiptElapsed(submitted))
			warned = true
		}
		if err := waitPRPoll(ctx, min(options.PollInterval, 250*time.Millisecond)); err != nil {
			break
		}
	}
	status := "receipt still pending"
	if !state.Known {
		status = "pane unavailable and receipt unconfirmed"
	}
	return fmt.Errorf("%w: %s task submitted in pane %s; %s after %s: %w", errTaskDelivery, kind, pane, status, receiptElapsed(submitted), ctx.Err())
}

func receiptElapsed(started time.Time) time.Duration {
	return time.Since(started).Round(time.Millisecond)
}
