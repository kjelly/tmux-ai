package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestDraftCIFollowup(t *testing.T) {
	t.Run("SHA1", func(t *testing.T) { testDraftCIFollowup(t, pushedHead, liveTip, cachedTip) })
	t.Run("SHA256", func(t *testing.T) { testDraftCIFollowup(t, sha256Head, sha256Base, sha256Head[:63]+"0") })
}

func testDraftCIFollowup(t *testing.T, head, base, changed string) {
	handoff := &prDraftCIHandoff{Head: head, Base: base, Checks: []string{"CI / build", "external"}}
	const build = `{"__typename":"CheckRun","name":"build","status":"COMPLETED","conclusion":"SUCCESS","checkSuite":{"workflowRun":{"workflow":{"name":"CI"}}}}`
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
		{"skipped", head, base, strings.Replace(build, "SUCCESS", "SKIPPED", 1) + "," + external, "CI checks passed", true},
		{"neutral", head, base, strings.Replace(build, "SUCCESS", "NEUTRAL", 1) + "," + external, "CI checks passed", true},
		{"requeued", head, base, strings.Replace(build, "COMPLETED", "QUEUED", 1) + "," + external, "", true},
		{"cancelled", head, base, strings.Replace(build, "SUCCESS", "CANCELLED", 1), `"CI / build" (CANCELLED)`, true},
		{"ambiguous", head, base, build + "," + build + "," + external, "", true},
		{"changed head", changed, base, build + "," + external, "CI handoff expired", true},
		{"changed base", head, changed, build + "," + external, "CI handoff expired", true},
		{"already ready", head, base, build + "," + external, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := draftCIPageJSON(tc.head, tc.base, tc.rollup, tc.draft, false)
			result, err := draftCIFollowup(data, 333, handoff, nil)
			got := result.prompt
			if err != nil || tc.want == "" && got != "" || tc.want != "" && !strings.Contains(got, tc.want) {
				t.Fatalf("followup = %q, err = %v, want %q", got, err, tc.want)
			}
			wantResult := tc.want != "" && tc.head == head && tc.base == base
			if (result.result == handoff) != wantResult {
				t.Fatalf("CI revision binding = %+v, want bound result %t", result.result, wantResult)
			}
		})
	}
}

func draftCIPageJSON(head, base, rollup string, draft, more bool) []byte {
	// GitHub can report an older baseRefOid than the live base ref target.
	return fmt.Appendf(nil, `{"data":{"repository":{"pullRequest":{"number":333,"state":"OPEN","isDraft":%t,
		"headRefOid":%q,"baseRefOid":"eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee","baseRef":{"target":{"oid":%q}},"commits":{"nodes":[{"commit":{"oid":%q,
		"statusCheckRollup":{"contexts":{"pageInfo":{"hasNextPage":%t},"nodes":[%s]}}}}]}}}}}`,
		draft, head, base, head, more, rollup)
}

func TestDraftCIFollowupReadsAllPages(t *testing.T) {
	head, base, moved := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	handoff := &prDraftCIHandoff{Head: head, Base: base, Checks: []string{"external"}}
	first := draftCIPageJSON(head, base, "", true, true)
	const external = `{"__typename":"StatusContext","context":"external","state":"SUCCESS"}`
	for _, tc := range []struct {
		name, head, want string
		draft            bool
	}{
		{"check on next page", head, "CI checks passed", true},
		{"head changed between pages", moved, "CI handoff expired", true},
		{"no longer draft", head, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := append(append([]byte(nil), first...), draftCIPageJSON(tc.head, base, external, tc.draft, false)...)
			result, err := draftCIFollowup(data, 333, handoff, nil)
			got := result.prompt
			if err != nil || tc.want == "" && got != "" || tc.want != "" && !strings.Contains(got, tc.want) {
				t.Fatalf("followup = %q, err = %v, want %q", got, err, tc.want)
			}
		})
	}
	if _, err := draftCIFollowup(first, 333, handoff, nil); err == nil {
		t.Fatal("accepted a truncated paginated response")
	}
}

