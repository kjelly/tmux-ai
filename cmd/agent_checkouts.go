package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/llmore/tmux-ai/internal/agentsession"
	"github.com/llmore/tmux-ai/internal/tmux"
)

// managedCheckoutName matches the directories cloneRepository creates.
var managedCheckoutName = regexp.MustCompile(`^(pr|issue)-loop-[0-9]+$`)

// managedCheckoutRoot is the directory that holds the dedicated clones.
func managedCheckoutRoot() (string, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(cache, "tmux-ai"), nil
}

// checkoutMarkerName is the file tmux-ai writes inside a clone's .git
// directory once the clone exists. It is inside the directory, so a directory
// created later at the same path never has it, and it goes with the clone.
const checkoutMarkerName = "tmux-ai-managed"

func checkoutMarkerPath(checkout string) string {
	return filepath.Join(checkout, ".git", checkoutMarkerName)
}

// writeCheckoutMarker marks the clone at checkout as created by tmux-ai.
func writeCheckoutMarker(checkout string) error {
	return os.WriteFile(checkoutMarkerPath(checkout), []byte("created by tmux-ai\n"), 0o600)
}

// hasCheckoutMarker reports whether the marker exists now in the directory.
func hasCheckoutMarker(checkout string) bool {
	info, err := os.Lstat(checkoutMarkerPath(checkout))
	return err == nil && info.Mode().IsRegular()
}

// listLoopProcesses returns the command lines of the running processes.
// Tests replace it.
var listLoopProcesses = func(ctx context.Context) ([]string, error) {
	out, err := exec.CommandContext(ctx, "ps", "-axo", "pid=,args=").Output()
	if err != nil {
		return nil, err
	}
	return strings.Split(string(out), "\n"), nil
}

// runningLoopProcess returns the first other tmux-ai pr-loop or issue-loop
// process in the current process list, as "PID command".
func runningLoopProcess(ctx context.Context) (string, error) {
	lines, err := listLoopProcesses(ctx)
	if err != nil {
		return "", err
	}
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] == strconv.Itoa(os.Getpid()) {
			continue
		}
		args := fields[1:]
		if filepath.Base(args[0]) != "tmux-ai" {
			continue
		}
		for _, arg := range args[1:] {
			if arg == "pr-loop" || arg == "issue-loop" {
				return line, nil
			}
		}
	}
	return "", nil
}

// managedCheckout is one dedicated clone with what is known about its use.
type managedCheckout struct {
	Path    string
	Size    int64
	Launch  []string // "ID (state)" for every saved launch in the clone
	Panes   []string
	Reasons []string // why the clone is still there
}

// listManagedCheckouts returns the dedicated clones that tmux-ai created,
// found under the cache directory by the marker inside them, sorted by path.
func listManagedCheckouts(ctx context.Context, ex tmux.Executor) ([]managedCheckout, error) {
	root, err := managedCheckoutRoot()
	if err != nil {
		return nil, err
	}
	paths := map[string]bool{}
	entries, err := os.ReadDir(root)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for _, entry := range entries {
		if !managedCheckoutName.MatchString(entry.Name()) || !entry.IsDir() {
			continue
		}
		path := filepath.Join(root, entry.Name())
		// A matching name alone is not proof: list only directories that
		// carry the tmux-ai marker now.
		if hasCheckoutMarker(path) {
			paths[path] = true
		}
	}
	records, unreadable, recErr := loadLaunchRecords()
	var list []managedCheckout
	for path := range paths {
		c := managedCheckout{Path: path, Size: dirSize(path)}
		for _, rec := range records {
			if samePathOf(rec.WorkDir, path) {
				c.Launch = append(c.Launch, fmt.Sprintf("%s (%s)", rec.ID, agentSessionState(rec)))
				c.Reasons = append(c.Reasons, launchReasons(rec)...)
			}
		}
		if recErr != nil {
			c.Reasons = append(c.Reasons, fmt.Sprintf("launch records cannot be read (%v); a launch may still need it", recErr))
		} else if len(unreadable) > 0 {
			c.Reasons = append(c.Reasons, "some launch records cannot be read; a launch may still need it")
		}
		panes, err := panesInCheckout(ctx, ex, path)
		if err != nil {
			c.Reasons = append(c.Reasons, fmt.Sprintf("cannot check for panes using it: %v", err))
		}
		c.Panes = panes
		if len(panes) > 0 {
			c.Reasons = append(c.Reasons, fmt.Sprintf("pane %s is working in it", strings.Join(panes, ", ")))
		}
		if len(c.Reasons) == 0 {
			if len(c.Launch) == 0 {
				c.Reasons = append(c.Reasons, "no launch record; kept by a runner that could not be sure nothing used it (for example --observe took over, or a pane had no record)")
			} else {
				c.Reasons = append(c.Reasons, "kept by a runner that could not be sure nothing used it (for example --observe took over); no known user now")
			}
		}
		list = append(list, c)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Path < list[j].Path })
	return list, nil
}

