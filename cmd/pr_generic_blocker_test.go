package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestPRLoopGenericBlocker(t *testing.T) {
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
		taskDraft                       bool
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
		{name: "current Draft blocker", taskDraft: true, resultPR: 333, resultHead: head, state: "OPEN", draft: true, wantError: true},
		{name: "stale Draft head", taskDraft: true, resultPR: 333, resultHead: old, state: "OPEN", draft: true},
		{name: "Draft blocker for a different PR", taskDraft: true, resultPR: 334, resultHead: head, state: "OPEN", draft: true},
		{name: "Draft becomes Ready during recheck", taskDraft: true, resultPR: 333, resultHead: head, state: "OPEN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TMUXAI_TEST_GENERIC_BLOCKER_VIEW", fmt.Sprintf(`{"data":{"resource":{"number":333,"state":%q,"isDraft":%t,"isInMergeQueue":%t,"headRefOid":%q,"labels":{"nodes":[%s]}}}}`,
				tc.state, tc.draft, tc.queued, head, tc.labels))
			phase, label := prReady, "Ready"
			if tc.taskDraft {
				phase, label = prDraft, "Draft"
			}
			task := &genericPRTask{dir: t.TempDir(), number: 333, phase: phase, pane: "%7", url: "https://github.com/owner/repo/pull/333"}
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
						return phase, nil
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
					return "", task.checkBlocker(ctx, options.Number, phase, &out)
				},
				nil, nil, func(context.Context, time.Duration) error { return nil }, time.Now, &out)
			if tc.wantError {
				wantQueries := 1
				if tc.replacement {
					wantQueries = 2
				}
				var stop personStop
				if err == nil || !strings.Contains(err.Error(), label+" agent in pane %7") || !strings.Contains(err.Error(), reason) ||
					!errors.As(err, &stop) || queries != wantQueries || sends != 1 {
					t.Fatalf("err = %v, queries = %d, sends = %d, output = %q", err, queries, sends, out.String())
				}
			} else if err != nil || queries != 2 || sends != 1 || !strings.Contains(out.String(), "merged; stopped") {
				t.Fatalf("err = %v, queries = %d, sends = %d, output = %q", err, queries, sends, out.String())
			}
		})
	}
}

