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
    command: direnv exec /env pi --provider openai --model demo
    mode: pi
  oc:
    command: opencode
    mode: opencode
  templated:
    command: direnv exec /env pi -p {prompt}
  template-title:
    command: opencode run {prompt} --title 審查
  agy-headless:
    command: agy -p {prompt}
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
		{"inherit ready mode", true, nil, "Draft acceptance reviewer: opencode run\nScope reviewer (if needed): opencode run", false},
		{"only reviewer", true, []string{"--reviewer-agent", "templated"}, "Draft acceptance reviewer: direnv exec /env pi -p {prompt}\nScope reviewer (if needed): opencode run", false},
		{"only scope", true, []string{"--scope-agent", "codex"}, "Draft acceptance reviewer: opencode run\nScope reviewer (if needed): codex", false},
		{"override modes", true, []string{"--reviewer-agent-mode", "interactive", "--scope-agent", "pi", "--scope-agent-mode", "pi"}, "Draft acceptance reviewer: opencode\nScope reviewer (if needed): pi -p", false},
		{"pane override", true, []string{"--draft-pane", "1", "--ready-pane", "2", "--scope-agent", "oc"}, "Draft acceptance reviewer: Ready pane 2\nScope reviewer (if needed): opencode run", false},
		{"invalid scope", true, []string{"--scope-agent", "bad"}, "--scope-mode", true},
		{"invalid reviewer", true, []string{"--reviewer-agent", "pi -p {prompt} {prompt}"}, "--reviewer-mode", true},
		{"empty reviewer", true, []string{"--reviewer-agent", ""}, "--reviewer requires", true},
		{"codex reviewer", true, []string{"--reviewer-agent", "codex", "--reviewer-agent-mode", "codex"}, "Draft acceptance reviewer: codex exec", false},
		{"omp reviewer", true, []string{"--reviewer-agent", "omp", "--reviewer-agent-mode", "omp"}, "Draft acceptance reviewer: omp -p", false},
		{"agy preset", true, []string{"--agent", "agy-headless"}, "draft -> agy -p {prompt}:", false},
		{"agy reviewer", true, []string{"--reviewer-agent", "agy-headless"}, "Draft acceptance reviewer: agy -p {prompt}", false},
		{"template preset", true, []string{"--draft-agent", "templated"}, "draft -> direnv exec /env pi -p {prompt}:", false},
		{"template with Unicode argument in preset command", false, []string{"--agent", "template-title"}, "ready -> opencode run {prompt} --title 審查:", false},
		{"template flag", false, []string{"--agent", "opencode run {prompt}"}, "ready -> opencode run {prompt}:", false},
		{"template review", false, []string{"--review-agent", "templated"}, "review agent 1: direnv exec /env pi -p {prompt}", false},
		{"draft default", true, nil, "draft -> direnv exec /env pi -p --provider openai --model demo:", false},
		{"shared config", false, nil, "ready -> opencode run:", false},
		{"command override", true, []string{"--agent", "pi -p"}, "draft -> pi -p:", false},
		{"preset override", false, []string{"--agent", "pi-openai"}, "ready -> direnv exec /env pi -p --provider openai --model demo:", false},
		{"short role override", false, []string{"-A", "pi-openai", "-r", "codex"}, "ready -> codex:", false},
		{"new mode override", true, []string{"--draft", "pi-openai", "--draft-mode", "interactive"}, "draft -> direnv exec /env pi --provider openai --model demo:", false},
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
 'api --hostname') echo '[]' ;;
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
  reviewer_agent: pi-openai
  scope_agent: opencode run {prompt}
  system_one_model: clef:cloud
  diagnose_idle_after: 0s