// loadLaunchRecords reads all records. A record that cannot be read is
// reported, not fatal, so the clones can still be listed.
func loadLaunchRecords() (records []*agentsession.Record, unreadable []string, err error) {
	records, err = agentsession.ListAll()
	if err == nil {
		return records, nil, nil
	}
	records, listErr := agentsession.List()
	if listErr != nil {
		return nil, nil, listErr
	}
	return records, []string{err.Error()}, nil
}

// launchReasons says why one launch record keeps its clone.
func launchReasons(rec *agentsession.Record) []string {
	if rec.Status == agentsession.StatusArchived || rec.Unsupported != "" {
		return nil
	}
	switch state := agentSessionState(rec); state {
	case string(agentsession.StatusFailed):
		return []string{fmt.Sprintf("session archive failed for launch %s; retry with tmux-ai agent-sessions archive %s", rec.ID, rec.ID)}
	case "interrupted":
		return []string{fmt.Sprintf("launch %s was interrupted before it archived its session; retry with tmux-ai agent-sessions archive %s", rec.ID, rec.ID)}
	default:
		return []string{fmt.Sprintf("launch %s is still running (runner PID %d)", rec.ID, rec.RunnerPID)}
	}
}

// isManagedCheckoutPath checks that path is a clone directly under root.
func isManagedCheckoutPath(root, path string) error {
	clean := filepath.Clean(path)
	if !filepath.IsAbs(clean) || filepath.Dir(clean) != filepath.Clean(root) || !managedCheckoutName.MatchString(filepath.Base(clean)) {
		return fmt.Errorf("%s is not a tmux-ai managed checkout (expected %s%c(pr|issue)-loop-N)", path, root, filepath.Separator)
	}
	return nil
}

