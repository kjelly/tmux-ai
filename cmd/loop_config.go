package cmd

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

type agentPreset struct {
	Command string `yaml:"command"`
	Mode    string `yaml:"mode"`
}

type loopDefaults struct {
	SystemOneModel    string         `yaml:"system_one_model"`
	DiagnoseIdleAfter *time.Duration `yaml:"diagnose_idle_after"`
	Agent             string         `yaml:"agent"`
	Draft             string         `yaml:"draft_agent"`
	Ready             string         `yaml:"ready_agent"`
	Issue             string         `yaml:"issue_agent"`
	Reviewer          string         `yaml:"reviewer_agent"`
	Scope             string         `yaml:"scope_agent"`
	SA                string         `yaml:"sa_agent"`
	SAPlan            string         `yaml:"sa_plan"`
	MaxParallel       *int           `yaml:"max_parallel"`
}

type userConfigKey struct{}

type reviewAgent struct {
	Program string
	Mode    string
}

// A missing role in an older saved job also inherits Ready.
func (a reviewAgent) withReady(o prLoopOptions) reviewAgent {
	if a.Program == "" {
		a.Program = o.ReadyAgent
		if a.Mode == "" {
			a.Mode = o.ReadyAgentMode
		}
	}
	return a
}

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
	for _, r := range []struct {
		role, configured string
		agent            *reviewAgent
	}{
		{"reviewer", defaults.Reviewer, &o.Reviewer},
		{"scope", defaults.Scope, &o.Scope},
		{"sa", defaults.SA, &o.SA},
	} {
		if r.role == "sa" && !issues {
			continue
		}
		a := r.agent
		if !changed(r.role+"-agent") && !changed("agent") {
			a.Program = r.configured
		}
		if a.Program == "" && !changed(r.role+"-agent") {
			fallback := reviewAgent{Program: o.ReadyAgent, Mode: o.ReadyAgentMode}
			if r.role == "sa" {
				fallback = o.Scope
			}
			a.Program = fallback.Program
			if !changed(r.role + "-agent-mode") {
				a.Mode = fallback.Mode
			}
			continue
		}
		if strings.TrimSpace(a.Program) == "" || strings.ContainsRune(a.Program, 0) {
			return "", fmt.Errorf("--%s-agent requires a nonempty command or preset name without NUL characters", r.role)
		}
		command, err := resolve(r.role, a.Program, &a.Mode)
		if err != nil {
			return "", err
		}
		a.Program = command
	}
	if issues {
		if !changed("sa-plan") && defaults.SAPlan != "" {
			o.SAPlan = defaults.SAPlan
		}
		switch o.SAPlan {
		case "off", "auto", "always":
		default:
			return "", fmt.Errorf("--sa-plan must be off, auto or always")
		}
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
