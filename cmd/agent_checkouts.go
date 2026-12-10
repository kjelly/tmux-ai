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
// directory once the clone exists. It is inside the directory, so a different
// directory created later at the same path never has it.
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

// managedCheckout is one dedicated clone with what is known about its use.
type managedCheckout struct {
	Path    string
	Size    int64
	Launch  []string // "ID (state)" for every saved launch in the clone
	Panes   []string
	Reasons []string // why the clone is still there
	// Confirmed is true when the tmux-ai marker is inside the directory now.
	// Without it the directory only has a matching name: it may be an older
	// clone made before the marker existed, or not tmux-ai's at all.
	Confirmed bool
	// LaunchesUnknown and PanesUnknown say why that part could not be
	// determined; the listing shows it as unknown instead of guessing.
	// RunnerUse says whether a pr-loop or issue-loop is known to use it. Only
	// a saved launch whose runner is alive shows it; otherwise it is unknown.
	RunnerUse       string
	LaunchesUnknown string
	PanesUnknown    string
}

// listManagedCheckouts returns the dedicated clones in the tmux-ai cache
// directory (pr-loop-N and issue-loop-N), sorted by path. It only reads.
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
		paths[filepath.Join(root, entry.Name())] = true
	}
	records, unreadable, recErr := loadLaunchRecords()
	var list []managedCheckout
	for path := range paths {
		c := managedCheckout{Path: path, Size: dirSize(path), Confirmed: hasCheckoutMarker(path)}
		for _, rec := range records {
			if samePathOf(rec.WorkDir, path) {
				c.Launch = append(c.Launch, fmt.Sprintf("%s (%s)", rec.ID, agentSessionState(rec)))
				if agentSessionState(rec) == string(agentsession.StatusRunning) {
					c.RunnerUse = fmt.Sprintf("yes: launch %s, runner PID %d", rec.ID, rec.RunnerPID)
				}
				if c.Confirmed {
					c.Reasons = append(c.Reasons, launchReasons(rec)...)
				}
			}
		}
		if recErr != nil {
			c.LaunchesUnknown = fmt.Sprintf("launch records cannot be read: %v", recErr)
			c.Reasons = append(c.Reasons, c.LaunchesUnknown+"; a launch may still need it")
		} else if len(unreadable) > 0 {
			c.LaunchesUnknown = "some launch records cannot be read: " + strings.Join(unreadable, "; ")
			c.Reasons = append(c.Reasons, c.LaunchesUnknown+"; a launch may still need it")
		}
		if c.RunnerUse == "" {
			c.RunnerUse = "unknown (this list does not look for a running pr-loop or issue-loop, and an --observe handoff may not be recorded yet)"
		}
		panes, err := panesInCheckout(ctx, ex, path)
		if err != nil {
			c.PanesUnknown = err.Error()
			c.Reasons = append(c.Reasons, fmt.Sprintf("cannot check for panes using it: %v", err))
		}
		c.Panes = panes
		if len(panes) > 0 {
			c.Reasons = append(c.Reasons, fmt.Sprintf("pane %s is working in it", strings.Join(panes, ", ")))
		}
		if !c.Confirmed {
			c.Reasons = append([]string{"unknown: tmux-ai cannot confirm it created this directory (no tmux-ai marker inside; an older checkout has none, and a directory at a reused path or one that is not tmux-ai's does not either); do not remove it unless you recognize it"}, c.Reasons...)
		} else if len(c.Reasons) == 0 {
			if len(c.Launch) == 0 {
				c.Reasons = append(c.Reasons, "unknown: no launch record and no pane inside it, so tmux-ai cannot say why it is here or whether anything uses it")
			} else {
				c.Reasons = append(c.Reasons, "unknown: no saved launch needs it and no pane is inside it, but tmux-ai cannot say whether anything else uses it")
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
		created := "yes (tmux-ai marker inside)"
		if !c.Confirmed {
			created = "unknown (no tmux-ai marker inside)"
		}
		fmt.Fprintf(w, "Created by tmux-ai:\t%s\n", created)
		launches := "none"
		if len(c.Launch) > 0 {
			launches = strings.Join(c.Launch, ", ")
		}
		if c.LaunchesUnknown != "" {
			launches = "unknown (" + c.LaunchesUnknown + ")"
			if len(c.Launch) > 0 {
				launches = strings.Join(c.Launch, ", ") + "; others unknown (" + c.LaunchesUnknown + ")"
			}
		}
		fmt.Fprintf(w, "Launches:\t%s\n", launches)
		panes := "no"
		if c.PanesUnknown != "" {
			panes = "unknown (" + c.PanesUnknown + ")"
		} else if len(c.Panes) > 0 {
			panes = "yes: " + strings.Join(c.Panes, ", ")
		}
		fmt.Fprintf(w, "Runner using it:\t%s\n", c.RunnerUse)
		fmt.Fprintf(w, "Pane inside:\t%s\n", panes)
		fmt.Fprintf(w, "Why it is here:\t%s\n", strings.Join(c.Reasons, "; "))
		if err := w.Flush(); err != nil {
			return err
		}
	}
	fmt.Fprintln(out, "\nThis list only reads; tmux-ai never deletes a checkout. It cannot see a running loop: before you remove one yourself, check that no pr-loop or issue-loop is running and no pane or agent uses it.")
	return nil
}

// manualCleanupHint is the line that points at the list of dedicated checkouts.
func manualCleanupHint(checkout string) string {
	return fmt.Sprintf("List dedicated checkouts with their state: tmux-ai agent-sessions checkouts (%s). Before you remove it yourself, check that no pr-loop or issue-loop is running and no pane or agent uses it.", shellQuote(checkout))
}

// newCheckoutsCommand builds the agent-sessions checkouts subcommand.
func newCheckoutsCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "checkouts",
		Short: "List the dedicated checkouts of pr-loop and issue-loop (read only)",
		Long: `List the dedicated clones that pr-loop and issue-loop created: path,
size, saved launches and their state, whether a pane is working in it, and why
why it is listed. A directory is shown as created by tmux-ai only when the tmux-ai
marker is inside it now. A fact that cannot be determined is shown as unknown with the reason.

The command only reads. It never deletes a checkout or changes a file or a
launch record; remove a checkout yourself only after checking that no loop, pane or agent uses it.`,
		Args:        cobra.NoArgs,
		Annotations: map[string]string{noLLMAnnotation: "true"},
		RunE: func(cmd *cobra.Command, _ []string) error {
			return listManagedCheckoutsTo(cmd.Context(), tmux.NewExecutor(), cmd.OutOrStdout())
		},
	}
}
