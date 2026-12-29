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
	"time"

	"github.com/llmore/tmux-ai/internal/ollama"
)

const loopTestHead = "1111111111111111111111111111111111111111"
const loopTestBase = "2222222222222222222222222222222222222222"

func mockLoopGH(t *testing.T, script string) {
	t.Helper()
	path := t.TempDir()
	if err := os.WriteFile(filepath.Join(path, "gh"), []byte("#!/bin/sh\nset -eu\n"+script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", path+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func loopTestAnswer(choice string) ollama.ChoiceAnswer {
	confidence := 0.8
	return ollama.ChoiceAnswer{Choice: choice, Confidence: &confidence}
}

func TestSystemOneCIAdviceRunsOnceWithoutWaiting(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var output bytes.Buffer
	started := make(chan struct{}, 1)
	finish := make(chan struct{})
	a := &loopSystemOne{out: &output, choose: func(ctx context.Context, _ any, _ map[string]ollama.ChoiceQuestion) (map[string]ollama.ChoiceAnswer, error) {
		started <- struct{}{}
		select {
		case <-finish:
			return map[string]ollama.ChoiceAnswer{"advice": loopTestAnswer("environment")}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}}
	h := &prDraftHandBack{number: 7, limit: 3, advisor: a, out: &output,
		query: func(context.Context) (prDraftCause, error) {
			return prDraftCause{Bot: true, Converted: true, Actor: "ci", At: "today", Head: loopTestHead,
				FailingChecks: []string{"Build"}}, nil
		}}
	defer h.clearCIAdvice()
	for i := 0; i < 2; i++ {
		if retry, err := h.beforeDraft(ctx); retry || err != nil {
			t.Fatalf("beforeDraft = %v, %v", retry, err)
		}
	}
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("background advice did not start")
	}
	if strings.Contains(output.String(), "System One") || h.count != 1 || len(h.ciHistory) != 1 {
		t.Fatalf("unexpected early output or duplicate event: %s", output.String())
	}
	close(finish)
	select {
	case result := <-h.ciAdvice.result:
		if result.choice != "environment" {
			t.Fatalf("advice = %+v", result)
		}
		if result.text == "" {
			t.Fatal("missing advice")
		}
	case <-ctx.Done():
		t.Fatal("background advice did not finish")
	}
}

func TestSystemOneReviewAdviceUsesCurrentRevision(t *testing.T) {
	const cachedBase = "3333333333333333333333333333333333333333"
	t.Setenv("TMUXAI_TEST_HEAD", loopTestHead)
	t.Setenv("TMUXAI_TEST_BASE", loopTestBase)
	t.Setenv("TMUXAI_TEST_DRAFT", "false")
	mockLoopGH(t, fmt.Sprintf(`
case "$*" in
  'api --hostname github.com graphql '*'url=https://github.com/owner/repo/pull/7')
    printf '{"data":{"resource":{"number":7,"state":"OPEN","isDraft":%%s,"headRefOid":"%%s","baseRef":{"target":{"oid":"%%s"}}}}}' "$TMUXAI_TEST_DRAFT" "$TMUXAI_TEST_HEAD" "$TMUXAI_TEST_BASE" ;;
  *url,headRefOid,reviews,statusCheckRollup)
    printf '{"url":"https://github.com/owner/repo/pull/7","headRefOid":"%%s","baseRefOid":"%s","reviews":[{"state":"CHANGES_REQUESTED","body":"stale revision issue"}],"statusCheckRollup":[{"__typename":"CheckRun","name":"build","status":"COMPLETED","conclusion":"SUCCESS"}]}' "$TMUXAI_TEST_HEAD" ;;
  *pulls/7/comments*) printf '%%s' '[{"id":72,"body":"inline review issue","path":"file.go"}]' ;;
  'pr diff 7 --color=never'*) printf '%%s' '+new correction' ;;
  *) exit 2 ;;
esac`, cachedBase))
	a := &loopSystemOne{choose: func(_ context.Context, evidence any, qs map[string]ollama.ChoiceQuestion) (map[string]ollama.ChoiceAnswer, error) {
		payload, err := json.Marshal(evidence)
		if err != nil {
			return nil, err
		}
		for _, want := range []string{"stale revision issue", "inline review issue", "new correction", "SUCCESS", loopTestBase} {
			if !strings.Contains(string(payload), want) {
				t.Fatalf("missing %q in %s", want, payload)
			}
		}
		if len(qs) != 2 {
			t.Fatalf("questions = %v", qs)
		}
		return map[string]ollama.ChoiceAnswer{"0": loopTestAnswer("needs_review"), "1": loopTestAnswer("likely_addressed")}, nil
	}}
	ctx := context.Background()
	options := prLoopOptions{Number: 7}
	snapshot, guidance := a.review(ctx, options, "")
	if snapshot.Base != loopTestBase || !snapshot.current(ctx, options) ||
		!strings.Contains(guidance, "discussion_r72") || strings.Contains(guidance, "inline review issue") {
		t.Fatalf("unexpected snapshot or guidance: %+v, %q", snapshot, guidance)
	}
	// The cached baseRefOid stays unchanged while the live base branch advances.
	t.Setenv("TMUXAI_TEST_BASE", cachedBase)
	if snapshot.current(ctx, options) {
		t.Fatal("advice survived a live base change with an unchanged HEAD")
	}
	t.Setenv("TMUXAI_TEST_BASE", loopTestBase)
	t.Setenv("TMUXAI_TEST_DRAFT", "true")
	if snapshot.current(ctx, options) {
		t.Fatal("advice survived a return to Draft")
	}
	t.Setenv("TMUXAI_TEST_DRAFT", "false")
	t.Setenv("TMUXAI_TEST_HEAD", loopTestBase)
	if snapshot.current(ctx, options) {
		t.Fatal("advice survived a HEAD change")
	}
	t.Setenv("TMUXAI_TEST_HEAD", loopTestHead)
	if !snapshot.current(ctx, options) {
		t.Fatal("advice rejected the reviewed revision")
	}
}

func TestReviewPromptRechecksBaseAfterSupplementalVerification(t *testing.T) {
	const advancedBase = "3333333333333333333333333333333333333333"
	t.Setenv("TMUXAI_TEST_LIVE_BASE", loopTestBase)
	mockLoopGH(t, fmt.Sprintf(`
case "$*" in
  'api --hostname github.com graphql'*)
    printf '{"data":{"resource":{"number":7,"state":"OPEN","isDraft":false,"headRefOid":"%s","baseRef":{"target":{"oid":"%%s"}}}}}' "$TMUXAI_TEST_LIVE_BASE" ;;
  *) exit 2 ;;
esac`, loopTestHead))
	options := prLoopOptions{Number: 7, GenericPrompts: true}
	snapshot := loopReviewSnapshot{"https://github.com/owner/repo/pull/7", loopTestHead, loopTestBase}
	var out bytes.Buffer
	verify := func(context.Context) error {
		t.Setenv("TMUXAI_TEST_LIVE_BASE", advancedBase)
		return nil
	}
	prompt, err := preparePRReviewPrompt(context.Background(), options, &out, verify, nil, snapshot, "unverified guidance", "Ready")
	if err != nil || prompt != "Ready" || out.Len() > 0 {
		t.Fatalf("stale advice delivered: prompt = %q, log = %q, err = %v", prompt, out.String(), err)
	}
}

func TestReviewPromptUsesVerifiedDraftRevisionForAdvice(t *testing.T) {
	mockLoopGH(t, "exit 2")
	options := prLoopOptions{Number: 7, GenericPrompts: true}
	snapshot := loopReviewSnapshot{"https://github.com/owner/repo/pull/7", loopTestHead, loopTestBase}
	for _, tc := range []struct {
		name, base string
		wantAdvice bool
	}{
		{"matching approval requires no later GitHub read", loopTestBase, true},
		{"changed base discards advice", strings.Repeat("3", 40), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			verify := func(context.Context) (draftReadyCandidate, error) {
				return draftReadyCandidate{PR: 7, Head: loopTestHead, Base: tc.base}, nil
			}
			prompt, err := preparePRReviewPrompt(context.Background(), options, &out, nil, verify, snapshot, "triage", "Ready")
			if err != nil || !strings.Contains(prompt, "live base "+tc.base) ||
				!strings.Contains(prompt, "If only the live base differs, use the repair.json handoff") ||
				!strings.Contains(prompt, "If HEAD differs, report a blocker") ||
				!strings.Contains(prompt, "do not merge, enqueue or report manual readiness") ||
				strings.Contains(prompt, "triage") != tc.wantAdvice || (out.Len() > 0) != tc.wantAdvice {
				t.Fatalf("prompt = %q, log = %q, err = %v", prompt, out.String(), err)
			}
		})
	}
	stale := errors.New("PR revision changed before dispatch")
	prompt, err := preparePRReviewPrompt(context.Background(), options, &bytes.Buffer{}, nil,
		func(context.Context) (draftReadyCandidate, error) { return draftReadyCandidate{}, stale }, snapshot, "triage", "Ready")
	if !errors.Is(err, stale) || prompt != "" {
		t.Fatalf("a stale Draft approval allowed dispatch: prompt = %q, err = %v", prompt, err)
	}
}

func TestSystemOneIssueAndRecoveryAreAdvisory(t *testing.T) {
	mockLoopGH(t, `
case "$1" in
  issue) printf '%s' '{"number":7,"url":"https://github.com/owner/repo/issues/7","state":"OPEN","title":"Change pairing","body":"Implement this","comments":[{"body":"waiting for dependency"}]}' ;;
  *) exit 2 ;;
esac`)
	var status issueLoopStatus
	status.Issue.Number, status.Issue.URL = 7, "https://github.com/owner/repo/issues/7"
	var output bytes.Buffer
	a := &loopSystemOne{out: &output, choose: func(_ context.Context, _ any, _ map[string]ollama.ChoiceQuestion) (map[string]ollama.ChoiceAnswer, error) {
		return map[string]ollama.ChoiceAnswer{"advice": loopTestAnswer("dependency"), "source": loopTestAnswer("0")}, nil
	}}
	guidance := a.issue(context.Background(), "owner/repo", status)
	if !strings.Contains(guidance, "recent issue comment 1 of 1") || strings.Contains(guidance, "waiting for dependency") {
		t.Fatalf("issue guidance = %q", guidance)
	}
	a.choose = func(context.Context, any, map[string]ollama.ChoiceQuestion) (map[string]ollama.ChoiceAnswer, error) {
		return nil, errors.New("provider failed")
	}
	if guidance := a.issue(context.Background(), "owner/repo", status); guidance != "" {
		t.Fatalf("guidance on model failure = %q", guidance)
	}
	a.recovery(context.Background(), &output, prLoopOptions{}, 7, issueImplementation, nil, nil, errors.New("runner failed"))
	if !strings.Contains(output.String(), "Issue #7 recovery: Inspect the last active agent and checkout") {
		t.Fatalf("recovery guidance = %q", output.String())
	}
}
