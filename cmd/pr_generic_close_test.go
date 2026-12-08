package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckGenericCloseRecommendation(t *testing.T) {
	const head = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const base = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const stale = "cccccccccccccccccccccccccccccccccccccccc"
	bin := t.TempDir()
	mutations := filepath.Join(bin, "mutations")
	t.Setenv("TMUXAI_CLOSE_PR_MUTATIONS", mutations)
	const script = `#!/bin/sh
case "$6" in
  *'query($url: URI!, $label:'*)
    if [ "${10} ${12}" = 'label=lookup denied applyLabel=true' ]; then
      echo 'label lookup denied' >&2
      exit 1
    fi
    printf '%s' "$TMUXAI_CLOSE_PR_STATE" ;;
  *) echo 'unexpected GitHub mutation' >> "$TMUXAI_CLOSE_PR_MUTATIONS"; exit 2 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, tc := range []struct {
		name, liveState        string
		pr                     int
		reportHead, reportBase string
		replacement, label     string
		draft, queued          bool
		want                   string
		finish                 bool
		linkLost               bool
		assignmentChanged      bool
		linkCheckChangesDraft  bool
	}{
		{name: "verified recommendation without labeling", pr: 333, reportHead: head, reportBase: base, liveState: "OPEN", draft: true,
			replacement: "https://github.com/owner/repo/pull/332", want: "replacement PR: https://github.com/owner/repo/pull/332", finish: true},
		{name: "missing label still finishes", pr: 333, reportHead: head, reportBase: base, liveState: "OPEN", draft: true,
			label: "recommended-close", want: "repository label not found", finish: true},
		{name: "failed label lookup still finishes", pr: 333, reportHead: head, reportBase: base, liveState: "OPEN", draft: true,
			label: "lookup denied", want: "label lookup denied", finish: true},
		{name: "lost issue link prevents acceptance and labeling", pr: 333, reportHead: head, reportBase: base,
			liveState: "OPEN", draft: true, label: "recommended-close", linkLost: true},
		{name: "changed Draft assignment prevents labeling", pr: 333, reportHead: head, reportBase: base,
			liveState: "OPEN", draft: true, label: "recommended-close", assignmentChanged: true},
		{name: "Draft changes while verifying the issue link", pr: 333, reportHead: head, reportBase: base,
			liveState: "OPEN", draft: true, label: "recommended-close", assignmentChanged: true, linkCheckChangesDraft: true},
		{name: "stale recommendation skips issue lookup", pr: 333, reportHead: stale, reportBase: base,
			liveState: "OPEN", draft: true, label: "recommended-close", linkLost: true, want: "older head or base"},
		{name: "stale head", pr: 333, reportHead: stale, reportBase: base, liveState: "OPEN", draft: true, want: "older head or base"},
		{name: "stale live base", pr: 333, reportHead: head, reportBase: stale, liveState: "OPEN", draft: true, want: "older head or base"},
		{name: "wrong PR", pr: 334, reportHead: head, reportBase: base, liveState: "OPEN", draft: true, want: "invalid or mismatched close recommendation"},
		{name: "invalid replacement", pr: 333, reportHead: head, reportBase: base, liveState: "OPEN", draft: true,
			replacement: "https://github.com/owner/repo/issues/332", want: "invalid replacement PR URL"},
		{name: "PR left Draft", pr: 333, reportHead: head, reportBase: base, liveState: "OPEN"},
		{name: "queued PR", pr: 333, reportHead: head, reportBase: base, liveState: "OPEN", draft: true, queued: true},
		{name: "closed during verification", pr: 333, reportHead: head, reportBase: base, liveState: "CLOSED", draft: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TMUXAI_CLOSE_PR_STATE", fmt.Sprintf(`{"data":{"resource":{"number":333,"state":%q,"isDraft":%t,"isInMergeQueue":%t,"headRefOid":%q,"baseRef":{"target":{"oid":%q}}}}}`,
				tc.liveState, tc.draft, tc.queued, head, base))
			var verifyLink func(context.Context) error
			linkLost := errors.New("PR no longer links the issue")
			if tc.linkLost {
				t.Setenv("TMUXAI_CLOSE_PR_STATE", fmt.Sprintf(`{"data":{"resource":{"id":"pr","number":333,"state":"OPEN","isDraft":true,"isInMergeQueue":false,"headRefOid":%q,"baseRef":{"target":{"oid":%q}},"repository":{"label":{"id":"label"}}}}}`, head, base))
				verifyLink = func(context.Context) error { return linkLost }
			}
			task := &genericPRTask{dir: t.TempDir(), number: 333, phase: prDraft, url: "https://github.com/owner/repo/pull/333"}
			if tc.assignmentChanged {
				task.resumeReceipt = filepath.Join(task.dir, "active-draft.json")
				task.resumeDraftEvent = "original-draft"
				closeState := func(event string) string {
					return fmt.Sprintf(`{"data":{"resource":{"id":"pr","number":333,"state":"OPEN","isDraft":true,"isInMergeQueue":false,"headRefOid":%q,"baseRef":{"target":{"oid":%q}},"draftTransitions":{"nodes":[{"id":%q}]},"repository":{"label":{"id":"label"}}}}}`, head, base, event)
				}
				if tc.linkCheckChangesDraft {
					t.Setenv("TMUXAI_CLOSE_PR_STATE", closeState(task.resumeDraftEvent))
					verifyLink = func(context.Context) error {
						t.Setenv("TMUXAI_CLOSE_PR_STATE", closeState("new-draft"))
						return nil
					}
				} else {
					t.Setenv("TMUXAI_CLOSE_PR_STATE", closeState("new-draft"))
				}
			}
			writeReport := func(reportHead, reportBase string) {
				t.Helper()
				data, err := json.Marshal(genericCloseRecommendation{
					PR: tc.pr, Head: reportHead, Base: reportBase, Reason: "superseded", Replacement: tc.replacement,
				})
				if err != nil {
					t.Fatal(err)
				}
				if err := atomicReplaceFile(filepath.Join(task.dir, "recommend-close.json"), data); err != nil {
					t.Fatal(err)
				}
			}
			writeReport(tc.reportHead, tc.reportBase)
			var out bytes.Buffer
			err := task.checkCloseRecommendation(context.Background(), 333, prDraft, tc.label, verifyLink, &out)
			if tc.linkLost && tc.reportHead == head && tc.reportBase == base {
				if !errors.Is(err, linkLost) || out.Len() != 0 {
					t.Fatalf("recommendation accepted after link loss: error = %v, output = %q", err, &out)
				}
				if _, err := os.Stat(mutations); !os.IsNotExist(err) {
					t.Fatalf("GitHub mutation attempted after link loss: %v", err)
				}
				return
			}
			if tc.assignmentChanged {
				if !errors.Is(err, errDraftAssignmentChanged) || out.Len() != 0 {
					t.Fatalf("old Draft recommendation accepted: error = %v, output = %q", err, &out)
				}
				if _, err := os.Stat(mutations); !os.IsNotExist(err) {
					t.Fatalf("GitHub mutation attempted for an old Draft assignment: %v", err)
				}
				return
			}
			if tc.finish && !errors.Is(err, errPRCloseRecommended) || !tc.finish && err != nil {
				t.Fatalf("error = %v, want completion = %t", err, tc.finish)
			}
			if tc.want == "" && out.Len() != 0 || tc.want != "" && !strings.Contains(out.String(), tc.want) {
				t.Fatalf("output = %q, want %q", &out, tc.want)
			}
			if tc.reportHead == stale || tc.reportBase == stale {
				writeReport(head, base)
				if err := task.checkCloseRecommendation(context.Background(), 333, prDraft, "", nil, &out); !errors.Is(err, errPRCloseRecommended) {
					t.Fatalf("current report after stale report: %v", err)
				}
			}
		})
	}
}
