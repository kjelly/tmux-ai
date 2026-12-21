package cmd

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode"

	"github.com/spf13/cobra"
)

func pickAgentRow(prompt string, rows []string) (int, error) {
	header := "↑↓/Tab: move | Enter/Space: select | Esc: cancel"
	bind := "tab:down,space:accept"
	if prompt != "Agents" {
		header += " | Backspace: back"
		bind += ",backward-eof:last+accept"
	}
	selected, err := runLoopPicker(rows, "--cycle", "--bind", bind, "--prompt", prompt+"> ", "--header", header)
	if err != nil || len(selected) == 0 {
		return -1, err
	}
	i := slices.Index(rows, selected[0])
	if i < 0 {
		return -1, fmt.Errorf("unexpected agent selection")
	}
	return i, nil
}

type agentMenuRole struct {
	flag, label, value string
}

// Preview the same inheritance as dispatch, keeping preset names unexpanded.
// Recompute after each edit so changing Ready also updates inherited roles.
func (o prLoopOptions) agentMenuRoles(cmd *cobra.Command, cfg userConfig, shared string, issues, local bool) ([]agentMenuRole, error) {
	flags := cmd.Flags()
	var issue string
	if issues {
		issue, _ = flags.GetString("issue-agent")
	}
	cfg.Agents = nil
	o.agentSources = nil
	issue, err := o.resolveAgents(cfg, shared, issue, issues, flags.Changed)
	if err != nil {
		return nil, err
	}
	roles := []agentMenuRole{
		{"draft-agent", "Draft", o.DraftAgent},
		{"ready-agent", "Ready", o.ReadyAgent},
	}
	if issues {
		roles = append(roles, agentMenuRole{"issue-agent", "Issue implementation", cmp.Or(issue, o.DraftAgent)})
	}
	if local || !flags.Changed("draft-command") {
		roles = append(roles, agentMenuRole{"reviewer-agent", "Draft reviewer", o.Reviewer.Program})
	}
	if !local {
		if !flags.Changed("draft-command") {
			roles = append(roles, agentMenuRole{"scope-agent", "Scope reviewer", o.Scope.Program})
		}
		if issues && o.SAPlan != "off" {
			roles = append(roles, agentMenuRole{"sa-agent", "SA planning", o.SA.Program})
		}
		roles = append(roles, agentMenuRole{"review-agent", "Add supplemental review", ""})
	}
	if o.DraftAgent != "" && o.ReadyAgent != "" {
		roles = append([]agentMenuRole{{label: "Continue with these agents"}}, roles...)
	}
	return roles, nil
}

func (o *prLoopOptions) selectLoopAgents(cmd *cobra.Command, cfg userConfig, shared string, issues, local bool, pick func(string, []string) (int, error)) (bool, error) {
	if cmd.Flags().Changed("draft-pane") || cmd.Flags().Changed("ready-pane") {
		return false, fmt.Errorf("--select-agents cannot be combined with --draft-pane or --ready-pane")
	}
	names := slices.Sorted(maps.Keys(cfg.Agents))
	if len(names) == 0 {
		return false, fmt.Errorf("--select-agents requires presets in the config's agents section")
	}
	for _, name := range names {
		if strings.TrimSpace(name) == "" || strings.IndexFunc(name, unicode.IsControl) >= 0 {
			return false, fmt.Errorf("invalid agent preset name %q", name)
		}
	}
	// Only display preset names. Inline commands may include credentials.
	display := func(value string) string {
		if value == "" {
			return "(unset)"
		}
		if _, ok := cfg.Agents[value]; ok {
			return value
		}
		return "(inline command)"
	}
	for {
		roles, err := o.agentMenuRoles(cmd, cfg, shared, issues, local)
		if err != nil {
			return false, err
		}
		rows := make([]string, len(roles))
		for i, r := range roles {
			if r.flag == "" {
				rows[i] = r.label
				continue
			}
			value := display(r.value)
			if r.flag == "review-agent" {
				reviews := make([]string, len(o.ReviewAgents))
				for j, name := range o.ReviewAgents {
					reviews[j] = display(name)
				}
				value = cmp.Or(strings.Join(reviews, ", "), "(none)")
			}
			rows[i] = fmt.Sprintf("%-24s  %s", r.label, value)
		}
		i, err := pick("Agents", rows)
		if err != nil || i < 0 {
			return false, err
		}
		role := roles[i]
		if role.flag == "" {
			return true, nil
		}
		choices := slices.Clone(names)
		if j := slices.Index(choices, role.value); j > 0 {
			choices = append([]string{role.value}, slices.Delete(choices, j, j+1)...)
		}
		// Backspace with an empty query selects this last row. Preset names
		// cannot contain tabs, so even a preset named "Back" stays distinct.
		choices = append(choices, "\tBack")
		j, err := pick(role.label, choices)
		if err != nil || j < 0 {
			return false, err
		}
		if j == len(choices)-1 {
			continue
		}
		// Setting a role flag uses the normal preset, mode and background job path.
		if err := cmd.Flags().Set(role.flag, choices[j]); err != nil {
			return false, err
		}
	}
}
