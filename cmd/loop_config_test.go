package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func TestLoopConfigDryRun(t *testing.T) {
	dir := fakePRGH(t)
	saved := configPath
	t.Cleanup(func() { configPath = saved })
	configPath = filepath.Join(dir, "config.yaml")
	const yaml = `agents:
  pi-openai:
    command: direnv exec /env pi
    mode: pi
    args: [--provider, openai, --model, demo]
  oc:
    command: opencode
    mode: opencode
  templated:
    command: direnv exec /env pi -p {prompt}
  template-args:
    command: opencode run
    args: ["{prompt}", --model, demo]
  bad:
    command: pi
    mode: invalid
loop:
  agent: oc
  draft_agent: pi-openai
`
	if err := os.WriteFile(configPath, []byte(yaml), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		draft bool
		flags []string
		want  string
		fail  bool
	}{
		{"template preset", true, []string{"--draft-agent", "templated"}, "draft -> direnv exec /env pi -p {prompt}:", false},
		{"template in preset args", false, []string{"--agent", "template-args"}, "ready -> opencode run {prompt} --model demo:", false},
		{"template flag", false, []string{"--agent", "opencode run {prompt}"}, "ready -> opencode run {prompt}:", false},
		{"template review", false, []string{"--review-agent", "templated"}, "review agent 1: direnv exec /env pi -p {prompt}", false},
		{"draft default", true, nil, "draft -> direnv exec /env pi -p --provider openai --model demo:", false},
		{"shared config", false, nil, "ready -> opencode run:", false},
		{"command override", true, []string{"--agent", "pi -p"}, "draft -> pi -p:", false},
		{"preset override", false, []string{"--agent", "pi-openai"}, "ready -> direnv exec /env pi -p --provider openai --model demo:", false},
		{"role override", false, []string{"--agent", "pi-openai", "--ready-agent", "codex"}, "ready -> codex:", false},
		{"mode override", true, []string{"--draft-agent-mode", "auto"}, "draft -> direnv exec /env pi --provider openai --model demo:", false},
		{"mixed reviews", false, []string{"--review-agent", "oc", "--review-agent", "pi-openai"}, "review agent 1: opencode run\nWould launch review agent 2: direnv exec /env pi -p", false},
		{"prestarted panes", false, []string{"--draft-pane", "1", "--ready-pane", "2"}, "ready -> 2:", false},
		{"conflict", false, []string{"--agent", "codex", "--draft-pane", "1", "--ready-pane", "2"}, "choose either", true},
		{"bad mode", false, []string{"--ready-agent", "bad"}, "unknown agent mode", true},
		{"empty shared", false, []string{"--agent", " "}, "--agent requires", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := "false"
			if tc.draft {
				state = "true"
			}
			t.Setenv("TMUXAI_TEST_PR_JSON", `{"number":333,"state":"OPEN","isDraft":`+state+`}`)
			root := &cobra.Command{Use: "tmux-ai", PersistentPreRunE: loadAndApplyUserConfig}
			root.AddCommand(newPRLoopCommand())
			root.SetArgs(append([]string{"pr-loop", "333", "--repo", "owner/repo", "--stable-polls", "1", "--dry-run"}, tc.flags...))
			var out bytes.Buffer
			root.SetOut(&out)
			root.SetErr(&out)
			err := root.Execute()
			if (err != nil) != tc.fail || !strings.Contains(out.String(), tc.want) {
				t.Fatalf("want %q, got %v: %s", tc.want, err, &out)
			}
		})
	}
}

func TestIssueAgentDefaults(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	const gh = `#!/bin/sh
case "$1 $2" in
 'repo view') echo '{"id":"repo","url":"https://github.com/owner/repo","defaultBranchRef":{"name":"main"}}' ;;
 'api graphql') echo '{"data":{"node":{"issue":{"number":12,"url":"https://github.com/owner/repo/issues/12","state":"OPEN"}}}}' ;;
 *) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(gh), 0700); err != nil {
		t.Fatal(err)
	}
	saved := configPath
	configPath = filepath.Join(dir, "config.yaml")
	t.Cleanup(func() { configPath = saved })
	const defaults = `agents:
  pi-openai:
    command: direnv exec /env pi
    mode: pi
loop:
  draft_agent: pi-openai
  ready_agent: codex
`
	for _, tc := range []struct {
		name, config string
		flags        []string
		want         string
	}{
		{"issue template", defaults + "  issue_agent: pi -p {prompt}\n", nil, "pi -p {prompt}"},
		{"inherit draft", defaults, nil, "direnv exec /env pi -p"},
		{"issue config", defaults + "  issue_agent: opencode run\n", nil, "opencode run"},
		{"shared overrides config", defaults + "  issue_agent: codex\n", []string{"--agent", "opencode run"}, "opencode run"},
		{"explicit issue", defaults, []string{"--agent", "pi -p", "--issue-agent", "codex"}, "codex"},
		{"no config", "", []string{"--agent", "pi -p"}, "pi -p"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.config == "" {
				configPath = filepath.Join(dir, "absent.yaml")
			} else if err := os.WriteFile(configPath, []byte(tc.config), 0600); err != nil {
				t.Fatal(err)
			}
			root := &cobra.Command{Use: "tmux-ai", PersistentPreRunE: loadAndApplyUserConfig}
			root.AddCommand(newIssueLoopCommand())
			root.SetArgs(append([]string{"issue-loop", "12", "--dry-run"}, tc.flags...))
			var out bytes.Buffer
			root.SetOut(&out)
			root.SetErr(&out)
			if err := root.Execute(); err != nil || !strings.Contains(out.String(), "Would implement issue #12 with "+tc.want+" in") {
				t.Fatalf("issue: %v %s", err, &out)
			}
		})
	}
}
