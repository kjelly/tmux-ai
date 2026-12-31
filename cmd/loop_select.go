package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/junegunn/fzf/src"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"golang.org/x/term"
)

const maxLoopSelectItems = 100

var loopTerminal = func(in io.Reader) bool {
	f, ok := in.(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}

func pickLoopNumbers(cmd *cobra.Command, f repositoryForge, kind, repo, excludeLabel string) ([]int, error) {
	numbers, err := selectForgeNumbers(cmd.Context(), f, kind, repo, excludeLabel, cmd.ErrOrStderr(), pickLoopItems)
	if err == nil && len(numbers) > 0 {
		printLoopRerun(cmd, numbers)
	}
	return numbers, err
}

// Use the flags updated by the agent menu, before preset expansion. Replay
// concrete numbers even when the original input came from stdin or a file.
func printLoopRerun(cmd *cobra.Command, numbers []int) {
	observe, _ := cmd.Flags().GetBool("observe")
	fmt.Fprintln(cmd.ErrOrStderr(), "Rerun:", loopRerunCommand(cmd, numbers, observe))
}

func loopRerunCommand(cmd *cobra.Command, numbers []int, observe bool) string {
	args := []string{"tmux-ai", cmd.Name()}
	for _, n := range numbers {
		args = append(args, strconv.Itoa(n))
	}
	cmd.Flags().Visit(func(f *pflag.Flag) {
		if f.Name == "observe" || f.Name == "select-agents" || f.Name == "file" {
			return
		}
		if f.Name == "acceptance-command" && f.Value.String() != "" {
			// Never echo command text, including during interactive previews.
			args = append(args, "--acceptance-command", "<restore original acceptance command>")
			return
		}
		flag := "--" + f.Name
		if values, ok := f.Value.(pflag.SliceValue); ok {
			for _, value := range values.GetSlice() {
				args = append(args, flag, value)
			}
		} else if f.Value.Type() == "bool" {
			if f.Value.String() == "false" {
				flag += "=false"
			}
			args = append(args, flag)
		} else {
			args = append(args, flag, f.Value.String())
		}
	})
	if observe {
		args = append(args, "--observe")
	}
	return shellJoin(args)
}

// Foreground retries use the original selection, not the expanded dependency
// rounds or the PR numbers resolved from issues. Server jobs have their own cursor.
type loopRetry struct {
	done   map[int]bool
	resume int
}

func (r *loopRetry) complete(n int) {
	if r != nil {
		r.done[n] = true
	}
}

func (r *loopRetry) failure(cmd *cobra.Command, numbers []int, err error) error {
	if err == nil {
		return nil
	}
	if isWrongTarget(err) {
		return err
	}
	var remaining []int
	for _, n := range numbers {
		if !r.done[n] {
			remaining = append(remaining, n)
		}
	}
	if len(remaining) == 0 {
		return fmt.Errorf("%w\nAll %d items finished. No items to rerun.", err, len(numbers))
	}
	observe, _ := cmd.Flags().GetBool("observe")
	observe = observe && remaining[0] == numbers[0]
	finished := len(numbers) - len(remaining)
	if r.resume != 0 && !r.done[r.resume] {
		// A saved Draft handoff must be observed first, even if earlier
		// items were deferred. Never transfer --observe to another item.
		remaining = append([]int{r.resume}, slices.DeleteFunc(remaining, func(n int) bool { return n == r.resume })...)
		observe = true
	}
	return fmt.Errorf("%w\n%d of %d items finished. %d remaining. Check for active agents before retrying.\nRerun: %s",
		err, finished, len(numbers), len(remaining), loopRerunCommand(cmd, remaining, observe))
}

func loopItemHasLabel(item loopItem, label string) bool {
	if label == "" {
		return false
	}
	for _, current := range item.Labels {
		if strings.EqualFold(current, label) {
			return true
		}
	}
	return false
}

func filterLoopItems(items []loopItem, excludeLabel string, limit int) []loopItem {
	filtered := make([]loopItem, 0, len(items))
	for _, item := range items {
		if loopItemHasLabel(item, excludeLabel) {
			continue
		}
		filtered = append(filtered, item)
		if limit > 0 && len(filtered) >= limit {
			break
		}
	}
	return filtered
}

func selectForgeNumbers(ctx context.Context, f repositoryForge, kind, repo, excludeLabel string, out io.Writer, pick func(string, []string) ([]string, error)) ([]int, error) {
	items, err := f.list(ctx, kind, repo, excludeLabel)
	if err != nil {
		return nil, err
	}
	items = filterLoopItems(items, excludeLabel, maxLoopSelectItems)
	if len(items) == 0 {
		if excludeLabel != "" {
			fmt.Fprintf(out, "No open %ss found without label %q.\n", kind, excludeLabel)
		} else {
			fmt.Fprintf(out, "No open %ss found.\n", kind)
		}
		return nil, nil
	}
	rows := make([]string, 0, len(items))
	numbers := make(map[string]string, len(items))
	for _, item := range items {
		if item.Number <= 0 {
			return nil, fmt.Errorf("invalid %s number %d", kind, item.Number)
		}
		title := strings.Map(func(r rune) rune {
			if !unicode.IsPrint(r) {
				return ' '
			}
			return r
		}, item.Title)
		number := strconv.Itoa(item.Number)
		row := "#" + number + "  " + title
		rows = append(rows, row)
		numbers[row] = number
	}
	selected, err := pick(kind, rows)
	if err != nil {
		return nil, err
	}
	chosen := make([]string, 0, len(selected))
	for _, row := range selected {
		number, ok := numbers[row]
		if !ok {
			return nil, fmt.Errorf("unexpected %s selection", kind)
		}
		chosen = append(chosen, number)
	}
	return parseLoopNumbers(chosen, kind, nil, nil)
}

var pickLoopItems = func(kind string, rows []string) ([]string, error) {
	return runLoopPicker(rows, "--multi", "--prompt", kind+"> ", "--header", "Tab: mark | Enter: confirm | Esc: cancel")
}

func runLoopPicker(rows []string, args ...string) ([]string, error) {
	// Ignore FZF_DEFAULT_OPTS so --filter and --select-1 cannot bypass confirmation.
	opts, err := fzf.ParseOptions(false, append([]string{"--layout=reverse"}, args...))
	if err != nil {
		return nil, err
	}
	// Run is synchronous. Buffer both channels for the entire list, including select-all.
	opts.Input = make(chan string, len(rows))
	opts.Output = make(chan string, len(rows))
	for _, row := range rows {
		opts.Input <- row
	}
	close(opts.Input)
	code, err := fzf.Run(opts)
	if err != nil {
		return nil, fmt.Errorf("fzf: %w", err)
	}
	switch code {
	case fzf.ExitInterrupt, fzf.ExitNoMatch:
		return nil, nil
	case fzf.ExitOk:
		close(opts.Output)
		var selected []string
		for row := range opts.Output {
			selected = append(selected, row)
		}
		return selected, nil
	default:
		return nil, fmt.Errorf("fzf exited with status %d", code)
	}
}

func (githubForge) list(ctx context.Context, kind, repo, excludeLabel string) ([]loopItem, error) {
	args := []string{strings.ToLower(kind), "list", "--state", "open", "--limit", strconv.Itoa(maxLoopSelectItems), "--json", "number,title,labels"}
	if excludeLabel != "" {
		args = append(args, "--search", `-label:"`+excludeLabel+`"`)
	}
	if repo != "" {
		args = append(args, "--repo", repo)
	}
	data, err := runPRCheckoutCommand(ctx, "", "gh", args...)
	if err != nil {
		return nil, err
	}
	var raw []struct {
		Number int    `json:"number"`
		Title  string `json:"title"`
		Labels []struct {
			Name string `json:"name"`
		} `json:"labels"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("decode gh %s list: %w", strings.ToLower(kind), err)
	}
	items := make([]loopItem, 0, len(raw))
	for _, entry := range raw {
		labels := make([]string, 0, len(entry.Labels))
		for _, label := range entry.Labels {
			labels = append(labels, label.Name)
		}
		items = append(items, loopItem{Number: entry.Number, Title: entry.Title, Labels: labels})
	}
	return items, nil
}
