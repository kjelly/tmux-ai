package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"unicode"

	"github.com/junegunn/fzf/src"
	"golang.org/x/term"
)

func loopTerminal(in io.Reader) bool {
	f, ok := in.(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}

func selectLoopNumbers(ctx context.Context, kind, repo string, out io.Writer, pick func(string, []string) ([]string, error)) ([]int, error) {
	return selectForgeNumbers(ctx, forgeFor(ctx), kind, repo, out, pick)
}
func selectForgeNumbers(ctx context.Context, f repositoryForge, kind, repo string, out io.Writer, pick func(string, []string) ([]string, error)) ([]int, error) {
	items, err := f.list(ctx, kind, repo)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		fmt.Fprintf(out, "No open %ss found.\n", kind)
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

func pickLoopItems(kind string, rows []string) ([]string, error) {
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

func (githubForge) list(ctx context.Context, kind, repo string) ([]loopItem, error) {
	args := []string{strings.ToLower(kind), "list", "--state", "open", "--limit", "100", "--json", "number,title"}
	if repo != "" {
		args = append(args, "--repo", repo)
	}
	data, err := runPRCheckoutCommand(ctx, "", "gh", args...)
	if err != nil {
		return nil, err
	}
	var items []loopItem
	if err := json.Unmarshal(data, &items); err != nil {
		return nil, fmt.Errorf("decode gh %s list: %w", strings.ToLower(kind), err)
	}
	return items, nil
}
