package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type returnForge struct {
	memoryLoopForge
	rev genericPRRevision
}

func (f returnForge) revision(context.Context, string, int) (genericPRRevision, error) {
	return f.rev, nil
}

func TestReadyReturnOffline(t *testing.T) {
	for _, issue := range []bool{false, true} {
		dir := taskTestState(t)
		t.Setenv("PATH", t.TempDir())
		at := time.Now().UTC().Truncate(24 * time.Hour).Add(-24*time.Hour + 9*time.Hour + 46*time.Minute + 11*time.Second)
		now := at.Add(-time.Minute)
		clock := func() time.Time { return now }
		a := loopAdmission{dir: filepath.Join(dir, "admission", "namespace"), token: "0000000000000001", historyRepo: "github.com/owner/repo"}
		a.record.Started = now
		item := 196
		args := []string{"timeline", "--pr", "196"}
		if issue {
			item = 7
			args = []string{"timeline", "--issue", "7"}
		}
		head, base, live := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
		forge := &returnForge{rev: genericPRRevision{phase: prDraft, head: head, base: live, draftHistoryKnown: true, draftEvent: "new"}}
		ctx := withLoopTiming(context.WithValue(t.Context(), forgeContextKey{}, forge), io.Discard, false)
		gate := draftReadyGate{dir: t.TempDir(), number: 196, out: io.Discard}
		if err := gate.saveApproval(draftReadyApproval{draftReadyCandidate: draftReadyCandidate{PR: 196, Head: head, Base: base}}); err != nil {
			t.Fatal(err)
		}
		task := genericPRTask{dir: t.TempDir(), number: 196, phase: prReady, now: clock}
		task.baseRefreshPrompt(&draftRevisionChangedError{head: head, base: base, readyBase: live})
		if err := saveLoopJSON(filepath.Join(task.dir, "repair.json"), genericPRBlocker{PR: 196, Head: head, Reason: "SECRET"}); err != nil {
			t.Fatal(err)
		}
		timing := timingFor(ctx)
		timing.now = clock
		timing.history = a.startHistory("run", item, issue)
		timing.history.link(196)
		o := testPRLoopOptions()
		o.Number, o.StablePolls = 196, 1
		phases := []prPhase{prReady, prDraft, prReady, prMerged}
		times := []time.Time{now, at, at.Add(1604 * time.Second), at.Add(1843 * time.Second)}
		query := func(context.Context, string, int) (prPhase, error) {
			p := phases[0]
			now = times[0]
			phases, times = phases[1:], times[1:]
			if p == prDraft {
				return gate.pollForDispatch(ctx, true, false)
			}
			return p, nil
		}
		send := func(context.Context, prPhase, string) error { return nil }
		wait := func(context.Context, time.Duration) error { return nil }
		back := func(ctx context.Context) (bool, error) {
			status, err := task.confirmRepairHandoff(ctx, 196, io.Discard)
			if status != prRepairConfirmed {
				t.Fatalf("handoff: %v %v", status, err)
			}
			return false, err
		}
		if err := runPRLoop(ctx, o, query, send, nil, nil, back, nil, wait, clock, io.Discard); err != nil {
			t.Fatal(err)
		}
		first := failureRound("owner/repo", 196, at.Add(-time.Minute), reviewPassed)
		second := failureRound("owner/repo", 196, at.Add(1600*time.Second), reviewPassed)
		first.Round, second.Round = 1, 2
		timelineLedger(t, "ledger", first, second)
		for range 2 {
			h, err := readLoopHistory()
			if err != nil {
				t.Fatal(err)
			}
			w := historyWindow{from: at.Add(-time.Minute), through: now, repo: a.historyRepo}
			retro := summarizeRetro(h, w)
			failures := summarizeLoopFailures(h, w)
			if retro.Rounds != 2 || retro.Outcomes["passed"] != 2 || len(retro.Cases) != 0 || len(retro.Returns) != 1 || len(failures.Returns) != 1 || len(failures.Failures) != 0 {
				t.Fatalf("%+v %+v", retro, failures)
			}
		}
		for _, command := range [][]string{args, {"failures"}, {"retro"}} {
			for _, asJSON := range []bool{false, true} {
				c := newLoopEntryCommand()
				var out bytes.Buffer
				c.SetOut(&out)
				flags := append(command, "--repo", "owner/repo")
				if asJSON {
					flags = append(flags, "--json")
				}
				c.SetArgs(flags)
				if err := c.Execute(); err != nil {
					t.Fatal(err)
				}
				s := out.String()
				for _, want := range []string{"ready_agent", head, base, live, "ready_return", "1604", "1843"} {
					if !strings.Contains(s, want) {
						t.Fatalf("missing %s in %s", want, s)
					}
				}
				if strings.Count(s, "base_changed") != 1 || strings.Contains(s, "SECRET") || asJSON && !json.Valid(out.Bytes()) {
					t.Fatal(s)
				}
			}
		}
	}
}

