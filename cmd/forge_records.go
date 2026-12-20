package cmd

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/llmore/tmux-ai/internal/localforge"
	"github.com/spf13/cobra"
)

func init() {
	rootCmd.AddCommand(recordCommand("issue"), recordCommand("pr"))
}

func recordCommand(kind string) *cobra.Command {
	var backend string
	var asJSON bool
	group := &cobra.Command{Use: kind, Short: "Manage local " + kind + " records"}
	group.PersistentFlags().StringVar(&backend, "forge", "", "Select local explicitly to use the local store")
	group.PersistentFlags().BoolVar(&asJSON, "json", false, "Print records as JSON")
	actions := []string{"create", "view", "list", "comment", "close"}
	if kind == "pr" {
		actions = append(actions, "ready", "draft")
	} else {
		actions = append(actions, "resolve-pr")
	}
	for _, action := range actions {
		use, args := action+" NUMBER", cobra.ExactArgs(1)
		if action == "create" || action == "list" {
			use, args = action, cobra.NoArgs
		}
		sub := &cobra.Command{Use: use, Args: args, Annotations: map[string]string{noLLMAnnotation: "true"}}
		var op, state string
		var request localforge.Request
		flags := sub.Flags()
		if action == "list" {
			flags.StringVar(&state, "state", "open", "Filter by state (open includes draft and ready PRs), or all")
		}
		if action == "create" {
			flags.StringVar(&request.Title, "title", "", "Record title")
			if kind == "pr" {
				flags.StringVar(&request.Head, "head", "", "Source branch in the bare repository")
				flags.StringVar(&request.Base, "base", "", "Target branch (default: initialized base)")
				flags.BoolVar(&request.Draft, "draft", false, "Create a Draft PR")
				flags.IntSliceVar(&request.Closes, "closes", nil, "Issues to close on merge")
				flags.IntSliceVar(&request.References, "references", nil, "Referenced issues without closing them")
			}
		}
		if action == "create" || action == "comment" {
			flags.StringVar(&request.Body, "body", "", "Description or comment")
		}
		if action != "view" && action != "list" && action != "resolve-pr" {
			flags.StringVar(&op, "operation-id", "", "Reuse this ID only for retries of the same operation")
		}
		sub.RunE = func(cmd *cobra.Command, args []string) error {
			if backend != "local" {
				return fmt.Errorf("invalid_input: use --forge local for local records")
			}
			if flags.Changed("operation-id") && strings.TrimSpace(op) == "" {
				return fmt.Errorf("invalid_input: empty operation ID")
			}
			q := request
			q.Kind, q.Action = kind, action
			if len(args) > 0 {
				n, err := strconv.Atoi(args[0])
				if err != nil || n < 1 {
					return fmt.Errorf("invalid_input: expected a positive %s number", kind)
				}
				q.Number = n
			}
			ctx := cmd.Context()
			store, err := localforge.Open(ctx, ".")
			if err != nil {
				return err
			}
			defer store.Close()
			out := cmd.OutOrStdout()
			if action == "list" {
				rows, err := store.List(ctx, kind, state)
				if err != nil {
					return err
				}
				if asJSON {
					return json.NewEncoder(out).Encode(rows)
				}
				for _, r := range rows {
					if _, err := fmt.Fprintf(out, "#%d\t%s\t%s\n", r.Number, r.State, r.Title); err != nil {
						return err
					}
				}
				return nil
			}
			var r localforge.Record
			if action == "resolve-pr" {
				r, err = store.ResolvePR(ctx, q.Number)
			} else {
				r, err = store.Apply(ctx, q, op)
			}
			if err != nil {
				return err
			}
			if asJSON {
				return json.NewEncoder(out).Encode(r)
			}
			var b strings.Builder
			fmt.Fprintf(&b, "%s #%d [%s] %s\n", r.Kind, r.Number, r.State, r.Title)
			if r.Head != "" {
				fmt.Fprintf(&b, "%s (%s) -> %s (%s)\n", r.Head, r.HeadOID, r.Base, r.BaseOID)
			}
			if r.Body != "" {
				fmt.Fprintln(&b, r.Body)
			}
			for _, l := range r.Links {
				fmt.Fprintf(&b, "PR #%d %s issue #%d\n", l.PR, l.Relation, l.Issue)
			}
			for _, c := range r.Comments {
				fmt.Fprintf(&b, "comment #%d: %s\n", c.ID, c.Body)
			}
			_, err = fmt.Fprint(out, b.String())
			return err
		}
		group.AddCommand(sub)
	}
	return group
}
