package cmd

import (
	"fmt"
	"slices"
	"strings"

	"github.com/llmore/tmux-ai/internal/agentsession"
)

type agentPreset struct {
	Command string   `yaml:"command"`
	Mode    string   `yaml:"mode"`
	Args    []string `yaml:"args"`
}

type loopDefaults struct {
	Agent string `yaml:"agent"`
	Draft string `yaml:"draft_agent"`
	Ready string `yaml:"ready_agent"`
	Issue string `yaml:"issue_agent"`
}

type userConfigKey struct{}

// Resolve before submitting a background job. Its worker must use the same
// commands and modes even if the user's config changes while it is queued.
func (o *prLoopOptions) resolveAgents(cfg userConfig, shared, issue string, issues bool, changed func(string) bool) (string, error) {
	if changed("agent") && strings.TrimSpace(shared) == "" {
		return "", fmt.Errorf("--agent requires a nonempty command or preset name")
	}
	defaults := cfg.Loop
	if changed("draft-pane") || changed("ready-pane") {
		defaults = loopDefaults{}
	}
	resolve := func(role, program string, mode *string) (string, error) {
		preset, ok := cfg.Agents[program]
		if !ok {
			return program, nil
		}
		command := strings.TrimSpace(preset.Command)
		if command == "" {
			return "", fmt.Errorf("agent preset %q requires a command", program)
		}
		if preset.Mode != "" && !changed(role+"-agent-mode") {
			*mode = preset.Mode
		}
		for _, arg := range preset.Args {
			if arg == agentsession.PromptPlaceholder {
				// ParseRun needs the literal token to recognize a prompt slot.
				command += " " + arg
			} else {
				command += " " + shellJoin([]string{arg})
			}
		}
		return command, nil
	}
	for _, r := range []struct {
		role, configured string
		program, mode    *string
	}{
		{"draft", defaults.Draft, &o.DraftAgent, &o.DraftAgentMode},
		{"ready", defaults.Ready, &o.ReadyAgent, &o.ReadyAgentMode},
	} {
		if !changed(r.role + "-agent") {
			switch {
			case changed("agent"):
				*r.program = shared
			case r.configured != "":
				*r.program = r.configured
			default:
				*r.program = defaults.Agent
			}
		}
		command, err := resolve(r.role, *r.program, r.mode)
		if err != nil {
			return "", err
		}
		*r.program = command
	}
	if issues {
		if !changed("issue-agent") && !changed("agent") {
			issue = defaults.Issue
		}
		if issue == "" && !changed("issue-agent-mode") {
			o.IssueAgentMode = o.DraftAgentMode
		}
		if issue != "" {
			var err error
			issue, err = resolve("issue", issue, &o.IssueAgentMode)
			if err != nil {
				return "", err
			}
		}
	}
	o.ReviewAgents = slices.Clone(o.ReviewAgents)
	for i, program := range o.ReviewAgents {
		mode := o.ReviewAgentMode
		command, err := resolve("review", program, &mode)
		if err != nil {
			return "", err
		}
		o.ReviewAgents[i] = command
		o.ReviewAgentModes = append(o.ReviewAgentModes, mode)
	}
	return issue, nil
}

// Older saved jobs only have a shared review mode.
func (o prLoopOptions) reviewOptions(i int) prLoopOptions {
	if i < len(o.ReviewAgentModes) {
		o.ReviewAgentMode = o.ReviewAgentModes[i]
	}
	return o
}