// A Ready agent can publish a repair handoff before GitHub reports Draft.
func TestPRLoopGenericReadyRepairHandoff(t *testing.T) {
	const (
		head   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		old    = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		reason = "invalid probabilities stop the collector"
	)
	dir := t.TempDir()
	const gh = `#!/bin/sh
if [ "$1 $2 $3 $4 $5 $7 $8" = 'api --hostname github.com graphql -f -f url=https://github.com/owner/repo/pull/333' ]; then
  count=$(cat "$TMUXAI_TEST_REPAIR_COUNT" 2>/dev/null || printf 0)
  count=$((count + 1))
  printf '%s' "$count" > "$TMUXAI_TEST_REPAIR_COUNT"
  view=$(sed -n "${count}p" "$TMUXAI_TEST_REPAIR_VIEWS")
  [ -n "$view" ] || view=$(tail -n 1 "$TMUXAI_TEST_REPAIR_VIEWS")
  printf '%s' "$view"
else
  exit 2
fi
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(gh), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	view := func(draft bool, sha string) string {
		return fmt.Sprintf(`{"data":{"resource":{"number":333,"state":"OPEN","isDraft":%t,"isInMergeQueue":false,"headRefOid":%q,"labels":{"nodes":[]}}}}`, draft, sha)
	}

	for _, tc := range []struct {
		name, reportHead string
		views            []string
		phases           []prPhase
		blocker          bool
		wantError        string
		wantDraftSends   int
		wantRepairPrompt bool
		wantIdleWaits    int
		wantCauseQueries int
		wantRepairPolls  int
	}{
		{
			// The observed order: the report precedes GitHub's Draft state.
			name: "Draft arrives after the report", reportHead: head,
			views:  []string{view(false, head), view(true, head)},
			phases: []prPhase{prReady, prDraft, prDraft, prMerged},
			// A matching blocker must not stop the batch during a repair handoff.
			blocker:        true,
			wantDraftSends: 1, wantRepairPrompt: true, wantIdleWaits: 2,
		},
		{
			name: "phase poll reports Draft before the revision query", reportHead: head,
			views:          []string{view(false, head), view(false, head), view(true, head)},
			phases:         []prPhase{prReady, prDraft, prDraft, prDraft, prMerged},
			wantDraftSends: 1, wantRepairPrompt: true, wantIdleWaits: 2,
			wantRepairPolls: 1,
		},
		{
			name: "revision query temporarily fails after the phase poll reports Draft", reportHead: head,
			views:          []string{view(false, head), "invalid response", view(true, head)},
			phases:         []prPhase{prReady, prDraft, prDraft, prDraft, prMerged},
			wantDraftSends: 1, wantRepairPrompt: true, wantIdleWaits: 2,
			wantRepairPolls: 1,
		},
		{
			name: "Draft never arrives", reportHead: head,
			views:     []string{view(false, head)},
			phases:    []prPhase{prReady},
			wantError: "PR #333 Ready agent in pane %7 handed HEAD aaaaaaaaaaaa back for repair, but GitHub did not report Draft at that HEAD within 3m0s: " + reason,
		},
		{
			name: "revision query never confirms Draft", reportHead: head,
			views:     []string{view(false, head)},
			phases:    []prPhase{prReady, prDraft},
			wantError: "PR #333 Ready agent in pane %7 handed HEAD aaaaaaaaaaaa back for repair, but GitHub did not report Draft at that HEAD within 3m0s: " + reason,
		},
		{
			name: "report for an older HEAD", reportHead: old,
			views:          []string{view(false, head), view(true, head)},
			phases:         []prPhase{prReady, prDraft, prMerged},
			wantDraftSends: 1, wantCauseQueries: 1,
		},
		{
			name: "Draft at a different HEAD", reportHead: head,
			views:          []string{view(true, old)},
			phases:         []prPhase{prReady, prDraft, prMerged},
			wantDraftSends: 1, wantCauseQueries: 1,
		},
		{
			name: "HEAD changes after confirmation before delivery", reportHead: head,
			views:          []string{view(false, head), view(true, head), view(true, head), view(true, old)},
			phases:         []prPhase{prReady, prDraft, prDraft, prMerged},
			wantDraftSends: 1, wantIdleWaits: 2,
		},
		{
			name: "PR becomes Ready again before delivery", reportHead: head,
			views:     []string{view(false, head), view(true, head), view(true, head), view(false, head)},
			phases:    []prPhase{prReady, prDraft, prDraft},
			wantError: "verify Ready repair handoff; Draft prompt was not sent: PR #333 is no longer an open Draft",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := t.TempDir()
			views := filepath.Join(state, "views")
			if err := os.WriteFile(views, []byte(strings.Join(tc.views, "\n")+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("TMUXAI_TEST_REPAIR_VIEWS", views)
			t.Setenv("TMUXAI_TEST_REPAIR_COUNT", filepath.Join(state, "count"))
			clock := time.Unix(0, 0)
			newTask := func(phase prPhase) *genericPRTask {
				return &genericPRTask{dir: t.TempDir(), number: 333, phase: phase, pane: "%7",
					url: "https://github.com/owner/repo/pull/333", repairTimeout: 3 * time.Minute,
					now: func() time.Time { clock = clock.Add(20 * time.Second); return clock }}
			}
			var task *genericPRTask
			publish := func(name string) {
				data := fmt.Appendf(nil, `{"pr":333,"head_sha":%q,"reason":%q}`, tc.reportHead, reason)
				if err := atomicReplaceFile(filepath.Join(task.dir, name), data); err != nil {
					t.Fatal(err)
				}
			}
			options := testPRLoopOptions()
			options.GenericPrompts = true
			options.StablePolls = 1
			queries, idleWaits, causeQueries, repairPolls := 0, 0, 0, 0
			var sent []prPhase
			var draftPrompt string
			var out bytes.Buffer
			guard := &prDraftHandBack{number: 333, limit: 3, out: &out,
				query: func(context.Context) (prDraftCause, error) {
					causeQueries++
					return prDraftCause{}, nil
				},
				waitIdle: func(context.Context) (bool, error) {
					idleWaits++
					return idleWaits == 1, nil
				},
				repair: func(ctx context.Context) (prRepairStatus, error) {
					return task.confirmRepairHandoff(ctx, 333, &out)
				},
				waitRepair: func(context.Context) error {
					repairPolls++
					return nil
				}}
			err := runPRLoop(context.Background(), options,
				func(context.Context, string, int) (prPhase, error) {
					phase := tc.phases[min(queries, len(tc.phases)-1)]
					queries++
					return phase, nil
				},
				func(ctx context.Context, phase prPhase, text string) error {
					if phase == prDraft {
						finding, err := task.repairPrompt(ctx, 333, &out)
						if err != nil {
							return err
						}
						draftPrompt = text + finding
					}
					sent = append(sent, phase)
					task = newTask(phase)
					if phase == prReady {
						publish("repair.json")
						if tc.blocker {
							publish("blocker.json")
						}
					}
					return nil
				},
				nil,
				func(ctx context.Context, phase prPhase) (string, error) {
					return "", task.checkBlocker(ctx, 333, phase, &out)
				},
				guard.beforeDraft, nil, func(context.Context, time.Duration) error { return nil }, time.Now, &out)
			if tc.wantError != "" {
				if err == nil || err.Error() != tc.wantError {
					t.Fatalf("err = %v, want %q\n%s", err, tc.wantError, &out)
				}
				if slices.Contains(sent, prDraft) {
					t.Fatalf("Draft was dispatched despite unverified handoff: %v", sent)
				}
				return
			}
			if err != nil || !strings.Contains(out.String(), "merged; stopped") {
				t.Fatalf("err = %v, output = %q", err, out.String())
			}
			draftSends := 0
			for _, phase := range sent {
				if phase == prDraft {
					draftSends++
				}
			}
			if draftSends != tc.wantDraftSends || idleWaits != tc.wantIdleWaits || causeQueries != tc.wantCauseQueries || repairPolls != tc.wantRepairPolls {
				t.Fatalf("sent = %v, idle waits = %d, cause queries = %d, repair polls = %d\n%s", sent, idleWaits, causeQueries, repairPolls, &out)
			}
			wantPrompt := "for repair at HEAD " + head + " with this finding: " + reason
			if tc.wantRepairPrompt && (!strings.Contains(out.String(), "waiting for GitHub to report Draft") ||
				!strings.Contains(out.String(), "returned HEAD aaaaaaaaaaaa to Draft for repair")) {
				t.Fatalf("repair handoff was not reported:\n%s", &out)
			}
			if strings.Contains(draftPrompt, wantPrompt) != tc.wantRepairPrompt || strings.Contains(draftPrompt, reason) != tc.wantRepairPrompt {
				t.Fatalf("Draft prompt = %q, want repair finding %t\n%s", draftPrompt, tc.wantRepairPrompt, &out)
			}
		})
	}
}

// One deadline bounds the GitHub query, the poll sleeps and the confirmation.
func TestGenericRepairDeadline(t *testing.T) {
	const (
		head   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		reason = "late Draft must not confirm the handoff"
	)
	dir := t.TempDir()
	const gh = `#!/bin/sh
[ -z "$TMUXAI_TEST_REPAIR_SLOW" ] || exec sleep 5
printf '{"data":{"resource":{"number":333,"state":"OPEN","isDraft":true,"isInMergeQueue":false,"headRefOid":"%s","labels":{"nodes":[]}}}}' "$TMUXAI_TEST_REPAIR_HEAD"
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(gh), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMUXAI_TEST_REPAIR_HEAD", head)
	newTask := func(timeout time.Duration, now func() time.Time) *genericPRTask {
		task := &genericPRTask{dir: t.TempDir(), number: 333, phase: prReady, pane: "%7",
			url: "https://github.com/owner/repo/pull/333", repairTimeout: timeout, now: now}
		data := fmt.Appendf(nil, `{"pr":333,"head_sha":%q,"reason":%q}`, head, reason)
		if err := atomicReplaceFile(filepath.Join(task.dir, "repair.json"), data); err != nil {
			t.Fatal(err)
		}
		return task
	}
	wantRejected := func(t *testing.T, task *genericPRTask, status prRepairStatus, err error, want string) {
		t.Helper()
		if err == nil || status == prRepairConfirmed || task.repair != nil {
			t.Fatalf("status = %v, err = %v, repair = %v; want rejection", status, err, task.repair)
		}
		for _, part := range []string{"PR #333", "HEAD aaaaaaaaaaaa", reason, want} {
			if !strings.Contains(err.Error(), part) {
				t.Fatalf("err = %q, missing %q", err, part)
			}
		}
	}

	t.Run("slow GitHub reply is cut at the deadline", func(t *testing.T) {
		t.Setenv("TMUXAI_TEST_REPAIR_SLOW", "1")
		task := newTask(100*time.Millisecond, nil)
		started := time.Now()
		var out bytes.Buffer
		status, err := task.confirmRepairHandoff(context.Background(), 333, &out)
		if elapsed := time.Since(started); elapsed > 2*time.Second {
			t.Fatalf("GitHub query ran for %s past the 100ms deadline", elapsed)
		}
		wantRejected(t, task, status, err, "did not report Draft at that HEAD within 100ms")
	})

	t.Run("Draft reported after the deadline is rejected", func(t *testing.T) {
		clock := time.Unix(0, 0)
		times := []time.Time{clock, clock.Add(time.Minute)}
		task := newTask(time.Minute, func() time.Time {
			now := times[0]
			if len(times) > 1 {
				times = times[1:]
			}
			return now
		})
		var out bytes.Buffer
		status, err := task.confirmRepairHandoff(context.Background(), 333, &out)
		wantRejected(t, task, status, err, "reported Draft at that HEAD only after the 1m0s deadline")
		if prompt, err := task.repairPrompt(context.Background(), 333, &out); prompt != "" || err != nil {
			t.Fatalf("repair prompt = %q, %v after a late confirmation", prompt, err)
		}
	})

	t.Run("confirmation in time survives a later recheck", func(t *testing.T) {
		clock := time.Unix(0, 0)
		task := newTask(time.Minute, func() time.Time { return clock })
		var out bytes.Buffer
		if status, err := task.confirmRepairHandoff(context.Background(), 333, &out); status != prRepairConfirmed || err != nil {
			t.Fatalf("status = %v, err = %v", status, err)
		}
		// The Ready agent can take longer than the deadline to return to its prompt.
		clock = clock.Add(time.Hour)
		if status, err := task.confirmRepairHandoff(context.Background(), 333, &out); status != prRepairConfirmed || err != nil || task.repair == nil {
			t.Fatalf("status = %v, err = %v, repair = %v", status, err, task.repair)
		}
		if delay := task.repairPollDelay(10 * time.Second); delay != 10*time.Second {
			t.Fatalf("poll delay = %s after confirmation", delay)
		}
	})

	t.Run("outer phase poll stops at the deadline", func(t *testing.T) {
		task := newTask(100*time.Millisecond, nil)
		task.pendingRepair = &genericPRBlocker{PR: 333, Head: head, Reason: reason}
		task.repairSince = time.Now()
		slow := func(ctx context.Context, _ string, _ int) (prPhase, error) {
			select {
			case <-ctx.Done():
				return "", &prQueryError{ctx.Err()}
			case <-time.After(5 * time.Second):
				return prReady, nil
			}
		}
		options := testPRLoopOptions()
		var out bytes.Buffer
		started := time.Now()
		err := runPRLoop(context.Background(), options, boundPRPhaseQuery(func() *genericPRTask { return task }, slow),
			func(context.Context, prPhase, string) error { t.Fatal("no command may be sent"); return nil },
			nil, nil, nil, nil, func(context.Context, time.Duration) error { return nil }, time.Now, &out)
		if elapsed := time.Since(started); elapsed > time.Second {
			t.Fatalf("phase poll ran for %s past the 100ms deadline", elapsed)
		}
		if err == nil {
			t.Fatal("phase poll past the deadline did not stop the loop")
		}
		for _, part := range []string{"PR #333", "HEAD aaaaaaaaaaaa", reason, "did not report Draft at that HEAD within 100ms"} {
			if !strings.Contains(err.Error(), part) {
				t.Fatalf("err = %q, missing %q", err, part)
			}
		}
	})

	t.Run("phase poll is unbounded without a pending repair", func(t *testing.T) {
		for _, task := range []*genericPRTask{nil, newTask(time.Nanosecond, nil)} {
			query := boundPRPhaseQuery(func() *genericPRTask { return task }, func(ctx context.Context, _ string, _ int) (prPhase, error) {
				if _, ok := ctx.Deadline(); ok {
					t.Fatal("phase poll was bounded without a pending repair")
				}
				return prReady, nil
			})
			if phase, err := query(context.Background(), "owner/repo", 333); phase != prReady || err != nil {
				t.Fatalf("phase = %q, err = %v", phase, err)
			}
		}
	})

	t.Run("poll sleeps end by the deadline", func(t *testing.T) {
		var task *genericPRTask
		if delay := task.repairPollDelay(10 * time.Second); delay != 10*time.Second {
			t.Fatalf("nil task poll delay = %s", delay)
		}
		clock := time.Unix(0, 0)
		task = newTask(time.Minute, func() time.Time { return clock })
		task.pendingRepair = &genericPRBlocker{PR: 333, Head: head, Reason: reason}
		task.repairSince = clock
		clock = clock.Add(50 * time.Second)
		if delay := task.repairPollDelay(time.Minute); delay != 10*time.Second {
			t.Fatalf("poll delay = %s, want the 10s left before the deadline", delay)
		}
		clock = clock.Add(time.Minute)
		if delay := task.repairPollDelay(time.Minute); delay != 0 {
			t.Fatalf("poll delay = %s after the deadline", delay)
		}
	})
}

func TestGenericReadyTaskSeparatesRepairFromBlocker(t *testing.T) {
	task := &genericPRTask{dir: "/tmp/task", number: 333, phase: prReady}
	text := task.blockerInstructions() + task.repairInstructions()
	for _, want := range []string{`"/tmp/task/blocker.json"`, "only for a blocker that the Draft phase cannot repair",
		`first atomically write "/tmp/task/repair.json"`, "then return the PR to Draft with gh pr ready --undo"} {
		if !strings.Contains(text, want) {
			t.Fatalf("Ready instructions missing %q:\n%s", want, text)
		}
	}
	task.phase = prDraft
	if task.repairInstructions() != "" {
		t.Fatal("Draft task should not offer a repair handoff")
	}
	text = genericDraftPRPrompt + task.blockerInstructions()
	for _, want := range []string{`"/tmp/task/blocker.json"`, "continue as the implementer", "A fixable review finding is work to complete", "a blocker that you cannot resolve within this task"} {
		if !strings.Contains(text, want) {
			t.Fatalf("Draft instructions missing %q:\n%s", want, text)
		}
	}
}
