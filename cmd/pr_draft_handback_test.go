package cmd

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/llmore/tmux-ai/internal/tmux"
)

func TestParsePRDraftView(t *testing.T) {
	const checks = `[
		{"__typename":"CheckRun","workflowName":"CI","name":"test","conclusion":"FAILURE"},
		{"__typename":"CheckRun","workflowName":"CI","name":"lint","conclusion":"SUCCESS"},
		{"__typename":"CheckRun","name":"slow","conclusion":"TIMED_OUT"},
		{"__typename":"CheckRun","workflowName":"CI","name":"build","conclusion":"CANCELLED"},
		{"__typename":"CheckRun","workflowName":"CI","name":"pending","status":"IN_PROGRESS","conclusion":""},
		{"__typename":"StatusContext","context":"ci/legacy","state":"ERROR"},
		{"__typename":"StatusContext","context":"ci/ok","state":"SUCCESS"}]`
	for _, tt := range []struct {
		name, json, host, owner, repo, wantErr string
		failing                                []string
	}{
		{
			name: "failing checks", host: "github.com", owner: "owner", repo: "repo",
			json:    `{"url":"https://github.com/owner/repo/pull/389","headRefOid":"abc","statusCheckRollup":` + checks + `}`,
			failing: []string{"CI / test", "slow", "ci/legacy"},
		},
		{
			name: "enterprise host without checks", host: "ghe.example.com", owner: "org", repo: "tool",
			json: `{"url":"https://ghe.example.com/org/tool/pull/389","headRefOid":"abc","statusCheckRollup":[]}`,
		},
		{name: "different PR", json: `{"url":"https://github.com/owner/repo/pull/390"}`, wantErr: "invalid URL"},
		{name: "not a PR URL", json: `{"url":"https://github.com/owner/repo/issues/389"}`, wantErr: "invalid URL"},
		{name: "missing URL", json: `{"headRefOid":"abc"}`, wantErr: "invalid URL"},
		{name: "malformed", json: `{"url":`, wantErr: "invalid PR #389 check response"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			host, owner, repo, cause, err := parsePRDraftView([]byte(tt.json), 389)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil || host != tt.host || owner != tt.owner || repo != tt.repo || cause.Head != "abc" ||
				!reflect.DeepEqual(cause.FailingChecks, tt.failing) {
				t.Fatalf("got %s/%s/%s %+v, err=%v", host, owner, repo, cause, err)
			}
		})
	}
}

func TestParsePRDraftTimeline(t *testing.T) {
	wrap := func(nodes string) string {
		return `{"data":{"repository":{"pullRequest":{"timelineItems":{"nodes":` + nodes + `}}}}}`
	}
	for _, tt := range []struct {
		name, json, wantErr string
		want                prDraftCause
	}{
		{
			name: "bot conversion",
			json: wrap(`[{"__typename":"ConvertToDraftEvent","createdAt":"2026-12-01T09:17:20Z","actor":{"__typename":"Bot","login":"github-actions"}}]`),
			want: prDraftCause{Converted: true, Actor: "github-actions", Bot: true, At: "2026-12-01T09:17:20Z", Head: "h"},
		},
		{
			name: "agent conversion with the user's account",
			json: wrap(`[{"__typename":"ConvertToDraftEvent","createdAt":"2026-12-01T09:17:20Z","actor":{"__typename":"User","login":"kjelly"}}]`),
			want: prDraftCause{Converted: true, Actor: "kjelly", At: "2026-12-01T09:17:20Z", Head: "h"},
		},
		{
			name: "deleted actor is not automation",
			json: wrap(`[{"__typename":"ConvertToDraftEvent","createdAt":"2026-12-01T09:17:20Z","actor":null}]`),
			want: prDraftCause{Converted: true, At: "2026-12-01T09:17:20Z", Head: "h"},
		},
		{name: "latest transition marked ready", json: wrap(`[{"__typename":"ReadyForReviewEvent"}]`), want: prDraftCause{Head: "h"}},
		{name: "opened as draft", json: wrap(`[]`), want: prDraftCause{Head: "h"}},
		{name: "missing PR", json: `{"data":{"repository":{"pullRequest":null}}}`, wantErr: "did not include"},
		{name: "malformed", json: `{"data":`, wantErr: "invalid PR timeline response"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parsePRDraftTimeline([]byte(tt.json), prDraftCause{Head: "h"})
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got %+v, err=%v; want %+v", got, err, tt.want)
			}
		})
	}
}

