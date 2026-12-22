package cmd

import (
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func TestLoopFlagNames(t *testing.T) {
	for _, cmd := range []*cobra.Command{newPRLoopCommand(), newIssueLoopCommand()} {
		t.Run(cmd.Name(), func(t *testing.T) {
			flags := cmd.Flags()
			args := []string{"-R", "owner/repo", "-A", "codex", "-d", "pi", "-r", "agy", "-f", "items.txt",
				"-b", "-n", "-o", "-w", "-I", "-c", "-p", "5s", "-t", "1h", "-m", "12", "-a"}
			want := map[string]string{
				"repo": "owner/repo", "agent": "codex", "draft": "pi", "ready": "agy", "file": "[items.txt]",
				"background": "true", "dry-run": "true", "observe": "true", "watch": "true", "isolated": "true",
				"wait-ci": "true", "poll": "5s", "phase-timeout": "1h0m0s", "max-review-rounds": "12", "select-agents": "true",
			}
			if cmd.Name() == "issue-loop" {
				args = append(args, "-i", "omp")
				want["issue"] = "omp"
			} else if flags.Lookup("issue") != nil || flags.Lookup("sa") != nil || flags.ShorthandLookup("i") != nil {
				t.Fatal("pr-loop exposes issue-only roles")
			}
			if err := cmd.ParseFlags(args); err != nil {
				t.Fatal(err)
			}
			for name, value := range want {
				if f := flags.Lookup(name); f == nil || !f.Changed || f.Value.String() != value {
					t.Errorf("--%s: got %v, want %q", name, f, value)
				}
			}
		})
	}
}

func TestLoopLegacyFlags(t *testing.T) {
	for _, cmd := range []*cobra.Command{newPRLoopCommand(), newIssueLoopCommand()} {
		t.Run(cmd.Name(), func(t *testing.T) {
			flags := cmd.Flags()
			if err := cmd.ParseFlags([]string{"--draft-agent=pi", "-d", "codex", "--ready", "omp", "--ready-agent", "agy",
				"--review-agent", "first", "--extra-review", "second", "--watch-pane", "--watch=false"}); err != nil {
				t.Fatal(err)
			}
			if draft, _ := flags.GetString("draft"); draft != "codex" {
				t.Errorf("draft = %q", draft)
			}
			if ready, _ := flags.GetString("ready"); ready != "agy" {
				t.Errorf("ready = %q", ready)
			}
			if reviews, _ := flags.GetStringArray("extra-review"); !slices.Equal(reviews, []string{"first", "second"}) {
				t.Errorf("supplemental reviews = %v", reviews)
			}
			if watch, err := flags.GetBool("watch"); err != nil || watch || !flags.Changed("watch") {
				t.Errorf("watch = %v, %v", watch, err)
			}
			help := cmd.UsageString()
			for old, name := range map[string]string{
				"draft-agent": "draft", "ready-agent": "ready", "issue-agent": "issue",
				"reviewer-agent": "reviewer", "scope-agent": "scope", "sa-agent": "sa", "review-agent": "extra-review",
				"isolated-checkout": "isolated", "wait-draft-ci": "wait-ci", "watch-pane": "watch", "poll-interval": "poll",
			} {
				if cmd.Name() == "pr-loop" && (strings.HasPrefix(old, "issue-") || strings.HasPrefix(old, "sa-")) {
					continue
				}
				if f := flags.Lookup(old); f == nil || f != flags.Lookup(name) || f.Name != name {
					t.Errorf("--%s does not resolve to --%s", old, name)
				}
				if strings.HasSuffix(old, "-agent") {
					if f := flags.Lookup(old + "-mode"); f == nil || f.Name != name+"-mode" {
						t.Errorf("--%s-mode does not resolve to --%s-mode", old, name)
					}
				}
				if strings.Contains(help, "--"+old) || !strings.Contains(help, "--"+name) {
					t.Errorf("expected help to show --%s and hide --%s", name, old)
				}
			}
		})
	}
}
