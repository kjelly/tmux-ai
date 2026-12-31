package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The full object IDs returned by GitHub in #276.
const (
	sha256Head = "7132073f4b630d8f175bec454cfaaf36c0afba251232c1bad36fd4b3d05b45b7"
	sha256Base = "c2c27c7055bedbdd8bc2afa44e5a9ef34aec4445df49c5a8f8de5cdc0a2d5e56"
)

func TestPRObjectIDRevision(t *testing.T) {
	g := candidateGitHub(t)
	t.Setenv("TEST_HEAD", sha256Head)
	t.Setenv("TEST_BASE", sha256Base)
	rev, err := g.readRevision(t.Context())
	if err != nil || rev.head != sha256Head || rev.base != sha256Base {
		t.Fatalf("revision = %+v, err = %v", rev, err)
	}
	for _, bad := range []string{
		"", sha256Head[:12], sha256Head[:39], sha256Head[:41], sha256Head[:63], sha256Head + "a",
		pushedHead[:39] + "g", sha256Head[:63] + "z", strings.ToUpper(sha256Head),
	} {
		for _, field := range []string{"TEST_HEAD", "TEST_BASE"} {
			t.Setenv(field, bad)
			if phase, err := g.pollForDispatch(t.Context(), false, false); phase != "" || !errors.As(err, new(*prQueryError)) {
				t.Errorf("%s=%q returned phase %q, err %v", field, bad, phase, err)
			}
			t.Setenv("TEST_HEAD", sha256Head)
			t.Setenv("TEST_BASE", sha256Base)
		}
	}
}

func TestPRObjectIDWorkflowView(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	publishFile(t, filepath.Join(dir, "gh"), `#!/bin/sh
printf '{"number":17,"state":"OPEN","isDraft":false,"headRefOid":"%s"}' "$TEST_HEAD"
`)
	for _, head := range []string{pushedHead, sha256Head, sha256Head[:63]} {
		t.Setenv("TEST_HEAD", head)
		view, err := readPRWorkflowView(t.Context(), "example/project", 17)
		if (err == nil) != (head == pushedHead || head == sha256Head) || err == nil && view.Head != head {
			t.Fatalf("workflow HEAD %q: %+v, %v", head, view, err)
		}
	}
}

// Stop after the Draft agent acknowledges its task. The same pane then
// finishes verification while the runner is down.
type objectIDForge struct {
	candidateLoopForge
	cancel context.CancelFunc
}

func (f *objectIDForge) revision(ctx context.Context, url string, n int) (genericPRRevision, error) {
	if _, err := os.Stat(filepath.Join(os.TempDir(), "draft")); err == nil && f.cancel != nil {
		f.cancel()
		f.cancel = nil
		return genericPRRevision{}, context.Canceled
	}
	rev, err := f.candidateLoopForge.revision(ctx, url, n)
	if _, statErr := os.Stat(filepath.Join(os.TempDir(), "merged")); statErr == nil {
		rev.phase = prMerged
	}
	return rev, err
}

func (*objectIDForge) closingInstruction(repo issueLoopRepository, item int) string {
	return githubForge{}.closingInstruction(repo, item)
}

func (*objectIDForge) issue(context.Context, issueLoopRepository, int, time.Duration) (issueLoopStatus, error) {
	var s issueLoopStatus
	data := `{"issue":{"number":16,"state":"OPEN","closedByPullRequestsReferences":{"totalCount":1,"nodes":[
		{"number":17,"url":"` + candidateURL + `","state":"OPEN","isDraft":true,"baseRepository":{"id":"R"}}]}}}`
	if _, err := os.Stat(filepath.Join(os.TempDir(), "merged")); err == nil {
		data = `{"issue":{"number":16,"state":"CLOSED","timelineItems":{"nodes":[
			{"closer":{"number":17,"state":"MERGED","baseRepository":{"id":"R"}}}]}}}`
	}
	err := json.Unmarshal([]byte(data), &s)
	return s, err
}

func (*objectIDForge) linkedPR(r issueLoopRepository, s issueLoopStatus) (issueLoopPR, error) {
	return githubForge{}.linkedPR(r, s)
}

func (f *objectIDForge) target(ctx context.Context, repo string, n int) (prCheckoutTarget, error) {
	if n == 18 {
		return prCheckoutTarget{Number: n, URL: "https://github.com/example/project/pull/18"}, nil
	}
	return f.candidateLoopForge.target(ctx, repo, n)
}

func (*objectIDForge) phase(_ context.Context, _ string, n int) (prPhase, error) {
	if n == 18 {
		return prMerged, nil
	}
	return prDraft, nil
}

