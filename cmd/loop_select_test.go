package cmd

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestSelectLoopNumbers(t *testing.T) {
	const list = `printf '%s' '[{"number":7,"title":"標題\n#99"},{"number":8,"title":"second"}]'`
	for _, tc := range []struct {
		name, kind, repo, gh string
		selection            []string
		want                 []int
		wantErr              string
	}{
		{name: "PR multi", kind: "PR", repo: "owner/repo", gh: list, selection: []string{"#8  second", "#7  標題 #99"}, want: []int{8, 7}},
		{name: "issue single", kind: "Issue", gh: list, selection: []string{"#8  second"}, want: []int{8}},
		{name: "cancel", kind: "Issue", gh: list},
		{name: "empty list", kind: "PR", gh: "echo '[]'"},
		{name: "gh failure", kind: "Issue", gh: "echo offline >&2; exit 1", wantErr: "offline"},
		{name: "unknown", kind: "Issue", gh: list, selection: []string{"#99"}, wantErr: "unexpected"},
		{name: "duplicate", kind: "PR", gh: list, selection: []string{"#8  second", "#8  second"}, wantErr: "duplicate PR"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("PATH", dir)
			args := strings.ToLower(tc.kind) + " list --state open --limit 100 --json number,title"
			if tc.repo != "" {
				args += " --repo " + tc.repo
			}
			script := "#!/bin/sh\n" + `[ "$*" = "` + args + `" ] || exit 2` + "\n" + tc.gh + "\n"
			if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			var out strings.Builder
			called := false
			got, err := selectLoopNumbers(context.Background(), tc.kind, tc.repo, &out, func(kind string, rows []string) ([]string, error) {
				called = true
				if kind != tc.kind || !slices.Equal(rows, []string{"#7  標題 #99", "#8  second"}) {
					t.Fatalf("picker received %s %q", kind, rows)
				}
				return tc.selection, nil
			})
			if called != (tc.gh == list) || (err != nil) != (tc.wantErr != "") || err != nil && !strings.Contains(err.Error(), tc.wantErr) || !slices.Equal(got, tc.want) {
				t.Fatalf("picker called=%v, got %v, %v; output %q", called, got, err, out.String())
			}
		})
	}
}