func TestDraftCIFollowupChecksDraftAssignment(t *testing.T) {
	head, base := strings.Repeat("a", 40), strings.Repeat("b", 40)
	handoff := &prDraftCIHandoff{Head: head, Base: base, Checks: []string{"external"}}
	const failed = `{"__typename":"StatusContext","context":"external","state":"FAILURE"}`
	response := draftCIPageJSON(head, base, failed, true, false)
	for _, tc := range []struct {
		name, saved, nodes string
		wantChanged        bool
	}{
		{name: "original assignment", nodes: `[]`},
		{name: "matching return to Draft", saved: "event-1", nodes: `[{"id":"event-1"}]`},
		{name: "new return to Draft on same revisions", saved: "event-1", nodes: `[{"id":"event-2"}]`, wantChanged: true},
		{name: "returned to Draft for first time", nodes: `[{"id":"event-2"}]`, wantChanged: true},
		{name: "missing event history"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := response
			if tc.nodes != "" {
				data = bytes.Replace(response, []byte(`"commits":`), []byte(`"draftTransitions":{"nodes":`+tc.nodes+`},"commits":`), 1)
			}
			result, err := draftCIFollowup(data, 333, handoff, &tc.saved)
			followup := result.prompt
			switch {
			case tc.wantChanged:
				if followup != "" || !errors.Is(err, errDraftAssignmentChanged) {
					t.Fatalf("stale assignment produced followup %q, err = %v", followup, err)
				}
			case tc.nodes == "":
				if followup != "" || err == nil {
					t.Fatalf("missing assignment produced followup %q, err = %v", followup, err)
				}
			default:
				if err != nil || !strings.Contains(followup, `"external" (FAILURE)`) {
					t.Fatalf("matching assignment produced followup %q, err = %v", followup, err)
				}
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
				nil,
				func(_ context.Context, phase prPhase) (string, error) {
					if phase == prDraft {
						return "CI passed", nil
					}
					return "", nil
				},
				nil, nil, func(context.Context, time.Duration) error { return nil }, time.Now, io.Discard)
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

func TestPRLoopKeepsDraftCIHandoffDuringPhaseQueryFailures(t *testing.T) {
	queryFailure := prObservation{err: &prQueryError{errors.New("GitHub temporarily unavailable")}}
	for _, tc := range []struct {
		name       string
		recovery   []prObservation
		wantResume bool
		wantError  string
	}{
		{"draft recovery", phaseObservations(prDraft, prMerged), true, ""},
		{"merged during outage", phaseObservations(prMerged), false, ""},
		{"terminal response", []prObservation{{err: errors.New("closed without being merged")}}, false, "closed without being merged"},
		{"phase deadline", nil, false, "stayed in draft"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := testPRLoopOptions()
			o.StablePolls = 1
			o.PhaseTimeout = 4 * o.PollInterval
			if len(tc.recovery) != 0 {
				o.PhaseTimeout += 2 * o.PollInterval
			}
			observations := append([]prObservation{{phase: prDraft}, queryFailure, queryFailure, queryFailure}, tc.recovery...)
			now := time.Unix(100, 0)
			var out bytes.Buffer
			var sent []string
			handedOff := false
			err := runPRLoop(context.Background(), o,
				func(context.Context, string, int) (prPhase, error) {
					if len(observations) == 0 {
						t.Fatal("queried past the expected observations")
					}
					observation := observations[0]
					observations = observations[1:]
					return observation.phase, observation.err
				},
				func(_ context.Context, _ prPhase, text string) error {
					sent = append(sent, text)
					return nil
				}, nil,
				func(context.Context, prPhase) (string, error) {
					if !handedOff {
						handedOff = true
						return "", nil
					}
					if len(observations) != 1 || observations[0].phase != prMerged {
						t.Fatal("polled CI without a fresh Draft observation")
					}
					return "CI did not pass", nil
				}, nil, func() bool { return handedOff },
				func(_ context.Context, delay time.Duration) error { now = now.Add(delay); return nil },
				func() time.Time { return now }, &out)
			wantSent := []string{"/pr-ready 333"}
			if tc.wantResume {
				wantSent = append(wantSent, "/pr-ready 333 CI did not pass")
			}
			if !reflect.DeepEqual(sent, wantSent) || strings.Count(out.String(), "retrying while waiting for Draft CI") != 3 {
				t.Fatalf("sent %q, output %q", sent, &out)
			}
			if tc.wantError == "" && err != nil || tc.wantError != "" && (err == nil || !strings.Contains(err.Error(), tc.wantError)) {
				t.Fatalf("error = %v, want %q", err, tc.wantError)
			}
		})
	}
}

func TestReadPRDraftCIHandoff(t *testing.T) {
	path := filepath.Join(t.TempDir(), "handoff.json")
	if got, err := (&prDraftCI{}).readHandoff(path); got != nil || err != nil {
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
		got, err := (&prDraftCI{}).readHandoff(path)
		if tc.valid && (got == nil || err != nil) || !tc.valid && (got != nil || err == nil) {
			t.Fatalf("handoff for %s = %v, %v", tc.checks, got, err)
		}
	}
}

func TestPollDraftCIResultUsesCurrentTaskFile(t *testing.T) {
	t.Run("SHA1", func(t *testing.T) { testPollDraftCIResult(t, pushedHead, liveTip) })
	t.Run("SHA256", func(t *testing.T) { testPollDraftCIResult(t, sha256Head, sha256Base) })
}

func testPollDraftCIResult(t *testing.T, head, base string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	dir := t.TempDir()
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	page := fmt.Sprintf(`{"data":{"repository":{"pullRequest":{"number":333,"state":"OPEN","isDraft":true,"headRefOid":%q,"baseRef":{"target":{"oid":%q}},"commits":{"nodes":[{"commit":{"oid":%q,"statusCheckRollup":{"contexts":{"nodes":[{"__typename":"StatusContext","context":"build","state":"SUCCESS"}]}}}}]}}}}}`, head, base, head)
	setCI := func(response string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\nprintf '%s' '"+response+"'\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	handoffPath := filepath.Join(dir, "handoff.json")
	writeRequest := func(request string) {
		t.Helper()
		data := fmt.Appendf(nil, `{"request":%q,"head_sha":%q,"base_sha":%q,"checks":["build"]}`, request, head, base)
		if err := os.WriteFile(handoffPath, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	original, replacement := strings.Repeat("1", 32), strings.Repeat("2", 32)
	writeRequest(original)
	var timingLog bytes.Buffer
	at := time.Unix(1000, 0)
	ctx = withLoopTiming(ctx, &timingLog, false)
	timer := timingFor(ctx)
	timer.now = func() time.Time { return at }
	timer.beginPR(333)
	timer.enter("draft")
	// No tmux executor is installed. Publishing CI must be independent of
	// whichever process is reading the pane when the request completes.
	var notices bytes.Buffer
	agents := &managedPRAgents{
		draftCI: &prDraftCI{dir: dir, prURL: "https://github.com/owner/repo/pull/333"},
		out:     &notices,
	}
	setCI(strings.Replace(page, "SUCCESS", "PENDING", 1))
	for range 2 {
		if waiting, err := agents.pollDraftCI(ctx, 333, nil, nil); err != nil || !waiting {
			t.Fatalf("pending CI: waiting=%v err=%v", waiting, err)
		}
	}
	if strings.Count(notices.String(), "waiting for CI (Draft handoff, HEAD "+head[:12]+", checks=1)") != 1 {
		t.Fatal(notices.String())
	}
	setCI(page)
	waiting, err := agents.pollDraftCI(ctx, 333, nil, func(context.Context, *prDraftCIHandoff) error {
		at = at.Add(4 * time.Minute)
		writeRequest(replacement)
		return nil
	})
	if err != nil || !waiting {
		t.Fatalf("superseded request: waiting = %t, err = %v", waiting, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "result-"+original+".txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("published superseded request: %v", err)
	}

	waiting, err = agents.pollDraftCI(ctx, 333, nil, nil)
	if err != nil || !waiting {
		t.Fatalf("current request: waiting = %t, err = %v", waiting, err)
	}
	if strings.Count(timingLog.String(), "finished CI wait elapsed=4m0s total=4m0s") != 1 {
		t.Fatal(timingLog.String())
	}
	result := filepath.Join(dir, "result-"+replacement+".txt")
	if err := publishTaskResult(result, "duplicate observer", nil); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(result)
	if err != nil || !strings.Contains(string(content), "checks passed at HEAD "+head+" and base "+base) {
		t.Fatalf("result = %q, err = %v", content, err)
	}
	// A push after the last client-side check cannot be excluded, so the result
	// must name its revision and make the agent recheck the current one.
	if !strings.Contains(string(content), "Recheck the current PR revision") {
		t.Fatalf("result does not tell the agent to recheck the live revision: %q", content)
	}
	waiting, err = agents.pollDraftCI(ctx, 333, nil, func(context.Context, *prDraftCIHandoff) error {
		t.Error("re-verified an already published result")
		return nil
	})
	if err != nil || waiting {
		t.Fatalf("already handled request: waiting = %t, err = %v", waiting, err)
	}
}

// The agent identity is checked after the slow GitHub work, so a replacement
// that appears while GitHub is queried must not receive the result.
func TestPollDraftCIChecksAgentLastBeforePublishing(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	head, base := strings.Repeat("a", 40), strings.Repeat("b", 40)
	page := fmt.Sprintf(`{"data":{"repository":{"pullRequest":{"number":333,"state":"OPEN","isDraft":true,"headRefOid":%q,"baseRef":{"target":{"oid":%q}},"commits":{"nodes":[{"commit":{"oid":%q,"statusCheckRollup":{"contexts":{"nodes":[{"__typename":"StatusContext","context":"build","state":"SUCCESS"}]}}}}]}}}}}`, head, base, head)
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\nprintf '%s' '"+page+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	request := strings.Repeat("3", 32)
	data := fmt.Appendf(nil, `{"request":%q,"head_sha":%q,"base_sha":%q,"checks":["build"]}`, request, head, base)
	if err := os.WriteFile(filepath.Join(dir, "handoff.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	var order []string
	replaced := true
	agents := &managedPRAgents{out: io.Discard, draftCI: &prDraftCI{dir: dir, prURL: "https://github.com/owner/repo/pull/333"}}
	agents.draftCI.verifyPublish = func(context.Context, *prDraftCIHandoff) error {
		order = append(order, "agent")
		if replaced {
			return errors.New("a replacement process holds the pane")
		}
		return nil
	}
	verifyResult := func(context.Context, *prDraftCIHandoff) error {
		order = append(order, "github")
		return nil
	}
	result := filepath.Join(dir, "result-"+request+".txt")
	if _, err := agents.pollDraftCI(ctx, 333, nil, verifyResult); err == nil {
		t.Fatal("published a CI result although the agent was replaced after the GitHub checks")
	}
	if _, err := os.Stat(result); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("result file exists for a replaced agent: %v", err)
	}
	if strings.Join(order, ",") != "github,agent" {
		t.Fatalf("the agent must be verified last, got %v", order)
	}
	replaced = false
	if waiting, err := agents.pollDraftCI(ctx, 333, nil, verifyResult); err != nil || !waiting {
		t.Fatalf("unchanged agent: waiting = %t, err = %v", waiting, err)
	}
	if _, err := os.Stat(result); err != nil {
		t.Fatalf("result was not published for the recorded agent: %v", err)
	}
}

// The final verification runs after the result is staged but before it is
// linked into place, so a failing check leaves no readable result at all.
func TestPollDraftCIVerifiesBetweenStagingAndLinking(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	head, base := strings.Repeat("a", 40), strings.Repeat("b", 40)
	page := fmt.Sprintf(`{"data":{"repository":{"pullRequest":{"number":333,"state":"OPEN","isDraft":true,"headRefOid":%q,"baseRef":{"target":{"oid":%q}},"commits":{"nodes":[{"commit":{"oid":%q,"statusCheckRollup":{"contexts":{"nodes":[{"__typename":"StatusContext","context":"build","state":"SUCCESS"}]}}}}]}}}}}`, head, base, head)
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\nprintf '%s' '"+page+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	request := strings.Repeat("4", 32)
	data := fmt.Appendf(nil, `{"request":%q,"head_sha":%q,"base_sha":%q,"checks":["build"]}`, request, head, base)
	if err := os.WriteFile(filepath.Join(dir, "handoff.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	result := filepath.Join(dir, "result-"+request+".txt")
	fail := true
	agents := &managedPRAgents{out: io.Discard, draftCI: &prDraftCI{dir: dir, prURL: "https://github.com/owner/repo/pull/333"}}
	agents.draftCI.verifyPublish = func(context.Context, *prDraftCIHandoff) error {
		if _, err := os.Stat(result); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("a readable result existed during the final verification: %v", err)
		}
		if fail {
			return errors.New("a replacement process holds the pane")
		}
		return nil
	}
	if _, err := agents.pollDraftCI(ctx, 333, nil, nil); err == nil {
		t.Fatal("published a CI result whose final verification failed")
	}
	if _, err := os.Stat(result); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a failed verification left a readable result: %v", err)
	}
	if agents.draftCI.handoff == nil {
		t.Fatal("the handoff must stay pending so the next poll can publish for the right agent")
	}
	fail = false
	if waiting, err := agents.pollDraftCI(ctx, 333, nil, nil); err != nil || !waiting {
		t.Fatalf("verified agent: waiting = %t, err = %v", waiting, err)
	}
	if _, err := os.Stat(result); err != nil {
		t.Fatalf("verified result was not published: %v", err)
	}
}

func TestPRLoopDraftCINetworkBackoff(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(`#!/bin/sh
echo "$GH_TEST_CI_ERROR" >&2
exit 1
`), 0700); err != nil {
		t.Fatal(err)
	}
	request := strings.Repeat("1", 32)
	data := fmt.Appendf(nil, `{"request":%q,"head_sha":%q,"base_sha":%q,"checks":["build"]}`, request, strings.Repeat("a", 40), strings.Repeat("b", 40))
	if err := os.WriteFile(filepath.Join(dir, "handoff.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	agents := &managedPRAgents{draftCI: &prDraftCI{dir: dir, prURL: "https://github.com/owner/repo/pull/333"}, out: io.Discard}
	o := testPRLoopOptions()
	o.StablePolls = 1
	t.Setenv("GH_TEST_CI_ERROR", "dial tcp: lookup api.github.com: i/o timeout")
	var delays []time.Duration
	sent := 0
	err := runPRLoop(context.Background(), o, func(context.Context, string, int) (prPhase, error) {
		if len(delays) == 4 {
			return prMerged, nil
		}
		return prDraft, nil
	}, func(context.Context, prPhase, string) error {
		sent++
		return nil
	}, nil, func(ctx context.Context, _ prPhase) (string, error) {
		_, err := agents.pollDraftCI(ctx, 333, nil, nil)
		return "", err
	}, nil, func() bool { return agents.draftCI.handoff != nil }, func(_ context.Context, delay time.Duration) error {
		delays = append(delays, delay)
		return nil
	}, time.Now, io.Discard)
	if err != nil || sent != 1 || !reflect.DeepEqual(delays, []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}) {
		t.Fatalf("err=%v sent=%d delays=%v", err, sent, delays)
	}
	if h := agents.draftCI.handoff; h == nil || h.Request != request {
		t.Fatalf("lost CI handoff: %+v", h)
	}
	t.Setenv("GH_TEST_CI_ERROR", "gh: Resource not accessible by integration (HTTP 403)")
	if _, err := agents.pollDraftCI(context.Background(), 333, nil, nil); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("expected immediate permission error, got %v", err)
	}
}
