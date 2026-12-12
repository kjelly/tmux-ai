package cmd

import (
	"context"
	"errors"
	"fmt"

	"github.com/llmore/tmux-ai/internal/tmux"
)

var errLoopPaneReplaced = errors.New("the pane runs another process than when the job was submitted; inspect it and submit a new job")

// pinLoopPanes reads the identity of each pane a background job is submitted
// with: its tmux server and the process the pane started with.
func pinLoopPanes(ctx context.Context, ex tmux.Executor, panes ...string) (map[string]string, error) {
	pins := make(map[string]string, len(panes))
	for _, pane := range panes {
		identity, err := readLoopPaneIdentity(ctx, ex, pane)
		if err != nil {
			return nil, fmt.Errorf("identify submitted pane %s: %w", pane, err)
		}
		pins[pane] = identity
	}
	return pins, nil
}

// loopExecutor returns the runner's tmux executor, which checks the panes a
// server job pinned.
func loopExecutor(options prLoopOptions) tmux.Executor {
	ex := tmux.NewExecutor()
	if len(options.pinnedPanes) == 0 {
		return ex
	}
	return tmux.NewGuardedExecutor(tmux.DefaultOptions(), loopPaneGuard(ex, options.pinnedPanes))
}

// loopPaneGuard refuses a tmux command that targets a pinned pane whose
// identity changed, such as a pane respawned under the same ID (#89). The
// runner sends every tmux command through it, so the pane is checked before
// its first use and before each key, in one place. check runs the identity
// query itself, unguarded.
func loopPaneGuard(check tmux.Executor, pins map[string]string) func(context.Context, []string) error {
	return func(ctx context.Context, args []string) error {
		for i := 0; i+1 < len(args); i++ {
			want, ok := pins[args[i+1]]
			if args[i] != "-t" || !ok {
				continue
			}
			identity, err := readLoopPaneIdentity(ctx, check, args[i+1])
			if err != nil {
				return fmt.Errorf("check job pane %s: %w", args[i+1], err)
			}
			if identity != want {
				return fmt.Errorf("job pane %s: %w", args[i+1], errLoopPaneReplaced)
			}
		}
		return nil
	}
}
