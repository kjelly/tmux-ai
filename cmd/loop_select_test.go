package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func selectLoopNumbers(ctx context.Context, kind, repo, excludeLabel string, out io.Writer, pick func(string, []string) ([]string, error)) ([]int, error) {
	return selectForgeNumbers(ctx, forgeFor(ctx), kind, repo, excludeLabel, out, pick)
}

func TestSelectLoopNumbers(t *testing.T) {
	const list = `printf '%s' '[{"number":7,"title":"標題\n#99","labels":[]},{"number":8,"title":"second","labels":[{"name":"enhancement"}]}]'`
	const listWithMixedCaseLabel = `printf '%s' '[{"number":7,"title":"blocked","labels":[{"name":"NEEDS-HUMAN"}]},{"number":8,"title":"ready","labels":[{"name":"bug"}]}]'`
	const listWithCustomLabel = `printf '%s' '[{"number":7,"title":"waiting","labels":[{"name":"triage"}]},{"number":8,"title":"ready","labels":[{"name":"needs-human"}]}]'`
	for _, tc := range []struct {
		name, kind, repo, excludeLabel, gh string
		selection                          []string
		wantRows                           []string
		want                               []int
		wantOut                            string
		wantErr                            string
	}{
		{
			name: "PR multi", kind: "PR", repo: "owner/repo", gh: list,
			selection: []string{"#8  second", "#7  標題 #99"},
			wantRows:  []string{"#7  標題 #99", "#8  second"},
			want:      []int{8, 7},
		},
		{
			name: "issue single", kind: "Issue", gh: list,
			selection: []string{"#8  second"},
			wantRows:  []string{"#7  標題 #99", "#8  second"},
			want:      []int{8},
		},
		{
			name: "PR excludes default label", kind: "PR", repo: "owner/repo", excludeLabel: defaultNeedsHumanLabel, gh: list,
			selection: []string{"#8  second"},
			wantRows:  []string{"#7  標題 #99", "#8  second"},
			want:      []int{8},
		},
		{
			name: "issue excludes default label", kind: "Issue", excludeLabel: defaultNeedsHumanLabel, gh: list,
			selection: []string{"#7  標題 #99"},
			wantRows:  []string{"#7  標題 #99", "#8  second"},
			want:      []int{7},
		},
		{
			name: "client-side case-insensitive filter", kind: "PR", excludeLabel: defaultNeedsHumanLabel, gh: listWithMixedCaseLabel,
			selection: []string{"#8  ready"},
			wantRows:  []string{"#8  ready"},
			want:      []int{8},
		},
		{
			name: "custom label filters target label only", kind: "Issue", excludeLabel: "triage", gh: listWithCustomLabel,
			selection: []string{"#8  ready"},
			wantRows:  []string{"#8  ready"},
			want:      []int{8},
		},
		{
			name: "empty label disables filter", kind: "PR", excludeLabel: "", gh: listWithMixedCaseLabel,
			selection: []string{"#7  blocked", "#8  ready"},
			wantRows:  []string{"#7  blocked", "#8  ready"},
			want:      []int{7, 8},
		},
		{
			name: "cancel", kind: "Issue", gh: list,
			wantRows: []string{"#7  標題 #99", "#8  second"},
		},
		{name: "empty list", kind: "PR", gh: "echo '[]'", wantOut: "No open PRs found.\n"},
		{name: "empty list with exclude label", kind: "Issue", excludeLabel: defaultNeedsHumanLabel, gh: "echo '[]'", wantOut: "No open Issues found without label \"needs-human\".\n"},
		{name: "all excluded by label", kind: "PR", excludeLabel: "needs-human", gh: `printf '%s' '[{"number":7,"title":"blocked","labels":[{"name":"Needs-Human"}]}]'`, wantOut: "No open PRs found without label \"needs-human\".\n"},
		{name: "gh failure", kind: "Issue", gh: "echo offline >&2; exit 1", wantErr: "offline"},
		{name: "unknown", kind: "Issue", gh: list, selection: []string{"#99"}, wantRows: []string{"#7  標題 #99", "#8  second"}, wantErr: "unexpected"},
		{name: "duplicate", kind: "PR", gh: list, selection: []string{"#8  second", "#8  second"}, wantRows: []string{"#7  標題 #99", "#8  second"}, wantErr: "duplicate PR"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("PATH", dir)
			args := strings.ToLower(tc.kind) + " list --state open --limit 100 --json number,title,labels"
			if tc.excludeLabel != "" {
				args += ` --search -label:"` + tc.excludeLabel + `"`
			}
			if tc.repo != "" {
				args += " --repo " + tc.repo
			}
			script := "#!/bin/sh\n" + `[ "$*" = '` + args + `' ] || { printf 'unexpected args: %s\n' "$*" >&2; exit 2; }` + "\n" + tc.gh + "\n"
			if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			var out strings.Builder
			called := false
			got, err := selectLoopNumbers(context.Background(), tc.kind, tc.repo, tc.excludeLabel, &out, func(kind string, rows []string) ([]string, error) {
				called = true
				if kind != tc.kind || !slices.Equal(rows, tc.wantRows) {
					t.Fatalf("picker received %s %q, want %q", kind, rows, tc.wantRows)
				}
				return tc.selection, nil
			})
			wantCalled := len(tc.wantRows) > 0
			if called != wantCalled || (err != nil) != (tc.wantErr != "") || err != nil && !strings.Contains(err.Error(), tc.wantErr) || !slices.Equal(got, tc.want) {
				t.Fatalf("picker called=%v (want %v), got %v, %v; output %q", called, wantCalled, got, err, out.String())
			}
			if tc.wantOut != "" && out.String() != tc.wantOut {
				t.Fatalf("output %q, want %q", out.String(), tc.wantOut)
			}
		})
	}
}