`
	for _, tc := range []struct {
		name, config          string
		flags                 []string
		want, reviewer, scope string
	}{
		{"review overrides", defaults, []string{"--scope-agent", "codex", "--reviewer-agent", "opencode run"}, "direnv exec /env pi -p", "opencode run", "codex"},
		{"codex shared", defaults, []string{"--agent", "codex exec {prompt}"}, "codex exec {prompt}", "codex exec {prompt}", "codex exec {prompt}"},
		{"omp issue", defaults, []string{"--issue-agent", "omp", "--issue-agent-mode", "omp"}, "omp -p", "direnv exec /env pi -p", "opencode run {prompt}"},
		{"issue template", defaults + "  issue_agent: pi -p {prompt}\n", nil, "pi -p {prompt}", "direnv exec /env pi -p", "opencode run {prompt}"},
		{"inherit draft", defaults, nil, "direnv exec /env pi -p", "direnv exec /env pi -p", "opencode run {prompt}"},
		{"issue config", defaults + "  issue_agent: opencode run\n", nil, "opencode run", "direnv exec /env pi -p", "opencode run {prompt}"},
		{"shared overrides config", defaults + "  issue_agent: codex\n", []string{"--agent", "opencode run"}, "opencode run", "opencode run", "opencode run"},
		{"short issue override", defaults, []string{"-A", "pi -p", "-i", "codex", "--reviewer", "oc", "--scope", "agy"}, "codex", "oc", "agy"},
		{"explicit issue", defaults, []string{"--agent", "pi -p", "--issue-agent", "codex"}, "codex", "pi -p", "pi -p"},
		{"no config", "", []string{"--agent", "pi -p"}, "pi -p", "pi -p", "pi -p"},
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
			if tc.config != "" && !strings.Contains(out.String(), "System One: clef:cloud (workflow advice, diagnose-idle-after=0s)") {
				t.Fatalf("issue-loop lost System One defaults: %s", &out)
			}
			if !strings.Contains(out.String(), "Draft acceptance reviewer: "+tc.reviewer+"\nScope reviewer (if needed): "+tc.scope+"\n") {
				t.Fatalf("unexpected reviewers: %s", &out)
			}
		})
	}
}

func TestSavedReviewAgents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.json")
	opts := prLoopOptions{
		ReadyAgent: "opencode", ReadyAgentMode: "opencode",
		Reviewer: reviewAgent{Program: "direnv exec . pi", Mode: "pi"},
		Scope:    reviewAgent{Program: "codex", Mode: "interactive"},
		SA:       reviewAgent{Program: "pi", Mode: "pi"},
		SAPlan:   "always",
	}
	if err := saveLoopJSON(path, loopJobSpec{Options: opts}); err != nil {
		t.Fatal(err)
	}
	var saved loopJobSpec
	if err := readLoopJSON(path, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Options.SA != opts.SA || saved.Options.SAPlan != opts.SAPlan || saved.Options.Reviewer != opts.Reviewer || saved.Options.Scope != opts.Scope {
		t.Fatalf("saved roles: %+v %+v %+v %s", saved.Options.Reviewer, saved.Options.Scope, saved.Options.SA, saved.Options.SAPlan)
	}
	// Jobs created before these flags have zero-valued review roles.
	var missing reviewAgent
	if got := missing.withReady(opts); got.Program != opts.ReadyAgent || got.Mode != opts.ReadyAgentMode {
		t.Fatalf("old job lost Ready defaults: %+v", got)
	}
}

func TestLoopSystemOneConfig(t *testing.T) {
	dir := fakePRGH(t)
	t.Setenv("TMUXAI_TEST_PR_JSON", `{"number":333,"state":"OPEN","isDraft":true}`)
	saved := configPath
	t.Cleanup(func() { configPath = saved })
	configPath = filepath.Join(dir, "config.yaml")
	const modelConfig = "  system_one_model: clef:cloud\n"
	const idleConfig = "  diagnose_idle_after: 42s\n"
	for _, tc := range []struct {
		name, config string
		flags        []string
		want         string
		fail         bool
	}{
		{"disabled by default", "", nil, "", false},
		{"configured", modelConfig, nil, "clef:cloud (workflow advice, diagnose-idle-after=1m0s)", false},
		{"idle config", modelConfig + idleConfig, nil, "clef:cloud (workflow advice, diagnose-idle-after=42s)", false},
		{"explicit zero", modelConfig + "  diagnose_idle_after: 0s\n", nil, "clef:cloud (workflow advice, diagnose-idle-after=0s)", false},
		{"cli model", idleConfig, []string{"--system-one-model", "other"}, "other (workflow advice, diagnose-idle-after=42s)", false},
		{"cli disable", modelConfig, []string{"--system-one-model="}, "", false},
		{"cli overrides", modelConfig + idleConfig, []string{"--system-one-model", "other", "--diagnose-idle-after", "0"}, "other (workflow advice, diagnose-idle-after=0s)", false},
		{"legacy", modelConfig, []string{"--diagnose-systemone-model", "old"}, "old (pane only, diagnose-idle-after=1m0s)", false},
		{"both flags", modelConfig, []string{"--diagnose-systemone-model", "old", "--system-one-model", "new"}, "new (workflow advice, diagnose-idle-after=1m0s)", false},
		{"invalid duration", "  diagnose_idle_after: nope\n", nil, "parse config", true},
		{"negative", "  diagnose_idle_after: -1s\n", nil, "loop.diagnose_idle_after", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(configPath, []byte("loop:\n  agent: codex\n"+tc.config), 0600); err != nil {
				t.Fatal(err)
			}
			root := &cobra.Command{Use: "tmux-ai", PersistentPreRunE: loadAndApplyUserConfig}
			root.AddCommand(newPRLoopCommand())
			root.SetArgs(append([]string{"pr-loop", "333", "--repo", "owner/repo", "--dry-run", "--stable-polls", "1"}, tc.flags...))
			var out bytes.Buffer
			root.SetOut(&out)
			root.SetErr(&out)
			err := root.Execute()
			if (err != nil) != tc.fail || !strings.Contains(out.String(), tc.want) || (tc.want == "" && strings.Contains(out.String(), "System One:")) {
				t.Fatalf("want %q, got %v: %s", tc.want, err, &out)
			}
		})
	}
}

func TestLoopMaxParallelConfig(t *testing.T) {
	dir := fakePRGH(t)
	saved := configPath
	t.Cleanup(func() { configPath = saved })
	configPath = filepath.Join(dir, "config.yaml")
	for _, tc := range []struct {
		name, yaml, want string
		fail             bool
	}{
		{"absent", "loop:\n  agent: codex\n", "", false},
		{"one", "loop:\n  max_parallel: 1\n", "", false},
		{"zero", "loop:\n  max_parallel: 0\n", "loop.max_parallel must be a positive integer", true},
		{"negative", "loop:\n  max_parallel: -2\n", "loop.max_parallel must be a positive integer", true},
		{"not a number", "loop:\n  max_parallel: many\n", "parse config", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(configPath, []byte(tc.yaml), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("TMUXAI_TEST_PR_JSON", `{"number":333,"state":"OPEN","isDraft":true}`)
			root := &cobra.Command{Use: "tmux-ai", PersistentPreRunE: loadAndApplyUserConfig}
			root.AddCommand(newPRLoopCommand())
			root.SetArgs([]string{"pr-loop", "333", "--repo", "owner/repo", "--stable-polls", "1", "--dry-run", "--agent", "codex"})
			var out bytes.Buffer
			root.SetOut(&out)
			root.SetErr(&out)
			err := root.Execute()
			if (err != nil) != tc.fail || err != nil && !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %q (fail=%v), got %v: %s", tc.want, tc.fail, err, &out)
			}
		})
	}
}
