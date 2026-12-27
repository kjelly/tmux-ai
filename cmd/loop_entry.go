package cmd

import (
	"errors"
	"fmt"
	"slices"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

func init() { rootCmd.AddCommand(newLoopEntryCommand()) }

var loopEntryRows = []string{
	"Issue  implement issues, then process their PRs (issue-loop)",
	"PR     process existing pull requests (pr-loop)",
}

// Returns true for issues. ok is false when the menu is cancelled.
var pickLoopEntry = func() (issues, ok bool, err error) {
	selected, err := runLoopPicker(loopEntryRows, "--cycle", "--bind", "tab:down,space:accept",
		"--prompt", "Loop> ", "--header", "↑↓/Tab: move | Enter/Space: select | Esc: cancel")
	if err != nil || len(selected) == 0 {
		return false, false, err
	}
	i := slices.Index(loopEntryRows, selected[0])
	if i < 0 {
		return false, false, errors.New("unexpected loop selection")
	}
	return i == 0, true, nil
}

// loop only chooses the entry. It accepts the flags of both loops and hands
// the ones that were set to a real pr-loop or issue-loop command, so rerun
// hints, job kinds and every later decision stay with that command.
func newLoopEntryCommand() *cobra.Command {
	command := &cobra.Command{
		Use:         "loop [<number>... | - | --file PATH]",
		Short:       "Choose Issue or PR, then run issue-loop or pr-loop",
		Annotations: map[string]string{noLLMAnnotation: "true"},
		Long: `Choose in a menu whether to process Issues or PRs, then run issue-loop or
pr-loop with the same numbers and flags. Everything after the choice,
including number and agent menus, rerun hints and background jobs, belongs
to that command; see its --help for details.
After selection, Ctrl+C requests a safe stop. A second Ctrl+C forces cancellation.
Flags marked "Issue only" or "PR only" are rejected for the other choice.
The menu requires an interactive terminal. In scripts, call issue-loop or
pr-loop directly.`,
		Example: `  tmux-ai loop
  tmux-ai loop 12 15 -R owner/repo -A codex -n`,
		Args: func(cmd *cobra.Command, args []string) error {
			// Numbers piped through "-" leave the menu on the controlling terminal.
			if !slices.Contains(args, "-") && !loopTerminal(cmd.InOrStdin()) {
				return errors.New("loop requires an interactive terminal to choose Issue or PR; use issue-loop or pr-loop instead")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			issues, ok, err := pickLoopEntry()
			if err != nil || !ok {
				return err
			}
			target := newLoopCommand(issues)
			target.SetContext(cmd.Context())
			target.SetIn(cmd.InOrStdin())
			target.SetOut(cmd.OutOrStdout())
			target.SetErr(cmd.ErrOrStderr())
			flags := target.Flags()
			cmd.Flags().Visit(func(f *pflag.Flag) {
				if err != nil || f.Name == "help" {
					return
				}
				if flags.Lookup(f.Name) == nil {
					err = fmt.Errorf("--%s is not available in %s", f.Name, target.Name())
					return
				}
				if values, ok := f.Value.(pflag.SliceValue); ok {
					for _, value := range values.GetSlice() {
						if err = flags.Set(f.Name, value); err != nil {
							return
						}
					}
					return
				}
				err = flags.Set(f.Name, f.Value.String())
			})
			if err != nil {
				return err
			}
			if err := target.Args(target, args); err != nil {
				return err
			}
			return target.RunE(target, args)
		},
	}
	flags := command.Flags()
	flags.SetNormalizeFunc(normalizeLoopFlag)
	issue, pr := newLoopCommand(true).Flags(), newLoopCommand(false).Flags()
	issue.VisitAll(func(f *pflag.Flag) {
		if pr.Lookup(f.Name) == nil {
			f.Usage += " (Issue only)"
		}
		flags.AddFlag(f)
	})
	pr.VisitAll(func(f *pflag.Flag) {
		if flags.Lookup(f.Name) == nil {
			f.Usage += " (PR only)"
			flags.AddFlag(f)
		}
	})
	command.AddCommand(newHistoryCommand("stats", "Summarize local background tasks and independent reviews offline", readLoopHistory, summarizeLoopHistory))
	command.AddCommand(newHistoryCommand("failures", "Rank local task and review failures by frequency and time to the next review", readLoopHistory, summarizeLoopFailures))
	command.AddCommand(newHistoryCommand("retro", "Rank repeated rejections and time to the next review offline", readReviewHistory, summarizeRetro))
	command.AddCommand(newTimelineCommand())
	return command
}