func TestQueryPRDraftCauseWithFakeGH(t *testing.T) {
	dir := t.TempDir()
	const gh = `#!/bin/sh
case "$*" in
  'pr view 389 --repo ghe.example.com/org/tool --json url,headRefOid,statusCheckRollup'|'pr view 389 --json url,headRefOid,statusCheckRollup')
    printf '%s' '{"url":"https://ghe.example.com/org/tool/pull/389","headRefOid":"0123456789abcdef","statusCheckRollup":[{"__typename":"CheckRun","workflowName":"CI","name":"test","conclusion":"FAILURE"}]}' ;;
  'api --hostname ghe.example.com graphql -f query='*'CONVERT_TO_DRAFT_EVENT'*' -f owner=org -f name=tool -F number=389')
    printf '%s' '{"data":{"repository":{"pullRequest":{"timelineItems":{"nodes":[{"__typename":"ConvertToDraftEvent","createdAt":"2026-12-01T09:17:20Z","actor":{"__typename":"Bot","login":"github-actions"}}]}}}}}' ;;
  *) echo "unexpected gh arguments: $*" >&2; exit 2 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(gh), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	want := prDraftCause{Converted: true, Actor: "github-actions", Bot: true, At: "2026-12-01T09:17:20Z",
		Head: "0123456789abcdef", FailingChecks: []string{"CI / test"},
		apiHost: "ghe.example.com", apiRepo: "org/tool",
		failedRollup: []prCheckRollup{{Typename: "CheckRun", WorkflowName: "CI", Name: "test", Conclusion: "FAILURE"}},
	}
	for _, repo := range []string{"ghe.example.com/org/tool", ""} {
		got, err := queryPRDraftCause(context.Background(), repo, 389)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("repo=%q: got %+v, err=%v", repo, got, err)
		}
	}
	if _, err := queryPRDraftCause(context.Background(), "other/repo", 389); err == nil || !strings.Contains(err.Error(), "read PR #389 checks") {
		t.Fatalf("gh failure was not reported: %v", err)
	}
}

func TestPRDraftHandBack(t *testing.T) {
	bot := prDraftCause{Converted: true, Actor: "github-actions", Bot: true, At: "2026-12-01T09:17:20Z",
		Head: "0123456789abcdef", FailingChecks: []string{"CI / test"}}
	later := bot
	later.At = "2026-12-01T10:00:00Z"
	person := bot
	person.Actor, person.Bot = "kjelly", false
	queryErr := errors.New("network unavailable")
	type call struct {
		cause prDraftCause
		err   error
	}
	for _, tt := range []struct {
		name       string
		limit      int
		calls      []call
		busy       bool
		wantWaits  []bool
		wantIdle   int
		reports    int
		wantErr    string
		wantOutput []string
	}{
		{
			name: "person conversion keeps immediate hand-back", limit: 3, busy: true,
			calls: []call{{cause: person}, {cause: prDraftCause{}}}, wantWaits: []bool{false, false},
		},
		{
			name: "query failure falls back with a warning", limit: 3, busy: true,
			calls: []call{{err: queryErr}}, wantWaits: []bool{false},
			wantOutput: []string{"could not determine who converted it to Draft", "network unavailable"},
		},
		{
			name: "bot conversion waits for the reviewer once and counts once", limit: 3, busy: true,
			calls: []call{{cause: bot}, {cause: bot}}, wantWaits: []bool{true, true}, wantIdle: 2, reports: 1,
			wantOutput: []string{"github-actions converted it to Draft at 2026-12-01T09:17:20Z (automatic Draft 1/3)", "Failing checks on HEAD 0123456789ab: CI / test."},
		},
		{
			name: "idle reviewer is not awaited", limit: 3,
			calls: []call{{cause: bot}}, wantWaits: []bool{false}, wantIdle: 1, reports: 1,
		},
		{
			name: "conversions over the limit stop", limit: 1, busy: true,
			calls: []call{{cause: bot}, {cause: later}}, wantWaits: []bool{true}, wantIdle: 1, reports: 2,
			wantErr: "converted to Draft by github-actions 2 times, over --max-auto-drafts=1",
		},
		{
			name: "zero limit stops at the first bot conversion", limit: 0,
			calls: []call{{cause: bot}}, reports: 1, wantErr: "over --max-auto-drafts=0",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			queries, idleChecks := 0, 0
			h := &prDraftHandBack{number: 389, limit: tt.limit, out: &out,
				query: func(context.Context) (prDraftCause, error) {
					c := tt.calls[queries]
					queries++
					return c.cause, c.err
				},
				waitIdle: func(context.Context) (bool, error) { idleChecks++; return tt.busy, nil },
			}
			var waits []bool
			var err error
			for range tt.calls {
				var waited bool
				if waited, err = h.beforeDraft(context.Background()); err != nil {
					break
				}
				waits = append(waits, waited)
			}
			if tt.wantErr == "" && err != nil || tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("error = %v, want %q", err, tt.wantErr)
			}
			if !reflect.DeepEqual(waits, tt.wantWaits) || idleChecks != tt.wantIdle {
				t.Fatalf("waits=%v idle checks=%d; want %v and %d", waits, idleChecks, tt.wantWaits, tt.wantIdle)
			}
			for _, want := range tt.wantOutput {
				if !strings.Contains(out.String(), want) {
					t.Fatalf("output %q is missing %q", out.String(), want)
				}
			}
			if got := strings.Count(out.String(), "automatic Draft"); got != tt.reports {
				t.Fatalf("reported %d conversions, want %d: %q", got, tt.reports, out.String())
			}
		})
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	h := &prDraftHandBack{number: 389, limit: 3, out: &bytes.Buffer{},
		query: func(ctx context.Context) (prDraftCause, error) { return prDraftCause{}, ctx.Err() }}
	if _, err := h.beforeDraft(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation was treated as a recoverable query failure: %v", err)
	}
}

func TestPRLoopHandsBotDraftBackAfterReviewer(t *testing.T) {
	for _, tt := range []struct {
		name      string
		phases    []prPhase
		waits     []bool
		handErr   error
		want      []string
		wantCalls int
		wantErr   string
		confirmed bool
	}{
		{
			name:   "waiting reconfirms Draft before dispatch",
			phases: []prPhase{prReady, prReady, prDraft, prDraft, prDraft, prDraft, prReady, prReady, prMerged},
			waits:  []bool{true, false}, wantCalls: 2, confirmed: true,
			want: []string{"ready:$pr-review-merge 333", "draft:/pr-ready 333", "ready:$pr-review-merge 333"},
		},
		{
			name:   "ready again after waiting is not handed back",
			phases: []prPhase{prReady, prReady, prDraft, prDraft, prReady, prReady, prMerged},
			waits:  []bool{true}, wantCalls: 1, confirmed: true,
			want: []string{"ready:$pr-review-merge 333"},
		},
		{
			name:   "no wait dispatches immediately",
			phases: []prPhase{prReady, prReady, prDraft, prDraft, prMerged},
			waits:  []bool{false}, wantCalls: 1,
			want: []string{"ready:$pr-review-merge 333", "draft:/pr-ready 333"},
		},
		{
			name:   "initial draft is not a hand-back",
			phases: []prPhase{prDraft, prDraft, prReady, prReady, prMerged},
			want:   []string{"draft:/pr-ready 333", "ready:$pr-review-merge 333"},
		},
		{
			name:   "hand-back failure stops without dispatch",
			phases: []prPhase{prReady, prReady, prDraft, prDraft},
			waits:  []bool{false}, handErr: errors.New("over --max-auto-drafts=0"), wantCalls: 1,
			want: []string{"ready:$pr-review-merge 333"}, wantErr: "over --max-auto-drafts=0",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			o := testPRLoopOptions()
			// A wait restarts the phase clock, so a short timeout cannot expire
			// while the Draft state is being confirmed again.
			o.PhaseTimeout = 2 * time.Second
			calls := 0
			handBack := func(context.Context) (bool, error) {
				if calls >= len(tt.waits) {
					t.Fatal("unexpected hand-back")
				}
				waited := tt.waits[calls]
				calls++
				return waited, tt.handErr
			}
			sent, out, err := exercisePRLoopHandBack(t, o, phaseObservations(tt.phases...), nil, handBack)
			if tt.wantErr == "" && err != nil || tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("error = %v, want %q; output=%s", err, tt.wantErr, out)
			}
			if !reflect.DeepEqual(sent, tt.want) || calls != tt.wantCalls || strings.Contains(out, "confirming Draft again") != tt.confirmed {
				t.Fatalf("sent=%v hand-backs=%d output=%s", sent, calls, out)
			}
		})
	}

	o := testPRLoopOptions()
	o.StablePolls = 1
	sent, _, err := exercisePRLoopHandBack(t, o, phaseObservations(prQueued, prDraft, prMerged), nil,
		func(context.Context) (bool, error) { return false, nil })
	if err != nil || !reflect.DeepEqual(sent, []string{"draft:/pr-ready 333"}) {
		t.Fatalf("merge train Draft hand-back: sent=%v err=%v", sent, err)
	}
}

func TestWaitForPRPaneIdle(t *testing.T) {
	for _, tt := range []struct {
		name    string
		screens []string
		waited  bool
	}{
		{name: "already at prompt", screens: []string{"› Ask anything"}},
		{name: "busy reviewer", screens: []string{"• Working (3s • esc to interrupt)\n› Ask anything", "• Working (4s • esc to interrupt)\n› Ask anything", "› Ask anything"}, waited: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ex := tmux.NewFakeExecutor()
			ex.ExecResult["display-message -p -t %2 "+paneStateFormat] = "0|0||codex"
			screens := tt.screens
			ex.CaptureHook = func(string, int) (string, error) {
				if len(screens) == 0 {
					t.Fatal("kept polling after the reviewer returned to its prompt")
				}
				screen := screens[0]
				screens = screens[1:]
				return screen, nil
			}
			o := testPRLoopOptions()
			o.PollInterval, o.PhaseTimeout = time.Millisecond, time.Second
			var out bytes.Buffer
			waited, err := waitForPRPaneIdle(context.Background(), ex, "%2", o, &out)
			if err != nil || waited != tt.waited || len(screens) != 0 || strings.Contains(out.String(), "waiting for the ready agent") != tt.waited {
				t.Fatalf("waited=%v err=%v remaining=%v output=%q", waited, err, screens, out.String())
			}
		})
	}

	ex := tmux.NewFakeExecutor()
	ex.ExecResult["display-message -p -t %2 "+paneStateFormat] = "0|0||bash"
	if _, err := waitForPRPaneIdle(context.Background(), ex, "%2", testPRLoopOptions(), &bytes.Buffer{}); err == nil {
		t.Fatal("accepted a ready pane whose agent exited to the shell")
	}
}

func TestManagedAgentWaitsForIdleBeforeHandBack(t *testing.T) {
	for _, tt := range []struct {
		name, active string
		screens      []string
		waited       bool
	}{
		{name: "no active agent"},
		{name: "idle", active: "%2", screens: []string{"› Ask anything"}},
		{name: "busy", active: "%2", screens: []string{"• Working (1s • esc to interrupt)\n› Ask anything", "› Ask anything"}, waited: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ex := tmux.NewFakeExecutor()
			ex.ExecResult["display-message -p -t %2 "+paneStateFormat] = "0|0||codex"
			screens := tt.screens
			ex.CaptureHook = func(string, int) (string, error) {
				if len(screens) == 0 {
					t.Fatal("kept polling after the agent returned to its prompt")
				}
				screen := screens[0]
				screens = screens[1:]
				return screen, nil
			}
			o := testPRLoopOptions()
			o.PollInterval, o.PhaseTimeout = time.Millisecond, time.Second
			a := &managedPRAgents{executor: ex, options: o, out: &bytes.Buffer{}, activePane: tt.active}
			waited, err := a.waitForIdleAgent(context.Background())
			if err != nil || waited != tt.waited || len(screens) != 0 {
				t.Fatalf("waited=%v err=%v remaining=%v", waited, err, screens)
			}
		})
	}
}