func TestSelectLoopNumbersRestoresAfterLabelRemoved(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	stateFile := filepath.Join(dir, "labeled")
	if err := os.WriteFile(stateFile, []byte("yes"), 0600); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
if [ -f "` + stateFile + `" ]; then
  printf '%s' '[{"number":10,"title":"waiting","labels":[{"name":"Needs-Human"}]},{"number":11,"title":"open","labels":[]}]'
else
  printf '%s' '[{"number":10,"title":"waiting","labels":[]},{"number":11,"title":"open","labels":[]}]'
fi
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	var firstRows, secondRows []string
	if _, err := selectLoopNumbers(context.Background(), "Issue", "owner/repo", defaultNeedsHumanLabel, io.Discard, func(_ string, rows []string) ([]string, error) {
		firstRows = slices.Clone(rows)
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(firstRows, []string{"#11  open"}) {
		t.Fatalf("with label: got %q", firstRows)
	}
	if err := os.Remove(stateFile); err != nil {
		t.Fatal(err)
	}
	if _, err := selectLoopNumbers(context.Background(), "Issue", "owner/repo", defaultNeedsHumanLabel, io.Discard, func(_ string, rows []string) ([]string, error) {
		secondRows = slices.Clone(rows)
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(secondRows, []string{"#10  waiting", "#11  open"}) {
		t.Fatalf("after removing label: got %q", secondRows)
	}
}

type stubListForge struct {
	memoryLoopForge
	items        []loopItem
	excludeLabel string
}

func (f *stubListForge) list(_ context.Context, _, _, excludeLabel string) ([]loopItem, error) {
	f.excludeLabel = excludeLabel
	return f.items, nil
}

func TestSelectForgeNumbersLimitAfterExclude(t *testing.T) {
	t.Run("older eligible items remain selectable when newest 100 are labeled", func(t *testing.T) {
		items := make([]loopItem, 0, 105)
		for i := 1; i <= 100; i++ {
			items = append(items, loopItem{Number: 200 - i, Title: fmt.Sprintf("paused %d", i), Labels: []string{"Needs-Human"}})
		}
		wantRows := make([]string, 0, 5)
		for i := 1; i <= 5; i++ {
			n := 100 - i
			title := fmt.Sprintf("eligible %d", i)
			items = append(items, loopItem{Number: n, Title: title})
			wantRows = append(wantRows, fmt.Sprintf("#%d  %s", n, title))
		}
		f := &stubListForge{items: items}
		var gotRows []string
		got, err := selectForgeNumbers(context.Background(), f, "Issue", "owner/repo", defaultNeedsHumanLabel, io.Discard, func(_ string, rows []string) ([]string, error) {
			gotRows = slices.Clone(rows)
			return []string{rows[4]}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if f.excludeLabel != defaultNeedsHumanLabel {
			t.Fatalf("excludeLabel = %q, want %q", f.excludeLabel, defaultNeedsHumanLabel)
		}
		if !slices.Equal(gotRows, wantRows) || !slices.Equal(got, []int{95}) {
			t.Fatalf("got rows %q and numbers %v, want %q and [95]", gotRows, got, wantRows)
		}
	})

	t.Run("caps eligible items at 100 after exclusion", func(t *testing.T) {
		items := make([]loopItem, 0, 106)
		items = append(items, loopItem{Number: 999, Title: "paused", Labels: []string{"needs-human"}})
		for i := 1; i <= 105; i++ {
			items = append(items, loopItem{Number: i, Title: fmt.Sprintf("eligible %d", i)})
		}
		f := &stubListForge{items: items}
		var gotRows []string
		if _, err := selectForgeNumbers(context.Background(), f, "PR", "owner/repo", defaultNeedsHumanLabel, io.Discard, func(_ string, rows []string) ([]string, error) {
			gotRows = slices.Clone(rows)
			return nil, nil
		}); err != nil {
			t.Fatal(err)
		}
		if len(gotRows) != 100 || gotRows[0] != "#1  eligible 1" || gotRows[99] != "#100  eligible 100" {
			t.Fatalf("got %d rows (first=%q last=%q), want 100 rows #1..#100", len(gotRows), gotRows[0], gotRows[len(gotRows)-1])
		}
	})
}

func TestLoopCommandInteractiveNeedsHumanFilter(t *testing.T) {
	origTerminal := loopTerminal
	origPicker := pickLoopItems
	t.Cleanup(func() {
		loopTerminal = origTerminal
		pickLoopItems = origPicker
	})
	loopTerminal = func(io.Reader) bool { return true }

	baseItems := []loopItem{
		{Number: 1, Title: "default paused", Labels: []string{"Needs-Human"}},
		{Number: 2, Title: "custom paused", Labels: []string{"custom-wait"}},
		{Number: 3, Title: "eligible", Labels: []string{"bug"}},
	}
	allPausedItems := []loopItem{
		{Number: 10, Title: "paused", Labels: []string{"needs-human"}},
	}

	for _, issues := range []bool{false, true} {
		kind := "PR"
		name := "pr-loop"
		if issues {
			kind = "Issue"
			name = "issue-loop"
		}
		for _, tc := range []struct {
			caseName    string
			extraArgs   []string
			items       []loopItem
			wantExclude string
			wantRows    []string
			wantErrOut  string
		}{
			{
				caseName:    "default label",
				extraArgs:   []string{"--dry-run"},
				items:       baseItems,
				wantExclude: defaultNeedsHumanLabel,
				wantRows:    []string{"#2  custom paused", "#3  eligible"},
			},
			{
				caseName:    "custom label",
				extraArgs:   []string{"--needs-human-label", "custom-wait", "--dry-run"},
				items:       baseItems,
				wantExclude: "custom-wait",
				wantRows:    []string{"#1  default paused", "#3  eligible"},
			},
			{
				caseName:    "empty label disables filter",
				extraArgs:   []string{"--needs-human-label", "", "--dry-run"},
				items:       baseItems,
				wantExclude: "",
				wantRows:    []string{"#1  default paused", "#2  custom paused", "#3  eligible"},
			},
			{
				caseName:    "all excluded with background submits no job",
				extraArgs:   []string{"--background"},
				items:       allPausedItems,
				wantExclude: defaultNeedsHumanLabel,
				wantErrOut:  fmt.Sprintf("No open %ss found without label %q.\n", kind, defaultNeedsHumanLabel),
			},
		} {
			t.Run(name+"/"+tc.caseName, func(t *testing.T) {
				stateHome := t.TempDir()
				t.Setenv("XDG_STATE_HOME", stateHome)
				f := &stubListForge{items: tc.items}
				var gotRows []string
				pickerCalled := false
				pickLoopItems = func(gotKind string, rows []string) ([]string, error) {
					pickerCalled = true
					if gotKind != kind {
						t.Fatalf("picker kind = %q, want %q", gotKind, kind)
					}
					gotRows = slices.Clone(rows)
					return nil, nil
				}
				cmd := newLoopCommand(issues)
				args := append([]string{"--agent", "codex", "--repo", "owner/repo"}, tc.extraArgs...)
				cmd.SetArgs(args)
				var stdout, stderr bytes.Buffer
				cmd.SetOut(&stdout)
				cmd.SetErr(&stderr)
				ctx := context.WithValue(t.Context(), forgeContextKey{}, f)
				if err := cmd.ExecuteContext(ctx); err != nil {
					t.Fatalf("%v (stdout=%q stderr=%q)", err, stdout.String(), stderr.String())
				}
				if f.excludeLabel != tc.wantExclude {
					t.Fatalf("excludeLabel = %q, want %q", f.excludeLabel, tc.wantExclude)
				}
				wantCalled := len(tc.wantRows) > 0
				if pickerCalled != wantCalled || !slices.Equal(gotRows, tc.wantRows) {
					t.Fatalf("picker called=%v (want %v), rows=%q (want %q)", pickerCalled, wantCalled, gotRows, tc.wantRows)
				}
				if tc.wantErrOut != "" && stderr.String() != tc.wantErrOut {
					t.Fatalf("stderr = %q, want %q", stderr.String(), tc.wantErrOut)
				}
				if len(f.reads) != 0 {
					t.Fatalf("unexpected forge reads: %v", f.reads)
				}
				var files []string
				if err := filepath.WalkDir(stateHome, func(path string, d fs.DirEntry, err error) error {
					if err == nil && !d.IsDir() {
						files = append(files, path)
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if len(files) != 0 {
					t.Fatalf("expected no background job files in XDG_STATE_HOME, found %v", files)
				}
			})
		}
	}
}

func TestInteractiveLoopRerun(t *testing.T) {
	terminal, items, agents := loopTerminal, pickLoopItems, pickAgentRow
	t.Cleanup(func() { loopTerminal, pickLoopItems, pickAgentRow = terminal, items, agents })
	loopTerminal = func(io.Reader) bool { return true }
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfg := userConfig{Agents: map[string]agentPreset{"alpha": {Command: "codex"}, "review's choice": {Command: "pi"}}}
	for _, issues := range []bool{false, true} {
		for _, tc := range []struct {
			name string
			args []string
			want string
		}{
			{"numbers", nil, "9 7"},
			{"agents", []string{"-a", "7"}, "7"},
			{"both", []string{"-a"}, "9 7"},
			{"explicit", []string{"7"}, ""},
			{"cancel", []string{"-a"}, ""},
		} {
			cmd := newLoopCommand(issues)
			t.Run(cmd.Name()+"/"+tc.name, func(t *testing.T) {
				steps := []string{"Ready", "review's choice", "Continue"}
				pickAgentRow = func(_ string, rows []string) (int, error) {
					next := steps[0]
					steps = steps[1:]
					return slices.IndexFunc(rows, func(row string) bool { return strings.HasPrefix(row, next) }), nil
				}
				pickLoopItems = func(_ string, rows []string) ([]string, error) {
					if tc.name == "cancel" {
						return nil, nil
					}
					return []string{rows[1], rows[0]}, nil
				}
				f := &stubListForge{items: []loopItem{{Number: 7}, {Number: 9}}}
				ctx := context.WithValue(t.Context(), forgeContextKey{}, f)
				ctx = context.WithValue(ctx, userConfigKey{}, cfg)
				cmd.SetArgs(append([]string{"-A", "alpha", "-n", "--archive-sessions=false", "--extra-review", "alpha", "--extra-review", "alpha", "-R", "demo", "--stable-polls", "1"}, tc.args...))
				var stderr bytes.Buffer
				cmd.SetOut(io.Discard)
				cmd.SetErr(&stderr)
				if err := cmd.ExecuteContext(ctx); err != nil {
					t.Fatal(err)
				}
				want := ""
				if tc.want != "" {
					want = "Rerun: tmux-ai " + cmd.Name() + " " + tc.want + " --agent alpha --archive-sessions=false --dry-run --extra-review alpha --extra-review alpha"
					if tc.name != "numbers" {
						want += " --ready " + shellQuote("review's choice")
					}
					want += " --repo demo --stable-polls 1\n"
				}
				if stderr.String() != want {
					t.Fatalf("got %q, want %q", stderr.String(), want)
				}
			})
		}
	}
}

type failingBatchForge struct{ memoryLoopForge }

func (f *failingBatchForge) phase(ctx context.Context, repo string, n int) (prPhase, error) {
	if len(f.reads) == 1 {
		return "", fmt.Errorf("invalid repository")
	}
	return f.memoryLoopForge.phase(ctx, repo, n)
}

func TestLoopRerunAfterFailure(t *testing.T) {
	for _, issues := range []bool{false, true} {
		cmd := newLoopCommand(issues)
		t.Run(cmd.Name(), func(t *testing.T) {
			cmd.SetArgs([]string{"7", "9", "5", "-A", "codex", "-R", "demo", "-n", "-o", "--stable-polls", "1"})
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			ctx := context.WithValue(t.Context(), forgeContextKey{}, &failingBatchForge{})
			err := cmd.ExecuteContext(ctx)
			want := "Rerun: tmux-ai " + cmd.Name() + " 9 5 --agent codex --dry-run --repo demo --stable-polls 1"
			if err == nil || !strings.Contains(err.Error(), "invalid repository") || !strings.Contains(err.Error(), "1 of 3") || !strings.HasSuffix(err.Error(), want) {
				t.Fatalf("error = %v, want original cause, progress and %q", err, want)
			}
		})
	}
}

func TestLoopRetryProgress(t *testing.T) {
	cmd := newLoopCommand(true)
	if err := cmd.ParseFlags([]string{"-a", "--file", "batch", "--ready", "pi"}); err != nil {
		t.Fatal(err)
	}
	numbers := []int{4, 5, 6, 7}
	r := &loopRetry{done: make(map[int]bool)}
	r.complete(5)
	r.resume = 6
	cause := context.Canceled
	err := r.failure(cmd, numbers, cause)
	if !errors.Is(err, cause) || !strings.HasSuffix(err.Error(), "Rerun: tmux-ai issue-loop 6 4 7 --ready pi --observe") {
		t.Fatalf("lost saved handoff or earlier deferred item: %v", err)
	}
	r.complete(6)
	r.complete(7)
	err = r.failure(cmd, numbers, deferredIssueBatch{4})
	if !strings.HasSuffix(err.Error(), "Rerun: tmux-ai issue-loop 4 --ready pi") {
		t.Fatalf("deferred retry: %v", err)
	}
	r.complete(4)
	err = r.failure(cmd, numbers, cause)
	if !errors.Is(err, cause) || strings.Contains(err.Error(), "Rerun:") {
		t.Fatalf("cleanup failure after completion: %v", err)
	}
}
