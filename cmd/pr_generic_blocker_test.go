package cmd

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPRLoopGenericReadyBlocker(t *testing.T) {
	const (
		head   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		old    = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		reason = "PR has a merge conflict"
	)
	dir := t.TempDir()
	const gh = `#!/bin/sh
if [ "$1 $2 $3 $4 $5 $7 $8" = 'api --hostname github.com graphql -f -f url=https://github.com/owner/repo/pull/333' ]; then
  printf '%s' "$TMUXAI_TEST_GENERIC_BLOCKER_VIEW"
else
  exit 2
fi
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(gh), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	for _, tc := range []struct {
		name, resultHead, state, labels string
		resultPR                        int
		draft, queued, wantError        bool
		replacement                     bool
	}{
		{name: "current blocker", resultPR: 333, resultHead: head, state: "OPEN", wantError: true},
		{name: "stale head", resultPR: 333, resultHead: old, state: "OPEN"},
		{name: "replacement after stale head", resultPR: 333, resultHead: old, state: "OPEN", replacement: true, wantError: true},
		{name: "different PR", resultPR: 334, resultHead: head, state: "OPEN"},
		{name: "no result yet", state: "OPEN"},
		{name: "merged during recheck", resultPR: 333, resultHead: head, state: "MERGED"},
		{name: "queued during recheck", resultPR: 333, resultHead: head, state: "OPEN", queued: true},
		{name: "queue label during recheck", resultPR: 333, resultHead: head, state: "OPEN", labels: `{"name":"merge-queue"}`},
		{name: "draft during recheck", resultPR: 333, resultHead: head, state: "OPEN", draft: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TMUXAI_TEST_GENERIC_BLOCKER_VIEW", fmt.Sprintf(`{"data":{"resource":{"number":333,"state":%q,"isDraft":%t,"isInMergeQueue":%t,"headRefOid":%q,"labels":{"nodes":[%s]}}}}`,
				tc.state, tc.draft, tc.queued, head, tc.labels))
			task := &genericPRTask{dir: t.TempDir(), number: 333, phase: prReady, pane: "%7", url: "https://github.com/owner/repo/pull/333"}
			writeBlocker := func(sha string) {
				data := fmt.Appendf(nil, `{"pr":%d,"head_sha":%q,"reason":%q}`, tc.resultPR, sha, reason)
				if err := atomicReplaceFile(filepath.Join(task.dir, "blocker.json"), data); err != nil {
					t.Fatal(err)
				}
			}
			if tc.resultPR != 0 {
				writeBlocker(tc.resultHead)
			}
			options := testPRLoopOptions()
			options.GenericPrompts = true
			options.StablePolls = 1
			queries, sends := 0, 0
			var out bytes.Buffer
			err := runPRLoop(context.Background(), options,
				func(context.Context, string, int) (prPhase, error) {
					queries++
					if queries == 1 || tc.replacement && queries == 2 {
						return prReady, nil
					}
					return prMerged, nil
				},
				func(context.Context, prPhase, string) error {
					sends++
					return nil
				},
				nil,
				func(ctx context.Context, phase prPhase) (string, error) {
					if tc.replacement && queries == 2 {
						writeBlocker(head)
					}
					return "", task.checkReadyBlocker(ctx, options.Number, phase, &out)
				},
				nil, func(context.Context, time.Duration) error { return nil }, time.Now, &out)
			if tc.wantError {
				wantQueries := 1
				if tc.replacement {
					wantQueries = 2
				}
				if err == nil || !strings.Contains(err.Error(), "pane %7") || !strings.Contains(err.Error(), reason) ||
					queries != wantQueries || sends != 1 {
					t.Fatalf("err = %v, queries = %d, sends = %d, output = %q", err, queries, sends, out.String())
				}
			} else if err != nil || queries != 2 || sends != 1 || !strings.Contains(out.String(), "merged; stopped") {
				t.Fatalf("err = %v, queries = %d, sends = %d, output = %q", err, queries, sends, out.String())
			}
		})
	}
}
