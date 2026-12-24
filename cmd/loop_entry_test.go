package cmd

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/spf13/pflag"
)

func TestLoopEntryFlags(t *testing.T) {
	entry := newLoopEntryCommand().Flags()
	for name, cmd := range map[string]*pflag.FlagSet{"issue-loop": newIssueLoopCommand().Flags(), "pr-loop": newPRLoopCommand().Flags()} {
		cmd.VisitAll(func(f *pflag.Flag) {
			got := entry.Lookup(f.Name)
			if got == nil || got.Shorthand != f.Shorthand || got.DefValue != f.DefValue || got.Hidden != f.Hidden {
				t.Errorf("loop --%s does not match %s: %+v", f.Name, name, got)
			}
		})
	}
	for name, mark := range map[string]string{"issue": "(Issue only)", "sa-plan": "(Issue only)", "draft-pane": "(PR only)", "repo": ""} {
		usage := entry.Lookup(name).Usage
		if mark == "" && strings.Contains(usage, " only)") || !strings.HasSuffix(usage, mark) {
			t.Errorf("--%s usage = %q", name, usage)
		}
	}
	if f := entry.Lookup("draft-agent"); f == nil || f.Name != "draft" {
		t.Errorf("legacy --draft-agent resolves to %v", f)
	}
}

func TestLoopEntryDelegates(t *testing.T) {
	terminal, items, entry := loopTerminal, pickLoopItems, pickLoopEntry
	t.Cleanup(func() { loopTerminal, pickLoopItems, pickLoopEntry = terminal, items, entry })
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	interactive := true
	loopTerminal = func(io.Reader) bool { return interactive }
	pickLoopItems = func(_ string, rows []string) ([]string, error) { return []string{rows[1], rows[0]}, nil }
	shared := []string{"-A", "codex", "-n", "--archive-sessions=false", "--extra-review", "a", "--review-agent", "b", "-R", "demo", "--stable-polls", "1"}
	const rerun = " 9 7 --agent codex --archive-sessions=false --dry-run --extra-review a --extra-review b --repo demo --stable-polls 1\n"
	for _, tc := range []struct {
		name          string
		issues, ok    bool
		args          []string
		terminal      bool
		stderr, error string
	}{
		{name: "issue", issues: true, ok: true, terminal: true, stderr: "Rerun: tmux-ai issue-loop" + rerun},
		{name: "pr", ok: true, terminal: true, stderr: "Rerun: tmux-ai pr-loop" + rerun},
		{name: "issue flag", issues: true, ok: true, args: []string{"7", "-i", "pi", "--sa-plan", "off"}, terminal: true},
		{name: "issue flag for pr", ok: true, args: []string{"7", "-i", "pi"}, terminal: true, error: "--issue is not available in pr-loop"},
		{name: "pr flag for issue", issues: true, ok: true, args: []string{"7", "--draft-pane", "1"}, terminal: true, error: "--draft-pane is not available in issue-loop"},
		{name: "target validation", ok: true, args: []string{"7", "-f", "x"}, terminal: true, error: "cannot combine --file with other number sources"},
		{name: "cancel", terminal: true},
		{name: "no terminal", ok: true, error: "loop requires an interactive terminal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			interactive = tc.terminal
			picked := false
			pickLoopEntry = func() (bool, bool, error) {
				picked = true
				return tc.issues, tc.ok, nil
			}
			cmd := newLoopEntryCommand()
			cmd.SetArgs(append(append([]string{}, shared...), tc.args...))
			var stderr bytes.Buffer
			cmd.SetOut(io.Discard)
			cmd.SetErr(&stderr)
			ctx := context.WithValue(t.Context(), forgeContextKey{}, &stubListForge{items: []loopItem{{Number: 7}, {Number: 9}}})
			err := cmd.ExecuteContext(ctx)
			if tc.error == "" && err != nil || tc.error != "" && (err == nil || !strings.Contains(err.Error(), tc.error)) {
				t.Fatalf("error = %v, want %q", err, tc.error)
			}
			if picked != tc.terminal {
				t.Fatalf("menu shown = %v, want %v", picked, tc.terminal)
			}
			if err == nil && stderr.String() != tc.stderr {
				t.Fatalf("stderr = %q, want %q", stderr.String(), tc.stderr)
			}
		})
	}
}
