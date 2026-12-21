package cmd

import (
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func TestSelectLoopAgents(t *testing.T) {
	cfg := userConfig{
		Agents: map[string]agentPreset{
			"alpha": {Command: "codex"},
			"beta":  {Command: "pi", Mode: "pi"},
		},
		Loop: loopDefaults{Agent: "beta", Reviewer: "alpha"},
	}
	for _, issues := range []bool{false, true} {
		t.Run(map[bool]string{false: "pr", true: "issue"}[issues], func(t *testing.T) {
			cmd := &cobra.Command{}
			var o prLoopOptions
			flags := cmd.Flags()
			flags.StringVar(&o.ReadyAgent, "ready-agent", "", "")
			flags.StringArrayVar(&o.ReviewAgents, "review-agent", nil, "")
			var issue string
			if issues {
				flags.StringVar(&issue, "issue-agent", "", "")
				o.SAPlan = "auto"
			}
			steps := []string{"Draft reviewer", "\tBack", "Ready", "alpha", "Add supplemental review", "beta", "Continue"}
			if issues {
				steps = slices.Insert(steps, 4, "Issue implementation", "alpha")
			}
			ok, err := o.selectLoopAgents(cmd, cfg, "", issues, false, func(prompt string, rows []string) (int, error) {
				if len(steps) == 0 {
					t.Fatalf("extra menu %s", prompt)
				}
				next := steps[0]
				steps = steps[1:]
				if prompt == "Agents" {
					screen := strings.Join(strings.Fields(strings.Join(rows, " ")), " ")
					if !strings.HasPrefix(screen, "Continue with these agents Draft beta") || strings.Contains(screen, "SA planning") != issues || strings.Contains(screen, "Issue implementation") != issues {
						t.Fatalf("unexpected roles %s", screen)
					}
					if next == "Continue" && (!strings.Contains(screen, "Ready alpha") || !strings.Contains(screen, "Scope reviewer alpha") || issues && !strings.Contains(screen, "SA planning alpha")) {
						t.Fatalf("stale inherited role: %s", screen)
					}
				} else if prompt == "Ready" && !slices.Equal(rows, []string{"beta", "alpha", "\tBack"}) {
					t.Fatalf("default preset not first: %v", rows)
				}
				return slices.IndexFunc(rows, func(row string) bool { return strings.HasPrefix(row, next) }), nil
			})
			if err != nil || !ok || len(steps) != 0 {
				t.Fatalf("selection: %v %v, remaining %v", ok, err, steps)
			}
			got, err := o.resolveAgents(cfg, "", issue, issues, flags.Changed)
			if err != nil || o.DraftAgent != "pi" || o.DraftAgentMode != "pi" || o.ReadyAgent != "codex" || issues && got != "codex" || !slices.Equal(o.ReviewAgents, []string{"pi"}) || o.reviewOptions(0).ReviewAgentMode != "pi" {
				t.Fatalf("resolved options: %+v, issue %q, err %v", o, got, err)
			}
		})
	}
}

func TestAgentMenuDefaultsAndCancel(t *testing.T) {
	cfg := userConfig{Agents: map[string]agentPreset{"a": {Command: "pi"}}}
	for _, tc := range []struct {
		name     string
		local    bool
		defaults loopDefaults
		want     []string
		absent   []string
	}{
		{"missing defaults", false, loopDefaults{}, []string{"Draft", "Ready", "(unset)"}, []string{"Continue"}},
		{"local", true, loopDefaults{Agent: "a"}, []string{"Continue", "Draft reviewer", "Issue implementation"}, []string{"Scope reviewer", "SA planning", "supplemental"}},
		{"off", false, loopDefaults{Agent: "a", SAPlan: "off", Issue: "inline private"}, []string{"Continue", "(inline command)", "Scope reviewer"}, []string{"SA planning", "private"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg.Loop = tc.defaults
			cmd := newIssueLoopCommand()
			o := prLoopOptions{SAPlan: "auto"}
			calls := 0
			ok, err := o.selectLoopAgents(cmd, cfg, "", true, tc.local, func(prompt string, rows []string) (int, error) {
				calls++
				if calls == 1 {
					screen := strings.Join(rows, "\n")
					for _, s := range tc.want {
						if !strings.Contains(screen, s) {
							t.Errorf("missing %s in %s", s, screen)
						}
					}
					for _, s := range tc.absent {
						if strings.Contains(screen, s) {
							t.Errorf("unexpected %s in %s", s, screen)
						}
					}
					return slices.IndexFunc(rows, func(row string) bool { return strings.HasPrefix(row, "Draft ") }), nil
				}
				return -1, nil
			})
			if err != nil || ok || calls != 2 || cmd.Flags().Changed("draft-agent") {
				t.Fatalf("cancel: %v %v calls=%d", ok, err, calls)
			}
		})
	}
}

func TestSelectAgentsRequiresTerminal(t *testing.T) {
	for _, flag := range []string{"-a", "--select-agents"} {
		for _, cmd := range []*cobra.Command{newPRLoopCommand(), newIssueLoopCommand()} {
			cmd.SetArgs([]string{"1", "--forge", "github", flag})
			cmd.SetIn(strings.NewReader(""))
			cmd.SetErr(io.Discard)
			cmd.SetOut(io.Discard)
			if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "--select-agents requires an interactive terminal") {
				t.Fatalf("%s %s: %v", cmd.Name(), flag, err)
			}
		}
	}
}
