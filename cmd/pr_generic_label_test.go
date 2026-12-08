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
  *'query($url: URI!, $label:'*)
    if [ -n "$TMUXAI_TEST_LATE_REPAIR" ]; then
      printf '%s' "$TMUXAI_TEST_LATE_REPAIR" > "$TMUXAI_TEST_REPAIR_PATH"
    fi
    if [ -e "$TMUXAI_TEST_LABEL_MUTATION" ] && [ -n "$TMUXAI_TEST_POST_LABEL_STATE" ]; then
      printf '%s' "$TMUXAI_TEST_POST_LABEL_STATE"
    else
      printf '%s' "$TMUXAI_TEST_LABEL_STATE"
    fi ;;
  *addLabelsToLabelable*)
    touch "$TMUXAI_TEST_LABEL_MUTATION"
    [ -z "$TMUXAI_TEST_POST_LABEL_STATE" ] || exit 0
    if [ -n "$TMUXAI_TEST_REPAIR_DURING_MUTATION" ]; then
      printf '%s' "$TMUXAI_TEST_REPAIR_DURING_MUTATION" > "$TMUXAI_TEST_REPAIR_PATH"
      if [ "$TMUXAI_TEST_FAIL_LABEL_RESPONSE" = true ]; then
        echo 'label response lost' >&2
        exit 1
      fi
      exit 0
    fi
    echo 'label permission denied' >&2
    exit 1 ;;
  *removeLabelsFromLabelable*) touch "$TMUXAI_TEST_LABEL_WITHDRAWAL" ;;
  *) exit 2 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(gh), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, head, base, labelID, wantErr                                 string
		mutation, pending, revoked, late, withdraw, failedReply, postStale bool
	}{
		{name: "head changed", head: stale, base: base, labelID: "label", wantErr: "head or base changed"},
		{name: "base changed", head: head, base: stale, labelID: "label", wantErr: "head or base changed"},
		{name: "label missing", head: head, base: base, wantErr: "repository label not found"},
		{name: "label denied", head: head, base: base, labelID: "label", wantErr: "label permission denied", mutation: true},
		{name: "head changed during mutation", head: head, base: base, labelID: "label", mutation: true, withdraw: true, postStale: true, wantErr: "changed during label mutation"},
		{name: "repair pending", head: head, base: base, labelID: "label", pending: true},
		{name: "repair published during label lookup", head: head, base: base, labelID: "label", late: true, wantErr: "repair before merge"},
		{name: "repair published during label mutation", head: head, base: base, labelID: "label", mutation: true, withdraw: true, wantErr: "repair before merge"},
		{name: "repair published during mutation with lost response", head: head, base: base, labelID: "label", mutation: true, withdraw: true, failedReply: true, wantErr: "repair before merge"},
		{name: "approval revoked", head: head, base: base, labelID: "label", revoked: true, wantErr: "approval revoked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := &genericPRTask{dir: t.TempDir(), number: 333, phase: prReady, url: "https://github.com/owner/repo/pull/333"}
			report := fmt.Sprintf(`{"pr":333,"head_sha":%q,"base_sha":%q}`, head, base)
			if err := os.WriteFile(filepath.Join(task.dir, readyToMergeReportFile), []byte(report), 0o600); err != nil {
				t.Fatal(err)
			}
			mutation := filepath.Join(task.dir, "mutation")
			withdrawal := filepath.Join(task.dir, "withdrawal")
			t.Setenv("TMUXAI_TEST_LABEL_WITHDRAWAL", withdrawal)
			t.Setenv("TMUXAI_TEST_LATE_REPAIR", "")
			t.Setenv("TMUXAI_TEST_REPAIR_DURING_MUTATION", "")
			t.Setenv("TMUXAI_TEST_FAIL_LABEL_RESPONSE", fmt.Sprint(tc.failedReply))
			t.Setenv("TMUXAI_TEST_REPAIR_PATH", filepath.Join(task.dir, "repair.json"))
			repair := fmt.Sprintf(`{"pr":333,"head_sha":%q,"reason":"repair before merge"}`, head)
			if tc.late {
				t.Setenv("TMUXAI_TEST_LATE_REPAIR", repair)
			}
			if tc.withdraw && !tc.postStale {
				t.Setenv("TMUXAI_TEST_REPAIR_DURING_MUTATION", repair)
			}
			t.Setenv("TMUXAI_TEST_LABEL_MUTATION", mutation)
			const state = `{"data":{"resource":{
				"id":"pr","number":333,"state":"OPEN","isDraft":false,"isInMergeQueue":false,
				"headRefOid":%q,"baseRef":{"target":{"oid":%q}},"repository":{"label":{"id":%q}}}}}`
			t.Setenv("TMUXAI_TEST_LABEL_STATE", fmt.Sprintf(state, tc.head, tc.base, tc.labelID))
			t.Setenv("TMUXAI_TEST_POST_LABEL_STATE", "")
			if tc.postStale {
				t.Setenv("TMUXAI_TEST_POST_LABEL_STATE", fmt.Sprintf(state, stale, tc.base, tc.labelID))
			}
			var out bytes.Buffer
			if tc.pending {
				task.pendingRepair = &genericPRBlocker{PR: task.number, Head: head, Reason: "repair before merge"}
			}
			var verify func(context.Context, string, string) error
			if tc.revoked {
				verify = func(context.Context, string, string) error { return fmt.Errorf("approval revoked") }
			}
			err := task.checkReadyToMerge(context.Background(), prReady, "ready-to-merge", nil, verify, &out)
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) || out.Len() != 0 {
				t.Fatalf("err = %v, want %q; output = %q", err, tc.wantErr, &out)
			}
			if tc.failedReply && !strings.Contains(err.Error(), "label response lost") {
				t.Fatalf("mutation response error was lost: %v", err)
			}
			_, statErr := os.Stat(mutation)
			if tc.mutation && statErr != nil || !tc.mutation && !os.IsNotExist(statErr) {
				t.Fatalf("mutation attempted = %t, want %t; stat error = %v", statErr == nil, tc.mutation, statErr)
			}
			_, statErr = os.Stat(withdrawal)
			if tc.withdraw && statErr != nil || !tc.withdraw && !os.IsNotExist(statErr) {
				t.Fatalf("withdrawal attempted = %t, want %t; stat error = %v", statErr == nil, tc.withdraw, statErr)
			}
		})
	}
}