func TestReadyReturnEvidence(t *testing.T) {
	at := time.Now().UTC()
	for _, tc := range []struct{ name, head, repair, want string }{
		{"changed HEAD", "d", "", "head_changed"},
		{"code repair despite base movement", "a", "fix defect", "repair"},
		{"agent requested revalidation", "a", "base_changed: reverify", "base_changed"},
		{"no agent evidence", "a", "", "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := testPRLoopOptions()
			o.jobProgress = &loopProgress{}
			timing := loopTiming{issueNumber: 7}
			timing.observeDraftReturn(&draftReadyApproval{draftReadyCandidate: draftReadyCandidate{Head: "a", Base: "b"}}, genericPRRevision{head: tc.head, base: "c"})
			timing.observeDraftReturn(nil, genericPRRevision{head: tc.head, base: "c"})
			if tc.repair != "" {
				timing.confirmReturn(&genericPRTask{repair: &genericPRBlocker{Head: tc.head, Reason: tc.repair}})
			}
			timing.recordPhase(o, prDraft, prReady, at)
			// Another runner merging after downtime cannot finish this interval.
			resumed := loopTiming{}
			resumed.recordPhase(o, prMerged, prReady, at.Add(time.Hour))
			dir := taskTestState(t)
			saveTaskJob(t, dir, "0000000000000001", jobDone, "issue-loop", []int{7}, o.jobProgress)
			h, err := readLoopHistory()
			if err != nil {
				t.Fatal(err)
			}
			w := historyWindow{from: at, through: at.Add(time.Hour), repo: "github.com/owner/repo"}
			rows := h.readyReturns(w)
			if len(rows) != 1 || rows[0].Reason != tc.want || rows[0].Ready != nil || rows[0].Merged != nil || rows[0].Issue != 7 {
				t.Fatal(rows)
			}
			w.from = at.Add(time.Second)
			if len(h.readyReturns(w)) != 0 {
				t.Fatal("included earlier return")
			}
			w.from, w.repo = at, "github.com/other/repo"
			if len(h.readyReturns(w)) != 0 {
				t.Fatal("included other repo")
			}
		})
	}
}
func TestReadyReturnLegacyAndFirstPass(t *testing.T) {
	f := foregroundItem{PR: 196, Stages: []foregroundStage{{Name: "ready"}, {Name: "draft"}, {Name: "ready"}}}
	timing := loopTiming{history: &f}
	o := testPRLoopOptions()
	timing.recordPhase(o, prDraft, "", time.Now())
	timing.recordPhase(o, prReady, prDraft, time.Now())
	timing.recordPhase(o, prMerged, prReady, time.Now())
	h := loopHistory{foreground: []foregroundItem{f}}
	if len(h.readyReturns(historyWindow{})) != 0 {
		t.Fatal("inferred return from legacy stages or normal merge")
	}
}

// A labeled merge train can also hand an accepted PR back to Draft.
func TestReadyReturnFromMergeTrain(t *testing.T) {
	at := time.Now().UTC()
	o := testPRLoopOptions()
	o.StablePolls = 1
	o.jobProgress = &loopProgress{}
	ctx := withLoopTiming(t.Context(), io.Discard, false)
	timingFor(ctx).now = func() time.Time { return at }
	phases := []prPhase{prReady, prQueued, prDraft, prReady, prMerged}
	query := func(context.Context, string, int) (prPhase, error) {
		p := phases[0]
		phases = phases[1:]
		at = at.Add(time.Second)
		return p, nil
	}
	send := func(context.Context, prPhase, string) error { return nil }
	wait := func(context.Context, time.Duration) error { return nil }
	if err := runPRLoop(ctx, o, query, send, nil, nil, nil, nil, wait, time.Now, io.Discard); err != nil {
		t.Fatal(err)
	}
	rows := o.jobProgress.Returns
	if len(rows) != 1 || rows[0].Ready == nil || *rows[0].Ready != 1 || rows[0].Merged == nil || *rows[0].Merged != 2 {
		t.Fatalf("%+v", rows)
	}
}
