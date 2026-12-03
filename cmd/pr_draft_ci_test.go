package cmd

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDraftCIFollowup(t *testing.T) {
	head, base, changed := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	handoff := &prDraftCIHandoff{Head: head, Base: base, Checks: []string{"CI / build", "external"}}
	const build = `{"__typename":"CheckRun","workflowName":"CI","name":"build","conclusion":"SUCCESS"}`
	const external = `{"__typename":"StatusContext","context":"external","state":"SUCCESS"}`
	for _, tc := range []struct {
		name, head, base, rollup, want string
		draft                          bool
	}{
		{"success", head, base, build + "," + external, "CI checks passed", true},
		{"missing", head, base, build, "", true},
		{"empty", head, base, "", "", true},
		{"pending", head, base, build + "," + strings.Replace(external, "SUCCESS", "PENDING", 1), "", true},
		{"failure", head, base, strings.Replace(build, "SUCCESS", "FAILURE", 1), `"CI / build" (FAILURE)`, true},
		{"cancelled", head, base, strings.Replace(build, "SUCCESS", "CANCELLED", 1), `"CI / build" (CANCELLED)`, true},
		{"ambiguous", head, base, build + "," + build + "," + external, "", true},
		{"changed head", changed, base, build + "," + external, "head or base changed", true},
		{"changed base", head, changed, build + "," + external, "head or base changed", true},
		{"already ready", head, base, build + "," + external, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := fmt.Appendf(nil, `{"number":333,"state":"OPEN","isDraft":%t,"headRefOid":%q,"baseRefOid":%q,"statusCheckRollup":[%s]}`,
				tc.draft, tc.head, tc.base, tc.rollup)
			got, err := draftCIFollowup(data, 333, handoff)
			if err != nil || tc.want == "" && got != "" || tc.want != "" && !strings.Contains(got, tc.want) {
				t.Fatalf("followup = %q, err = %v, want %q", got, err, tc.want)
			}
		})
	}
}

func TestPRLoopCountsDraftCIContinuation(t *testing.T) {
	for _, maxActions := range []int{1, 3} {
		t.Run(fmt.Sprint(maxActions), func(t *testing.T) {
			o := testPRLoopOptions()
			o.StablePolls, o.MaxActions = 1, maxActions
			phases := []prPhase{prDraft, prReady, prMerged}
			var sent []string
			err := runPRLoop(context.Background(), o,
				func(context.Context, string, int) (prPhase, error) {
					phase := phases[0]
					phases = phases[1:]
					return phase, nil
				},
				func(_ context.Context, _ prPhase, text string) error { sent = append(sent, text); return nil },
				func(_ context.Context, phase prPhase) (string, error) {
					if phase == prDraft {
						return "CI passed", nil
					}
					return "", nil
				},
				nil, func(context.Context, time.Duration) error { return nil }, time.Now, io.Discard)
			if maxActions == 1 {
				if len(sent) != 1 || err == nil || !strings.Contains(err.Error(), "--max-actions=1") {
					t.Fatalf("sent %q, err = %v", sent, err)
				}
			} else if err != nil || len(sent) != 3 || sent[1] != "/pr-ready 333 CI passed" {
				t.Fatalf("sent %q, err = %v", sent, err)
			}
		})
	}
}

func TestReadPRDraftCIHandoff(t *testing.T) {
	path := filepath.Join(t.TempDir(), "handoff.json")
	if got, err := readPRDraftCIHandoff(path); got != nil || err != nil {
		t.Fatalf("missing handoff = %v, %v", got, err)
	}
	for _, tc := range []struct {
		checks string
		valid  bool
	}{
		{`["CI / build"]`, true},
		{`[]`, false},
		{`["CI / build", "CI / build"]`, false},
		{`["CI / build\n"]`, false},
	} {
		data := fmt.Appendf(nil, `{"head_sha":%q,"base_sha":%q,"checks":%s}`, strings.Repeat("a", 40), strings.Repeat("b", 40), tc.checks)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := readPRDraftCIHandoff(path)
		if tc.valid && (got == nil || err != nil) || !tc.valid && (got != nil || err == nil) {
			t.Fatalf("handoff for %s = %v, %v", tc.checks, got, err)
		}
	}
}
