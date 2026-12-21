package cmd

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/llmore/tmux-ai/internal/tmux"
	"github.com/spf13/cobra"
)

func TestResolveAgentsRecordsConfigSources(t *testing.T) {
	cfg := userConfig{
		Agents: map[string]agentPreset{
			"omp-glm": {Command: "omp --model glm", Mode: "omp"},
			"ready-p": {Command: "pi -p", Mode: "pi"},
		},
		Loop: loopDefaults{
			Agent: "ready-p",
			Draft: "omp-glm",
			Issue: "direct-issue-agent",
		},
	}

	t.Run("preset and role defaults", func(t *testing.T) {
		opts := prLoopOptions{SAPlan: "auto"}
		issueAgent, err := opts.resolveAgents(cfg, "", "", true, func(string) bool { return false })
		if err != nil {
			t.Fatalf("resolveAgents error = %v", err)
		}
		if issueAgent != "direct-issue-agent" {
			t.Fatalf("issueAgent = %q, want direct-issue-agent", issueAgent)
		}
		if got := opts.agentSource(prDraft); got != "agents.omp-glm.command (from loop.draft_agent)" {
			t.Fatalf("draft source = %q", got)
		}
		if got := opts.agentSource(prReady); got != "agents.ready-p.command (from loop.agent)" {
			t.Fatalf("ready source = %q", got)
		}
		if got := opts.agentSource(issueImplementation); got != "loop.issue_agent" {
			t.Fatalf("issue source = %q", got)
		}
	})

	t.Run("missing preset name falls back to loop.draft_agent and issue inherits draft", func(t *testing.T) {
		badCfg := userConfig{
			Agents: cfg.Agents,
			Loop: loopDefaults{
				Draft: "gmp-glm",
				Ready: "omp-glm",
			},
		}
		opts := prLoopOptions{SAPlan: "auto"}
		issueAgent, err := opts.resolveAgents(badCfg, "", "", true, func(string) bool { return false })
		if err != nil {
			t.Fatalf("resolveAgents error = %v", err)
		}
		if issueAgent != "" || opts.DraftAgent != "gmp-glm" {
			t.Fatalf("DraftAgent = %q, issueAgent = %q", opts.DraftAgent, issueAgent)
		}
		if got := opts.agentSource(prDraft); got != "loop.draft_agent" {
			t.Fatalf("draft source = %q, want loop.draft_agent", got)
		}
		if got := opts.agentSource(issueImplementation); got != "loop.draft_agent" {
			t.Fatalf("issue source = %q, want loop.draft_agent", got)
		}
		if got := opts.agentSource(prReady); got != "agents.omp-glm.command (from loop.ready_agent)" {
			t.Fatalf("ready source = %q", got)
		}
	})

	t.Run("CLI flags override config keys", func(t *testing.T) {
		opts := prLoopOptions{DraftAgent: "custom-draft", SAPlan: "auto"}
		changed := func(name string) bool {
			return name == "draft-agent" || name == "agent"
		}
		if _, err := opts.resolveAgents(cfg, "omp-glm", "", true, changed); err != nil {
			t.Fatalf("resolveAgents error = %v", err)
		}
		if got := opts.agentSource(prDraft); got != "--draft-agent" {
			t.Fatalf("draft source = %q, want --draft-agent", got)
		}
		if got := opts.agentSource(prReady); got != "agents.omp-glm.command (from --agent)" {
			t.Fatalf("ready source = %q", got)
		}
		if got := opts.agentSource(issueImplementation); got != "--draft-agent" {
			t.Fatalf("issue source = %q, want --draft-agent", got)
		}
	})
}

