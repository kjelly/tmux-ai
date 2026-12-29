package cmd

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/llmore/tmux-ai/internal/ollama"
)

func TestAgentResourceRecovery(t *testing.T) {
	root := filepath.Join(t.TempDir(), "custom temp")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	f := hufuDependencies()
	ctx := context.WithValue(t.Context(), forgeContextKey{}, f)
	loop, _ := newTestIssueLoop(f, &out, "codex")
	file := filepath.Join(root, "blocked.txt")
	if err := os.WriteFile(file, []byte("insufficient temporary space, project requires 2 GiB"), 0600); err != nil {
		t.Fatal(err)
	}
	_, issueErr := loop.waitForDraftPR(ctx, 250, &managedPRAgents{}, "pane", file)
	mockLoopGH(t, `echo '{"data":{"resource":{"number":8,"state":"OPEN","isDraft":true,"isInMergeQueue":false,"headRefOid":"`+loopTestHead+`"}}}'`)
	task := &genericPRTask{dir: root, number: 8, phase: prDraft, url: "https://github.com/owner/repo/pull/8"}
	if err := os.WriteFile(filepath.Join(root, "blocker.json"), []byte(`{"pr":8,"head_sha":"`+loopTestHead+`","reason":"可用記憶體不足"}`), 0600); err != nil {
		t.Fatal(err)
	}
	prErr := task.checkBlocker(t.Context(), 8, prDraft, &out)
	if issueErr == nil || prErr == nil {
		t.Fatalf("missing blockers: %v %v %s", issueErr, prErr, &out)
	}
	bin := t.TempDir()
	t.Setenv("TMPDIR", root)
	t.Setenv("PATH", bin)
	for name, script := range map[string]string{
		"stat": `[ "$5" = "$TMPDIR" ] || exit 1
echo "4096 2097152 521666"`,
		"free": `echo "Mem: 10000000000 1 2 3 4 7654321000"`,
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	a := &loopSystemOne{out: &out, choose: func(context.Context, any, map[string]ollama.ChoiceQuestion) (map[string]ollama.ChoiceAnswer, error) {
		return map[string]ollama.ChoiceAnswer{"advice": loopTestAnswer("github")}, nil
	}}
	for _, tc := range []struct {
		issue         int
		err           error
		label, reason string
	}{
		{250, issueErr, "Issue #250 recovery", "2 GiB"},
		{0, prErr, "PR #8 recovery", "可用記憶體不足"},
	} {
		out.Reset()
		phase := prDraft
		if tc.issue != 0 {
			phase = issueImplementation
		}
		a.recovery(t.Context(), &out, prLoopOptions{Number: 8}, tc.issue, phase, nil, nil, tc.err)
		for _, want := range []string{tc.label, tc.reason, root, "8589934592", "2136743936", "7654321000", "observed", "owners", "processes"} {
			if !strings.Contains(out.String(), want) || strings.Contains(out.String(), "Verify the current GitHub") {
				t.Fatalf("want %q in %s", want, &out)
			}
		}
	}

	for _, err := range []error{&prAgentBlocker{reason: "signal: killed"}, &prQueryError{errors.New("no space left on device")}} {
		out.Reset()
		a.recovery(t.Context(), &out, prLoopOptions{}, 0, prDraft, nil, nil, err)
		if !strings.Contains(out.String(), "Verify the current GitHub") {
			t.Fatalf("changed unrelated advice: %s", &out)
		}
	}
}

func TestResourceRecoveryReadings(t *testing.T) {
	for _, tc := range []struct{ name, script, want string }{
		{"recovered", "echo '1 8589934592 2147483649'", "available=2147483649"},
		{"denied", "echo 'Permission denied' >&2; exit 1", "available=unknown"},
		{"timeout", "exec /bin/sleep 10", "available=unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			t.Setenv("PATH", bin)
			if err := os.WriteFile(filepath.Join(bin, "stat"), []byte("#!/bin/sh\n"+tc.script), 0700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			var out bytes.Buffer
			var advisor *loopSystemOne
			advisor.recovery(ctx, &out, prLoopOptions{}, 7, issueImplementation, nil, nil, &issueAgentBlocker{reason: "/tmp 空間不足，低於 2 GiB"})
			for _, want := range []string{"低於 2 GiB", tc.want, "available RAM=unknown", "timeout 10s", "head -n 30"} {
				if !strings.Contains(out.String(), want) {
					t.Fatalf("want %q in %s", want, &out)
				}
			}
		})
	}
}

func TestResourceShortageNeedsExplicitReport(t *testing.T) {
	for reason, want := range map[string]bool{
		"8 GiB tmpfs 剩約 1.99 GiB，未達專案的 2 GiB 門檻":          true,
		"/tmp 剩 1.99 GiB，低於專案門檻":                          true,
		"/tmp 空間不足，低於 2 GiB":                              true,
		"可用記憶體不足":                                         true,
		"/tmp 已滿":                                         true,
		"/tmp has 1.99 GiB free, below the project limit": true,
		"free space is below the 2 GiB minimum":           true,
		"insufficient temporary space":                    true,
		"write failed: no space left on device":           true,
		"RAM is too low":                                  true,
		"tmpfs is full":                                   true,
		"缺少必要的 param，測試覆蓋不足":                              false,
		"/tmp/clone 的 GitHub 權限不足":                        false,
		"test output is in /tmp/test.log, details below":  false,
		"TMPDIR=/tmp go test ./... : full suite fails":    false,
		"in-memory store regression blocks the full test": false,
		"signal: killed":                                  false,
	} {
		if got := resourceBlocker(&issueAgentBlocker{reason: reason}) != ""; got != want {
			t.Errorf("resource shortage %q = %v, want %v", reason, got, want)
		}
	}
}
