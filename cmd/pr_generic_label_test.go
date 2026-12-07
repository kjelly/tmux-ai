package cmd

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestManualMergeLabelRequiresCurrentReviewAndSuccessfulMutation(t *testing.T) {
	const head = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const base = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const stale = "cccccccccccccccccccccccccccccccccccccccc"
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	const gh = `#!/bin/sh
case "$6" in
  *'query($url: URI!, $label:'*) printf '%s' "$TMUXAI_TEST_LABEL_STATE" ;;
  *addLabelsToLabelable*)
    touch "$TMUXAI_TEST_LABEL_MUTATION"
    echo 'label permission denied' >&2
    exit 1 ;;
  *) exit 2 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(gh), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, head, base, labelID, wantErr string
		mutation, pending, revoked         bool
	}{
		{name: "head changed", head: stale, base: base, labelID: "label", wantErr: "head or base changed"},
		{name: "base changed", head: head, base: stale, labelID: "label", wantErr: "head or base changed"},
		{name: "label missing", head: head, base: base, wantErr: "repository label not found"},
		{name: "label denied", head: head, base: base, labelID: "label", wantErr: "label permission denied", mutation: true},
		{name: "repair pending", head: head, base: base, labelID: "label", pending: true},
		{name: "approval revoked", head: head, base: base, labelID: "label", revoked: true, wantErr: "approval revoked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := &genericPRTask{dir: t.TempDir(), number: 333, phase: prReady, url: "https://github.com/owner/repo/pull/333"}
			report := fmt.Sprintf(`{"pr":333,"head_sha":%q,"base_sha":%q}`, head, base)
			if err := os.WriteFile(filepath.Join(task.dir, readyToMergeReportFile), []byte(report), 0o600); err != nil {
				t.Fatal(err)
			}
			mutation := filepath.Join(task.dir, "mutation")
			t.Setenv("TMUXAI_TEST_LABEL_MUTATION", mutation)
			t.Setenv("TMUXAI_TEST_LABEL_STATE", fmt.Sprintf(`{"data":{"resource":{
				"id":"pr","number":333,"state":"OPEN","isDraft":false,"isInMergeQueue":false,
				"headRefOid":%q,"baseRef":{"target":{"oid":%q}},"repository":{"label":{"id":%q}}}}}`, tc.head, tc.base, tc.labelID))
			var out bytes.Buffer
			if tc.pending {
				task.pendingRepair = &genericPRBlocker{PR: task.number, Head: head, Reason: "repair before merge"}
			}
			var verify func(context.Context, string, string) error
			if tc.revoked {
				verify = func(context.Context, string, string) error { return fmt.Errorf("approval revoked") }
			}
			err := task.checkReadyToMerge(context.Background(), prReady, "ready-to-merge", verify, &out)
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) || out.Len() != 0 {
				t.Fatalf("err = %v, want %q; output = %q", err, tc.wantErr, &out)
			}
			_, statErr := os.Stat(mutation)
			if tc.mutation && statErr != nil || !tc.mutation && !os.IsNotExist(statErr) {
				t.Fatalf("mutation attempted = %t, want %t; stat error = %v", statErr == nil, tc.mutation, statErr)
			}
		})
	}
}
