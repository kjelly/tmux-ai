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
	}{
		{name: "current blocker", resultPR: 333, resultHead: head, state: "OPEN", wantError: true},
		{name: "stale head", resultPR: 333, resultHead: old, state: "OPEN"},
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
			if tc.resultPR != 0 {
				data := fmt.Appendf(nil, `{"pr":%d,"head_sha":%q,"reason":%q}`, tc.resultPR, tc.resultHead, reason)
				if err := os.WriteFile(filepath.Join(task.dir, "blocker.json"), data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			options := testPRLoopOptions()
			options.GenericPrompts = true
			options.StablePolls = 1
			queries, sends := 0, 0
			var out bytes.Buffer
			err := runPRLoop(context.Background(), options,
				func(context.Context, string, int) (prPhase, error) {
					queries++
					if queries == 1 {
						return prReady, nil
					}
					return prMerged, nil
				},
				func(context.Context, prPhase, string) error {
					sends++
					return nil
				},
				func(ctx context.Context, phase prPhase) (string, error) {
					return "", task.checkReadyBlocker(ctx, options.Number, phase, &out)
				},
				nil, func(context.Context, time.Duration) error { return nil }, time.Now, &out)
			if tc.wantError {
				if err == nil || !strings.Contains(err.Error(), "pane %7") || !strings.Contains(err.Error(), reason) ||
					queries != 1 || sends != 1 {
					t.Fatalf("err = %v, queries = %d, sends = %d, output = %q", err, queries, sends, out.String())
				}
			} else if err != nil || queries != 2 || sends != 1 || !strings.Contains(out.String(), "merged; stopped") {
				t.Fatalf("err = %v, queries = %d, sends = %d, output = %q", err, queries, sends, out.String())
			}
		})
	}
}