func TestPRObjectIDBothLoops(t *testing.T) {
	for _, tc := range []struct{ name, head, base string }{
		{"SHA1", pushedHead, liveTip}, {"SHA256", sha256Head, sha256Base},
	} {
		for _, kind := range []string{"pr-loop", "issue-loop"} {
			t.Run(tc.name+"/"+kind, func(t *testing.T) {
				g := candidateGitHub(t)
				t.Setenv("TEST_HEAD", tc.head)
				t.Setenv("TEST_BASE", tc.base)
				installObjectIDAgents(t)
				root := os.TempDir()
				o := testPRLoopOptions()
				o.DraftPane, o.ReadyPane = "%33", "%34"
				o.DraftCommand, o.ReadyCommand = githubForge{}.prompts(false)
				o.GenericPrompts, o.PollInterval = true, time.Millisecond
				var out bytes.Buffer
				ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
				defer stop()
				f := &objectIDForge{}
				ctx = context.WithValue(ctx, forgeContextKey{}, f)
				first, cancel := context.WithCancel(ctx)
				defer cancel()
				f.cancel = cancel
				numbers := []int{17, 18}
				var issues *issueLoop
				if kind == "issue-loop" {
					numbers = []int{16}
					issues = &issueLoop{options: o, out: &out, repo: issueLoopRepository{ID: "R", URL: "https://github.com/example/project"}}
				}
				if err := runPRBatch(first, o, numbers, issues, &out); !errors.Is(err, context.Canceled) {
					t.Fatalf("before interruption: %v\n%s", err, &out)
				}
				data, err := os.ReadFile(filepath.Join(root, "draft"))
				if err != nil {
					t.Fatal(err)
				}
				dir := strings.TrimSpace(string(data))
				r, _, err := g.activeDraft(dir)
				if err != nil || r.Dispatch == nil || r.Dispatch.Head != tc.head || r.Dispatch.Base != tc.base {
					t.Fatalf("dispatch %+v: %v", r.Dispatch, err)
				}
				run := strings.NewReplacer(pushedHead, tc.head, liveTip, tc.base).Replace(validationFixture("1", 1, 0))
				publishFile(t, filepath.Join(dir, "validation.json"), "["+run+"]")
				for _, action := range []string{"begin", "submit"} {
					if err := g.draftCandidate(ctx, dir, action, "passed", "", io.Discard); err != nil {
						t.Fatal(err)
					}
				}
				data, err = os.ReadFile(filepath.Join(dir, draftVersionFile))
				var v draftVersion
				if err != nil || json.Unmarshal(data, &v) != nil || v.Head != tc.head || v.Base != tc.base {
					t.Fatalf("pin %s: %v", data, err)
				}
				o.Observe = true
				if err := runPRBatch(ctx, o, numbers, issues, &out); err != nil {
					t.Fatalf("observe: %v\n%s", err, &out)
				}
				sent, err := os.ReadFile(filepath.Join(root, "sent"))
				if err != nil || string(sent) != "draft\nreview\nready\n" || f.ready != 1 || strings.Contains(out.String(), "query failed") || strings.Count(out.String(), "merged; stopped") != len(numbers) {
					t.Fatalf("sent=%s ready=%d err=%v\n%s", sent, f.ready, err, &out)
				}
				rounds, err := g.reviewRounds()
				if err != nil || len(rounds) != 1 || rounds[0].Outcome != reviewPassed || rounds[0].Head != tc.head || rounds[0].Base != tc.base {
					t.Fatalf("rounds %+v: %v", rounds, err)
				}
				d := rounds[0].Dispatch
				if d == nil || len(d.Validation) != 1 || d.Validation[0].Head != tc.head || d.Validation[0].Base != tc.base {
					t.Fatalf("recorded validation: %+v", d)
				}
			})
		}
	}
}

func installObjectIDAgents(t *testing.T) {
	t.Helper()
	fakePRPaneForegroundGroup(t)
	root := os.TempDir()
	publishFile(t, filepath.Join(root, "git"), "#!/bin/sh\necho topic\n")
	publishFile(t, filepath.Join(root, "tmux"), `#!/bin/sh
set -eu
case "$1" in
 display-message)
   case "$5" in
    '#{pane_id}') echo "$4";;
    '#{pane_current_path}') echo "$TMPDIR";;
    '#{socket_path}'*) printf 'socket\n%s\n401\n' "$4";;
    *) echo '0|0||claude';;
   esac;;
 capture-pane) echo '❯ ';;
 load-buffer) cat "$4" > "$TMPDIR/pointer";;
 paste-buffer) ;;
 if-shell|send-keys)
   file=$(cut -d '"' -f 2 "$TMPDIR/pointer")
   dir=$(dirname "$file")
   mkdir "$dir/received"
   case "$dir" in
    */tmux-ai-draft-review-*)
      grep -Fq "at HEAD $TEST_HEAD against live base $TEST_BASE" "$file"
      printf '{"pr":17,"head_sha":"%s","base_sha":"%s","approved":true,"reason":"passed"}' "$TEST_HEAD" "$TEST_BASE" > "$dir/verdict.json"
      echo review >> "$TMPDIR/sent";;
    *) if grep -q 'draft-candidate begin' "$TMPDIR/pointer"; then
         echo "$dir" > "$TMPDIR/draft"
         echo draft >> "$TMPDIR/sent"
       else
         grep -Fq "accepted HEAD $TEST_HEAD and live base $TEST_BASE" "$file"
         touch "$TMPDIR/merged"
         echo ready >> "$TMPDIR/sent"
       fi;;
   esac;;
 *) exit 95;;
esac
`)
}