func dirSize(path string) int64 {
	var total int64
	_ = filepath.WalkDir(path, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if !d.IsDir() {
			if info, err := d.Info(); err == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}

func humanSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func listManagedCheckoutsTo(ctx context.Context, ex tmux.Executor, out io.Writer) error {
	list, err := listManagedCheckouts(ctx, ex)
	if err != nil {
		return err
	}
	if len(list) == 0 {
		fmt.Fprintln(out, "No managed checkouts.")
		return nil
	}
	for i, c := range list {
		if i > 0 {
			fmt.Fprintln(out)
		}
		w := tabwriter.NewWriter(out, 0, 0, 1, ' ', 0)
		fmt.Fprintf(w, "Path:\t%s\n", c.Path)
		fmt.Fprintf(w, "Size:\t%s\n", humanSize(c.Size))
		launches := "none"
		if len(c.Launch) > 0 {
			launches = strings.Join(c.Launch, ", ")
		}
		fmt.Fprintf(w, "Launches:\t%s\n", launches)
		panes := "no"
		if len(c.Panes) > 0 {
			panes = "yes: " + strings.Join(c.Panes, ", ")
		}
		fmt.Fprintf(w, "Pane inside:\t%s\n", panes)
		fmt.Fprintf(w, "Kept because:\t%s\n", strings.Join(c.Reasons, "; "))
		if err := w.Flush(); err != nil {
			return err
		}
	}
	fmt.Fprintf(out, "\nRemove one after checking it: tmux-ai agent-sessions checkouts --remove PATH\n")
	return nil
}

// removeManagedCheckout deletes the clone at path when it was created by
// tmux-ai and no pane works in it. It removes only the path the user names.
func removeManagedCheckout(ctx context.Context, ex tmux.Executor, out io.Writer, path string) error {
	root, err := managedCheckoutRoot()
	if err != nil {
		return err
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	if err := isManagedCheckoutPath(root, abs); err != nil {
		return fmt.Errorf("refusing to remove: %w", err)
	}
	info, err := os.Lstat(abs)
	if err != nil {
		return fmt.Errorf("refusing to remove: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("refusing to remove: %s is not a directory (a symbolic link is not followed)", abs)
	}
	// 1. The directory carries the marker tmux-ai wrote when it cloned.
	if !hasCheckoutMarker(abs) {
		return fmt.Errorf("refusing to remove %s: it has no tmux-ai marker (%s), so tmux-ai did not create it", abs, checkoutMarkerPath(abs))
	}
	// 2. No pr-loop or issue-loop process is running, from the process list
	// and not from launch records, so a runner that took over with --observe,
	// or has no record yet, is covered. Stop every loop before cleaning up.
	loop, err := runningLoopProcess(ctx)
	if err != nil {
		return fmt.Errorf("refusing to remove %s: cannot list processes to check for a running pr-loop or issue-loop: %w", abs, err)
	}
	if loop != "" {
		return fmt.Errorf("refusing to remove %s: a tmux-ai loop is running (%s); stop every pr-loop and issue-loop first", abs, loop)
	}
	// 3. No tmux pane works in the clone.
	panes, err := panesInCheckout(ctx, ex, abs)
	if err != nil {
		return fmt.Errorf("refusing to remove %s: %w", abs, err)
	}
	if len(panes) > 0 {
		return fmt.Errorf("refusing to remove %s: pane %s is working in it; close it first", abs, strings.Join(panes, ", "))
	}
	if err := os.RemoveAll(abs); err != nil {
		return fmt.Errorf("remove %s: %w", abs, err)
	}
	fmt.Fprintf(out, "Removed managed checkout %s.\n", abs)
	return nil
}

// manualCleanupHint is the line that tells how to remove a kept checkout.
func manualCleanupHint(checkout string) string {
	return fmt.Sprintf("Once no pane uses it, remove it: tmux-ai agent-sessions checkouts --remove %s", shellQuote(checkout))
}

// newCheckoutsCommand builds the agent-sessions checkouts subcommand.
func newCheckoutsCommand() *cobra.Command {
	var remove string
	command := &cobra.Command{
		Use:   "checkouts",
		Short: "List kept dedicated checkouts, or remove one you name with --remove",
		Long: `List the dedicated clones that pr-loop and issue-loop created and kept: path,
size, saved launches, whether a pane is working in it, and why it was kept.

--remove PATH deletes the one clone you name, only when tmux-ai created it
(a pr-loop-N or issue-loop-N directory in the tmux-ai cache that has the tmux-ai
marker inside it), no tmux-ai pr-loop or issue-loop process is running, and no
tmux pane works in it. It never removes anything in bulk.`,
		Args:        cobra.NoArgs,
		Annotations: map[string]string{noLLMAnnotation: "true"},
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("remove") {
				return removeManagedCheckout(cmd.Context(), tmux.NewExecutor(), cmd.OutOrStdout(), remove)
			}
			return listManagedCheckoutsTo(cmd.Context(), tmux.NewExecutor(), cmd.OutOrStdout())
		},
	}
	command.Flags().StringVar(&remove, "remove", "", "Remove the named managed checkout when no pane works in it")
	return command
}