func TestMissingAgentCommand(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)

	present := filepath.Join(bin, "present-agent")
	if err := os.WriteFile(present, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	nonExec := filepath.Join(t.TempDir(), "non-exec-agent")
	if err := os.WriteFile(nonExec, []byte("#!/bin/sh\nexit 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// private-agent exists only in the directory an override PATH adds.
	private := t.TempDir()
	if err := os.WriteFile(filepath.Join(private, "private-agent"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name    string
		program string
		wantCmd string
		want    bool
	}{
		{"missing bare command", "gmp-glm", "gmp-glm", true},
		{"missing command drops sensitive args", "gmp-glm --api-key=secret-token --prompt-secret=xyz", "gmp-glm", true},
		{"missing command after env assignment", "SECRET=1 env FOO=bar gmp-glm --flag", "gmp-glm", true},
		{"existing command in PATH", "present-agent --flag", "", false},
		{"shell syntax not guessed", "sh -c 'exit 1'", "", false},
		{"shell command list not guessed", "foo; bar", "", false},
		{"shell builtin not misreported", "exit 1", "", false},
		{"non-executable path not misreported as missing", nonExec, "", false},
		{"env PATH override not inferred from runner PATH", "env PATH=" + private + " private-agent --flag", "", false},
		{"inline PATH override not inferred from runner PATH", "PATH=" + private + " private-agent", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd, missing := missingAgentCommand(tc.program)
			if missing != tc.want || cmd != tc.wantCmd {
				t.Fatalf("missingAgentCommand(%q) = (%q, %t), want (%q, %t)", tc.program, cmd, missing, tc.wantCmd, tc.want)
			}
		})
	}
}

func TestIssueLoopDraftAgentStartupDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name           string
		draftAgent     string
		createExisting bool
		paneMode       string
		wantSubstrings []string
		banSubstrings  []string
	}{
		{
			name:       "missing command when pane disappears immediately",
			draftAgent: "gmp-glm",
			paneMode:   "disappeared",
			wantSubstrings: []string{
				"Issue #222 -> PR #254 [1/2]",
				"agent startup failed; PR prompt was not sent",
				"Draft agent",
				"loop.draft_agent",
				"gmp-glm",
				"not found",
				"agents",
				"PATH",
				"could not identify job pane %494",
			},
		},
		{
			name:       "missing command omits sensitive arguments and prompt",
			draftAgent: "gmp-glm --token=topsecret123",
			paneMode:   "disappeared",
			wantSubstrings: []string{
				"Issue #222 -> PR #254 [1/2]",
				"agent startup failed; PR prompt was not sent",
				"Draft agent",
				"loop.draft_agent",
				`"gmp-glm" not found`,
			},
			banSubstrings: []string{
				"topsecret123",
				"PR #254",
			},
		},
		{
			name:           "existing command exiting with status 2 is not misreported as missing",
			draftAgent:     "crashing-agent",
			createExisting: true,
			paneMode:       "dead-status-2",
			wantSubstrings: []string{
				"Issue #222 -> PR #254 [1/2]",
				"agent startup failed; PR prompt was not sent",
				"Draft agent",
				"loop.draft_agent",
				"pane %494 exited with status 2",
			},
			banSubstrings: []string{
				"not found",
			},
		},
		{
			name:           "existing command with only pane disappeared evidence is not misreported as missing",
			draftAgent:     "existing-agent",
			createExisting: true,
			paneMode:       "disappeared",
			wantSubstrings: []string{
				"Issue #222 -> PR #254 [1/2]",
				"agent startup failed; PR prompt was not sent",
				"Draft agent",
				"loop.draft_agent",
				"could not identify job pane %494",
			},
			banSubstrings: []string{
				"not found",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			t.Setenv("PATH", bin+string(os.PathListSeparator)+"/usr/bin"+string(os.PathListSeparator)+"/bin")
			t.Setenv("TMUX", "")
			t.Setenv("TMUX_PANE", "")
			t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
			t.Setenv("XDG_CACHE_HOME", filepath.Join(t.TempDir(), "cache"))
			t.Setenv("TEST_PANE_MODE", tc.paneMode)

			source := initPRCheckoutRepository(t, filepath.Join(t.TempDir(), "source"))
			work := filepath.Join(t.TempDir(), "work")
			checkoutGit(t, filepath.Dir(source), "clone", "-q", source, work)
			checkoutGit(t, work, "remote", "set-url", "origin", "https://github.com/owner/repo.git")
			checkoutGit(t, work, "switch", "-c", "tmux-ai/issue-222")
			checkoutGit(t, work, "push", "-q", source, "HEAD:refs/heads/tmux-ai/issue-222")
			useManagedPRWorkingDirectory(t, work)
			head := string(bytes.TrimSpace(mustGitOutput(t, work, "rev-parse", "HEAD")))

			if tc.createExisting {
				name := strings.Fields(tc.draftAgent)[0]
				if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nexit 2\n"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			workingAgent := filepath.Join(bin, "working-agent")
			if err := os.WriteFile(workingAgent, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
				t.Fatal(err)
			}

			ghScript := fmt.Sprintf(`#!/usr/bin/env python3
import json, sys
args = sys.argv[1:]
repo = "https://github.com/owner/repo"
pr = dict(number=254, url=f"{repo}/pull/254", state="OPEN", isDraft=True,
          baseRefName="main", headRefName="tmux-ai/issue-222",
          baseRepository=dict(id="repo"), headRepository=dict(id="repo"),
          closingIssuesReferences=dict(totalCount=1, nodes=[dict(number=222, repository=dict(id="repo"))]))
if args[:2] == ["repo", "view"]:
    print(json.dumps(dict(id="repo", url=repo, defaultBranchRef=dict(name="main"))))
elif args[:2] == ["api", "graphql"]:
    issue = dict(number=222, url=f"{repo}/issues/222", state="OPEN",
                 closedByPullRequestsReferences=dict(totalCount=1, nodes=[pr]))
    print(json.dumps(dict(data=dict(node=dict(issue=issue)))))
elif args[:2] == ["api", "--hostname"]:
    if "blocked_by" not in args[-1]:
        raise AssertionError(args)
    print("[]")
elif args[:2] == ["pr", "view"]:
    if args[2] == repo + "/pull/254":
        if args[-1] == "headRefOid":
            print(json.dumps(dict(headRefOid=%q)))
        else:
            print(json.dumps(dict(headRefOid=%q, headRefName="tmux-ai/issue-222",
                                  headRepository=dict(name="repo"), headRepositoryOwner=dict(login="owner"))))
    elif args[-1] == "number,url,headRefName":
        print(json.dumps(pr))
    else:
        print(json.dumps(dict(number=254, state="OPEN", isDraft=True, labels=[])))
else:
    raise AssertionError(args)
`, head, head)
			if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(ghScript), 0o700); err != nil {
				t.Fatal(err)
			}

			tmuxScript := `#!/usr/bin/env python3
import os, sys
args = sys.argv[1:]
mode = os.environ["TEST_PANE_MODE"]
if args and args[0] == "start-server":
    if any("new-session" in a for a in args):
        print("$1 %494")
    sys.exit(0)
if args and args[0] == "list-sessions":
    sys.stderr.write("no server running on /tmp/tmux-1000/default\n")
    sys.exit(1)
if args and args[0] == "new-session":
    print("$1 %494")
    sys.exit(0)
if args and args[0] == "display-message":
    fmt = args[-1]
    if "#{pane_dead_status}" in fmt:
        if mode == "dead-status-2":
            print("1|2|")
            sys.exit(0)
        sys.stderr.write("can't find pane: %494\n")
        sys.exit(1)
    if "#{pane_in_mode}" in fmt:
        if mode == "dead-status-2":
            print("0|1||")
            sys.exit(0)
        sys.stderr.write("can't find pane: %494\n")
        sys.exit(1)
    if "#{pane_pid}" in fmt:
        if mode == "dead-status-2":
            print("/tmp/sock\t1\t494")
            sys.exit(0)
        # Simulate pane_pid missing / incomplete identity from disappearing pane.
        print("/tmp/sock\t1")
        sys.exit(0)
sys.exit(0)
`
			if err := os.WriteFile(filepath.Join(bin, "tmux"), []byte(tmuxScript), 0o700); err != nil {
				t.Fatal(err)
			}

			// Fake git fetch so local checkout sync works without network.
			realGit, err := exec.LookPath("git")
			if err != nil {
				t.Fatal(err)
			}
			gitScript := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "fetch" ]; then
    exit 0
fi
exec %q "$@"
`, realGit)
			if err := os.WriteFile(filepath.Join(bin, "git"), []byte(gitScript), 0o700); err != nil {
				t.Fatal(err)
			}

			savedConfig := configPath
			t.Cleanup(func() { configPath = savedConfig })
			configPath = filepath.Join(t.TempDir(), "config.yaml")
			cfgYAML := fmt.Sprintf(`agents:
  omp-glm:
    command: %s
    mode: interactive
loop:
  draft_agent: %s
  ready_agent: omp-glm
`, workingAgent, tc.draftAgent)
			if err := os.WriteFile(configPath, []byte(cfgYAML), 0o600); err != nil {
				t.Fatal(err)
			}

			root := &cobra.Command{Use: "tmux-ai", PersistentPreRunE: loadAndApplyUserConfig}
			root.AddCommand(newIssueLoopCommand())
			root.SetArgs([]string{"issue-loop", "222", "223", "--repo", "owner/repo", "--stable-polls", "1", "--poll-interval", "20ms", "--agent-start-timeout", "200ms"})
			var out bytes.Buffer
			root.SetOut(&out)
			root.SetErr(&out)

			err = root.Execute()
			if err == nil {
				t.Fatalf("expected startup error, got nil; output:\n%s", &out)
			}
			got := err.Error()
			for _, want := range tc.wantSubstrings {
				if !strings.Contains(got, want) {
					t.Fatalf("error %q missing %q", got, want)
				}
			}
			for _, ban := range tc.banSubstrings {
				// Note: "PR #254" appears in the outer prefix "Issue #222 -> PR #254 [1/2]: ...";
				// verify sensitive tokens and prompt instructions are not leaked after the prefix.
				if ban == "PR #254" {
					if strings.Contains(got, "Implement") || strings.Contains(got, "Move PR #254") {
						t.Fatalf("error %q unexpectedly leaked prompt text", got)
					}
					continue
				}
				if strings.Contains(got, ban) {
					t.Fatalf("error %q unexpectedly contains %q", got, ban)
				}
			}
		})
	}
}

func mustGitOutput(t *testing.T, dir string, args ...string) []byte {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
	return out
}

func TestLiveIssueLoopDraftAgentStartupDiagnostics(t *testing.T) {
	if os.Getenv("TMUXAI_LIVE_TMUX") != "1" {
		t.Skip("set TMUXAI_LIVE_TMUX=1 to run live startup diagnostic tests")
	}
	realTmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Fatal(err)
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}

	runCase := func(t *testing.T, draftSetting string, wantSuccess bool) (error, string, int) {
		t.Helper()
		dir := t.TempDir()
		bin := filepath.Join(dir, "bin")
		if err := os.MkdirAll(bin, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin+string(os.PathListSeparator)+"/usr/bin"+string(os.PathListSeparator)+"/bin")
		t.Setenv("TMUX", "")
		t.Setenv("TMUX_PANE", "")
		t.Setenv("DIAG_TEST_TMUX", realTmux)
		socketDir, err := os.MkdirTemp("", "diag-tmux-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(socketDir) })
		t.Setenv("DIAG_TEST_SOCKET", filepath.Join(socketDir, "tmux"))
		t.Setenv("DIAG_TEST_DIR", dir)
		t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))
		t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
		t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
		source := initPRCheckoutRepository(t, filepath.Join(dir, "source"))
		t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(dir, "git-config"))
		checkoutGit(t, source, "config", "--global", "url."+source+".insteadOf", "https://github.com/owner/repo")

		t.Cleanup(func() {
			_, _ = tmux.NewExecutor().Exec("kill-server")
		})

		write := func(path, content string) string {
			t.Helper()
			if err := os.WriteFile(path, []byte(content), 0o700); err != nil {
				t.Fatal(err)
			}
			return path
		}

		write(filepath.Join(bin, "tmux"), `#!/bin/sh
exec "$DIAG_TEST_TMUX" -S "$DIAG_TEST_SOCKET" -f /dev/null "$@"
`)

		repo := filepath.Join(dir, "current")
		checkoutGit(t, dir, "clone", "-q", source, repo)
		checkoutGit(t, repo, "switch", "-c", "tmux-ai/issue-222")
		checkoutGit(t, repo, "push", "-q", "origin", "HEAD:refs/heads/tmux-ai/issue-222", "HEAD:refs/pull/254/head")
		useManagedPRWorkingDirectory(t, repo)

		t.Setenv("DIAG_TEST_GIT", realGit)
		write(filepath.Join(bin, "git"), `#!/bin/sh
if [ "$1 $2" = 'remote get-url' ]; then
    printf '%s\n' 'https://github.com/owner/repo.git'
else
    exec "$DIAG_TEST_GIT" "$@"
fi
`)

		promptCountFile := filepath.Join(dir, "prompt-count")
		agentScript := fmt.Sprintf(`#!/usr/bin/env python3
import os, pathlib, sys
root = pathlib.Path(os.environ["DIAG_TEST_DIR"])
role = sys.argv[1]
state_file = root / "pr-state"
count_file = root / "prompt-count"
prompt = input("> ")
if role == "draft":
    prev = int(count_file.read_text()) if count_file.exists() else 0
    count_file.write_text(str(prev + 1))
    state_file.write_text("ready")
elif role == "ready":
    state_file.write_text("merged")
input("> ")
`)
		presetAgent := write(filepath.Join(bin, "omp-test-agent"), agentScript)
		write(filepath.Join(bin, "direct-test-agent"), agentScript)
		write(filepath.Join(bin, "crashing-test-agent"), "#!/bin/sh\nsleep 0.3\nexit 2\n")
		write(filepath.Join(bin, "instant-exit-test-agent"), "#!/bin/sh\nexit 2\n")

		head := string(bytes.TrimSpace(mustGitOutput(t, repo, "rev-parse", "HEAD")))
		ghScript := fmt.Sprintf(`#!/usr/bin/env python3
import json, os, pathlib, sys
root = pathlib.Path(os.environ["DIAG_TEST_DIR"])
repo = "https://github.com/owner/repo"
args = sys.argv[1:]
state_file = root / "pr-state"
state = state_file.read_text().strip() if state_file.exists() else "draft"
pr = dict(number=254, url=f"{repo}/pull/254", state="MERGED" if state == "merged" else "OPEN",
          isDraft=(state == "draft"), baseRefName="main", headRefName="tmux-ai/issue-222",
          baseRepository=dict(id="repo"), headRepository=dict(id="repo"),
          closingIssuesReferences=dict(totalCount=1, nodes=[dict(number=222, repository=dict(id="repo"))]))
if args[:2] == ["repo", "view"]:
    print(json.dumps(dict(id="repo", url=repo, defaultBranchRef=dict(name="main"))))
elif args[:2] == ["api", "graphql"]:
    n = int(next(arg.split("=")[1] for arg in args if arg.startswith("issue=")))
    if state == "merged" and n == 222:
        issue = dict(number=222, url=f"{repo}/issues/222", state="CLOSED",
                     timelineItems=dict(nodes=[dict(closer=pr)]))
    else:
        issue = dict(number=n, url=f"{repo}/issues/{n}", state="OPEN")
        if n == 222:
            issue["closedByPullRequestsReferences"] = dict(totalCount=1, nodes=[pr])
    print(json.dumps(dict(data=dict(node=dict(issue=issue)))))
elif args[:2] == ["api", "--hostname"]:
    if "blocked_by" not in args[-1]:
        raise AssertionError(args)
    print("[]")
elif args[:2] == ["pr", "view"]:
    if args[2] == repo + "/pull/254":
        if args[-1] == "headRefOid":
            print(json.dumps(dict(headRefOid=%q)))
        else:
            print(json.dumps(dict(headRefOid=%q, headRefName="tmux-ai/issue-222",
                                  headRepository=dict(name="repo"), headRepositoryOwner=dict(login="owner"))))
    elif args[-1] == "number,url,headRefName":
        print(json.dumps(pr))
    else:
        print(json.dumps(dict(number=254, state="MERGED" if state == "merged" else "OPEN",
                              isDraft=(state == "draft"), labels=[])))
else:
    raise AssertionError(args)
`, head, head)
		write(filepath.Join(bin, "gh"), ghScript)

		savedConfig := configPath
		t.Cleanup(func() { configPath = savedConfig })
		configPath = filepath.Join(dir, "config.yaml")
		cfgYAML := fmt.Sprintf(`agents:
  omp-glm:
    command: %s draft
    mode: interactive
  omp-ready:
    command: %s ready
    mode: interactive
loop:
  draft_agent: %s
  ready_agent: omp-ready
`, presetAgent, presetAgent, draftSetting)
		if err := os.WriteFile(configPath, []byte(cfgYAML), 0o600); err != nil {
			t.Fatal(err)
		}

		root := &cobra.Command{Use: "tmux-ai", PersistentPreRunE: loadAndApplyUserConfig}
		root.AddCommand(newIssueLoopCommand())
		root.SetArgs([]string{"issue-loop", "222", "--repo", "owner/repo", "--stable-polls", "1", "--poll-interval", "50ms", "--submit-delay", "40ms", "--agent-start-timeout", "5s", "--phase-timeout", "10s", "--draft-command", "/draft {pr}", "--ready-command", "/ready {pr}"})
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&out)

		err = root.Execute()
		count := 0
		if data, readErr := os.ReadFile(promptCountFile); readErr == nil {
			_, _ = fmt.Sscanf(strings.TrimSpace(string(data)), "%d", &count)
		}
		if wantSuccess && err != nil {
			t.Fatalf("expected success, got %v\noutput:\n%s", err, &out)
		}
		if !wantSuccess && err == nil {
			t.Fatalf("expected error, got nil\noutput:\n%s", &out)
		}
		return err, out.String(), count
	}

	t.Run("missing command gmp-glm reports config source and missing command", func(t *testing.T) {
		err, _, count := runCase(t, "gmp-glm", false)
		if count != 0 {
			t.Fatalf("draft prompt count = %d, want 0", count)
		}
		msg := err.Error()
		for _, want := range []string{"Issue #222 -> PR #254", "agent startup failed; PR prompt was not sent", "Draft agent", "loop.draft_agent", "gmp-glm", "not found", "agents", "PATH"} {
			if !strings.Contains(msg, want) {
				t.Fatalf("error %q missing %q", msg, want)
			}
		}
	})

	t.Run("valid preset omp-glm receives prompt once", func(t *testing.T) {
		_, _, count := runCase(t, "omp-glm", true)
		if count != 1 {
			t.Fatalf("draft prompt count = %d, want 1", count)
		}
	})

	t.Run("direct PATH command receives prompt once", func(t *testing.T) {
		_, _, count := runCase(t, "direct-test-agent draft", true)
		if count != 1 {
			t.Fatalf("draft prompt count = %d, want 1", count)
		}
	})

	t.Run("existing crashing command preserves exit status without false not found", func(t *testing.T) {
		err, _, count := runCase(t, "crashing-test-agent", false)
		if count != 0 {
			t.Fatalf("draft prompt count = %d, want 0", count)
		}
		msg := err.Error()
		for _, want := range []string{"Draft agent", "loop.draft_agent", "exited with status 2"} {
			if !strings.Contains(msg, want) {
				t.Fatalf("error %q missing %q", msg, want)
			}
		}
		if strings.Contains(msg, "not found") {
			t.Fatalf("error %q falsely reported not found", msg)
		}
	})

	t.Run("existing immediate-exit command preserves pane info without false not found", func(t *testing.T) {
		err, _, count := runCase(t, "instant-exit-test-agent", false)
		if count != 0 {
			t.Fatalf("draft prompt count = %d, want 0", count)
		}
		msg := err.Error()
		for _, want := range []string{"Draft agent", "loop.draft_agent", "%0"} {
			if !strings.Contains(msg, want) {
				t.Fatalf("error %q missing %q", msg, want)
			}
		}
		if strings.Contains(msg, "not found") {
			t.Fatalf("error %q falsely reported not found", msg)
		}
	})

	t.Run("PATH override command that ran is not misreported as missing", func(t *testing.T) {
		private, err := os.MkdirTemp("", "diag-private-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(private) })
		script := "#!/bin/sh\ntouch \"$(dirname \"$0\")/ran\"\nexit 2\n"
		if err := os.WriteFile(filepath.Join(private, "private-test-agent"), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		// private-test-agent exists only in the PATH that the launch command sets.
		err, _, count := runCase(t, "env PATH="+private+string(os.PathListSeparator)+"/usr/bin"+string(os.PathListSeparator)+"/bin private-test-agent", false)
		if count != 0 {
			t.Fatalf("draft prompt count = %d, want 0", count)
		}
		if _, statErr := os.Stat(filepath.Join(private, "ran")); statErr != nil {
			t.Fatalf("private-test-agent did not run: %v; error: %v", statErr, err)
		}
		msg := err.Error()
		for _, want := range []string{"Draft agent", "loop.draft_agent"} {
			if !strings.Contains(msg, want) {
				t.Fatalf("error %q missing %q", msg, want)
			}
		}
		if strings.Contains(msg, "not found") {
			t.Fatalf("error %q falsely reported not found", msg)
		}
	})
}
