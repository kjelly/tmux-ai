package cmd

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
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
	root, err := filepath.Abs(os.TempDir())
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(root, "tmux-ai-pr-task-")
	if err != nil {
		return nil, err
	}
	return &genericPRTask{dir: dir, number: number, phase: phase, url: url}, nil
}

func (t *genericPRTask) cleanup(out io.Writer) {
	if t != nil {
		if err := os.RemoveAll(t.dir); err != nil {
			fmt.Fprintf(out, "Could not remove generic PR task directory %q: %v\n", t.dir, err)
		}
	}
}

func (t *genericPRTask) send(ctx context.Context, ex tmux.Executor, pane, prompt string, options prLoopOptions, out io.Writer) error {
	t.pane = pane
	path := filepath.Join(t.dir, "prompt.txt")
	receipt := filepath.Join(t.dir, "received")
	instructions := "\n\nAfter reading this entire task and before carrying it out, create the empty directory " +
		strconv.Quote(receipt) + " to confirm receipt. Then carry out the task.\n"
	if err := os.WriteFile(path, []byte(prompt+t.closeRecommendationInstructions()+t.blockerInstructions()+instructions), 0o600); err != nil {
		return fmt.Errorf("write generic PR task: %w", err)
	}
	// Keep the pasted text short so the agent can read the full task from disk.
	if err := sendNativePRCommand(ctx, ex, pane, "Read the entire tmux-ai PR task at "+strconv.Quote(path)+" and follow its instructions.", options.SubmitDelay); err != nil {
		return err
	}
	fmt.Fprintf(out, "Waiting for pane %s to confirm receipt of the generic PR task.\n", pane)
	ctx, cancel := context.WithTimeout(ctx, options.AgentStartTimeout)
	defer cancel()
	for ctx.Err() == nil {
		info, err := os.Lstat(receipt)
		switch {
		case err == nil && info.IsDir():
			return nil
		case err == nil:
			return fmt.Errorf("invalid generic PR task receipt from pane %s", pane)
		case !os.IsNotExist(err):
			return fmt.Errorf("read generic PR task receipt from pane %s: %w", pane, err)
		}
		if _, err := nativePRPaneState(ex, pane); err != nil {
			return fmt.Errorf("generic PR task receipt not confirmed: %w", err)
		}
		if err := waitPRPoll(ctx, min(options.PollInterval, 250*time.Millisecond)); err != nil {
			break
		}
	}
	return fmt.Errorf("pane %s did not confirm receipt of the generic PR task: %w", pane, ctx.Err())
}
