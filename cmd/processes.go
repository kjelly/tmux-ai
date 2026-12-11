package cmd

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/llmore/tmux-ai/internal/tmux"
	"github.com/spf13/cobra"
)

func init() {
	rootCmd.AddCommand(&cobra.Command{
		Use:         "processes",
		Short:       "List where tmux-ai processes are running in tmux",
		Args:        cobra.NoArgs,
		Annotations: map[string]string{noLLMAnnotation: "true"},
		RunE: func(cmd *cobra.Command, args []string) error {
			return listTmuxAIProcesses(cmd.Context(), cmd.OutOrStdout(), tmux.NewExecutor())
		},
	})
}

func listTmuxAIProcesses(ctx context.Context, out io.Writer, ex tmux.Executor) error {
	const format = "#{pane_pid}\t#{pane_id}\t#{window_index}\t#{session_name}\t#{window_name}"
	panes, err := ex.ExecContext(ctx, "list-panes", "-a", "-F", format)
	if err != nil && !isTmuxServerAbsent(err) {
		return fmt.Errorf("list tmux panes: %w", err)
	}
	if panes == "" {
		_, err := fmt.Fprintln(out, "No tmux-ai processes running in tmux panes.")
		return err
	}

	processes, err := exec.CommandContext(ctx, "ps", "-A", "-o", "pid=", "-o", "tty=", "-o", "stat=", "-o", "comm=").Output()
	if err != nil {
		return fmt.Errorf("list processes: %w", err)
	}
	return printTmuxAIProcesses(out, panes, string(processes), strconv.Itoa(os.Getpid()))
}

func printTmuxAIProcesses(out io.Writer, panes, processes, selfPID string) error {
	// Use the pane process's tty as spelled by ps, so the join also works on
	// systems where ps abbreviates device names.
	ttyByPID := make(map[string]string)
	tmuxAIByTTY := make(map[string][]string)
	for _, line := range strings.Split(processes, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 || strings.HasPrefix(fields[1], "?") || strings.HasPrefix(fields[2], "Z") {
			continue
		}
		pid, tty := fields[0], fields[1]
		ttyByPID[pid] = tty
		if pid != selfPID && filepath.Base(strings.Join(fields[3:], " ")) == "tmux-ai" {
			tmuxAIByTTY[tty] = append(tmuxAIByTTY[tty], pid)
		}
	}

	table := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	found := false
	for _, line := range strings.Split(panes, "\n") {
		fields := strings.SplitN(line, "\t", 5)
		if len(fields) != 5 {
			continue
		}
		panePID, pane, windowIndex, session, window := fields[0], fields[1], fields[2], fields[3], fields[4]
		for _, pid := range tmuxAIByTTY[ttyByPID[panePID]] {
			if !found {
				fmt.Fprintln(table, "SESSION\tWINDOW\tPANE\tPID")
				found = true
			}
			fmt.Fprintf(table, "%s\t%s (%s)\t%s\t%s\n", session, windowIndex, window, pane, pid)
		}
	}
	if !found {
		_, err := fmt.Fprintln(out, "No tmux-ai processes running in tmux panes.")
		return err
	}
	return table.Flush()
}
