package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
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

// ownerMarkerPath is the file beside a clone that records tmux-ai created it
// and which runner process did. It sits outside the clone because the clone
// directory must be empty when gh clones into it.
func ownerMarkerPath(checkout string) string {
	return filepath.Clean(checkout) + ".tmux-ai-owner"
}

// dirIdentity is the device and inode of the directory itself (a symbolic
// link is not followed), which tells a clone apart from a later directory
// created at the same path.
func dirIdentity(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", fmt.Errorf("cannot read the identity of %s on this platform", path)
	}
	return fmt.Sprintf("%d:%d", uint64(st.Dev), uint64(st.Ino)), nil
}

// writeOwnerMarker records the creating runner and the identity of the
// clone directory before anything is cloned, so a runner with no launch
// record yet is still known and a different directory later created at the
// same path is not mistaken for it.
func writeOwnerMarker(checkout string, pid int) error {
	id, err := dirIdentity(checkout)
	if err != nil {
		return err
	}
	return os.WriteFile(ownerMarkerPath(checkout), []byte(fmt.Sprintf("%d %s\n", pid, id)), 0o600)
}

// readOwnerMarker returns the creating runner PID. ok is true only when a
// marker exists and names the directory that is at checkout now; a marker
// left for another directory (the clone was removed and the path reused)
// counts as no marker.
func readOwnerMarker(checkout string) (pid int, ok bool, err error) {
	data, err := os.ReadFile(ownerMarkerPath(checkout))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	fields := strings.Fields(string(data))
	if len(fields) != 2 {
		return 0, false, fmt.Errorf("owner marker %s is unreadable", ownerMarkerPath(checkout))
	}
	pid, err = strconv.Atoi(fields[0])
	if err != nil {
		return 0, false, fmt.Errorf("owner marker %s is unreadable: %w", ownerMarkerPath(checkout), err)
	}
	id, err := dirIdentity(checkout)
	if err != nil || id != fields[1] {
		return 0, false, nil
	}
	return pid, true, nil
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
// found under the cache directory by their owner marker, sorted by path.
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
		// A matching name alone is not proof: list only directories whose
		// owner marker names this very directory.
		if _, marked, err := readOwnerMarker(path); err == nil && marked {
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
	if _, err := os.Stat(filepath.Join(abs, ".git")); err != nil {
		return fmt.Errorf("refusing to remove: %s is not a git clone", abs)
	}
	records, unreadable, err := loadLaunchRecords()
	if err != nil {
		return fmt.Errorf("refusing to remove %s: %w", abs, err)
	}
	if len(unreadable) > 0 {
		return fmt.Errorf("refusing to remove %s: some launch records cannot be read (%s); a launch may still need it", abs, strings.Join(unreadable, "; "))
	}
	// A directory name and a .git entry do not show that tmux-ai made the
	// clone: a foreign repository may be named the same.
	markerPID, marked, err := readOwnerMarker(abs)
	if err != nil {
		return fmt.Errorf("refusing to remove %s: %w", abs, err)
	}
	if !marked {
		return fmt.Errorf("refusing to remove %s: tmux-ai has no owner marker for this directory (%s); it may be a directory tmux-ai did not create", abs, ownerMarkerPath(abs))
	}
	// A runner writes its marker before it has any launch record.
	if markerPID > 0 && !errors.Is(probeLoopRunner(markerPID), os.ErrProcessDone) {
		return fmt.Errorf("refusing to remove %s: the runner that created it (PID %d) may still be running", abs, markerPID)
	}
	panes, err := panesInCheckout(ctx, ex, abs)
	if err != nil {
		return fmt.Errorf("refusing to remove %s: %w", abs, err)
	}
	if len(panes) > 0 {
		return fmt.Errorf("refusing to remove %s: pane %s is working in it; close it first", abs, strings.Join(panes, ", "))
	}
	for _, rec := range records {
		if rec.Status == agentsession.StatusRunning && samePathOf(rec.WorkDir, abs) && runnerAlive(rec) {
			return fmt.Errorf("refusing to remove %s: launch %s is still running (runner PID %d)", abs, rec.ID, rec.RunnerPID)
		}
	}
	if err := os.RemoveAll(abs); err != nil {
		return fmt.Errorf("remove %s: %w", abs, err)
	}
	_ = os.Remove(ownerMarkerPath(abs))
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
(a pr-loop-N or issue-loop-N directory in the tmux-ai cache whose owner marker
names that very directory), no launch record is unreadable, and no runner or
tmux pane uses it. It never removes anything in bulk.`,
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
