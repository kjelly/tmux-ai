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

func TestLoopWrongTarget(t *testing.T) {
	for _, tc := range []struct {
		kind, state, view, loop string
		issue                   bool
	}{
		{"PullRequest", "CLOSED", "gh pr view 274", "tmux-ai pr-loop 274", true},
		{"Issue", "OPEN", "", "tmux-ai issue-loop 274", false},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			setupLoopTarget(t, tc.kind, tc.state)
			o := testPRLoopOptions()
			o.PollInterval = time.Millisecond
			var out bytes.Buffer
			err := executeLoop(t.Context(), &out, o, []int{274, 298}, tc.issue, "")
			if !isWrongTarget(err) || !strings.Contains(err.Error(), tc.state) || !strings.Contains(err.Error(), tc.loop) {
				t.Fatalf("%v\n%s", err, out.String())
			}
			if tc.view != "" && (!strings.Contains(err.Error(), tc.view) || strings.Index(err.Error(), tc.view) > strings.Index(err.Error(), tc.loop)) {
				t.Fatalf("%v\n%s", err, out.String())
			}
			if log, err := os.ReadFile(os.Getenv("LOG")); !os.IsNotExist(err) {
				t.Fatalf("unexpected operations %s (%v)", log, err)
			}
			h, err := readLoopHistory()
			if err != nil || len(h.foreground) != 1 {
				t.Fatalf("history %+v %v", h, err)
			}
			f := h.foreground[0]
			timeline, err := buildTimeline(h, f.PR, f.Issue, f.Repo)
			if err != nil {
				t.Fatal(err)
			}
			h.foreground = append(h.foreground, foregroundItem{State: taskDone, Updated: f.Updated}, foregroundItem{State: jobFailed, Reason: "failed", Updated: f.Updated})
			stats := summarizeLoopHistory(h, historyWindow{through: f.Updated})
			if stats.Tasks[inputError] != 1 || stats.Tasks[jobFailed] != 1 || stats.Decided != 2 || stats.Completion == nil || *stats.Completion != 0.5 {
				t.Fatal(stats)
			}
			for _, report := range []interface{ write(io.Writer) error }{stats, summarizeLoopFailures(h, historyWindow{through: f.Updated}), timeline} {
				out.Reset()
				if err := report.write(&out); err != nil {
					t.Fatal(err)
				}
				data, err := json.Marshal(report)
				if err != nil {
					t.Fatal(err)
				}
				for _, s := range []string{out.String(), string(data)} {
					if !strings.Contains(s, "input_error") || strings.Contains(s, "pane") || strings.Contains(s, "--observe") || strings.Contains(s, "branch") {
						t.Fatal(s)
					}
				}
			}
		})
	}
}

func setupLoopTarget(t *testing.T, kind, state string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("LOG", filepath.Join(dir, "log"))
	t.Setenv("RESULT", "")
	t.Setenv("KIND", kind)
	t.Setenv("STATE", state)
	const gh = `#!/bin/sh
case "$*" in
 "repo view"*) echo '{"id":"repo","url":"https://github.com/owner/repo","defaultBranchRef":{"name":"main"}}' ;;
 *issueOrPullRequest*number=274*)
 case "$RESULT" in
 missing) echo '{"data":{"node":{"issueOrPullRequest":null}}}'; exit 0 ;;
 denied) echo 'gh: Resource not accessible (HTTP 403)' >&2; exit 1 ;;
 timeout) exec sleep 5 ;;
 retry) if mkdir "$LOG.once" 2>/dev/null; then echo 'dial tcp: connection refused' >&2; exit 1; fi ;;
 esac
 printf '{"data":{"node":{"issueOrPullRequest":{"__typename":"%s","number":274,"prState":"%s","issueState":"%s"}}}}' "$KIND" "$STATE" "$STATE";;
 "api graphql"*issue=274*) echo 'gh: Could not resolve to an Issue with the number of 274.' >&2; exit 1 ;;
 "pr view 274 "*) echo 'GraphQL: Could not resolve to a PullRequest with the number of 274. (repository.pullRequest)' >&2; exit 1 ;;
 *) echo "$*" >> "$LOG"; exit 1 ;;
esac
`
	for name, src := range map[string]string{"gh": gh, "tmux": "#!/bin/sh\necho tmux >> \"$LOG\"; exit 1\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0700); err != nil {
			t.Fatal(err)
		}
	}
}

type cancelTargetRetry struct{ cancel context.CancelFunc }

func (w cancelTargetRetry) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("retrying")) {
		w.cancel()
	}
	return len(p), nil
}

func TestLoopTargetEvidence(t *testing.T) {
	for _, issue := range []bool{true, false} {
		kind := "Issue"
		if issue {
			kind = "PullRequest"
		}
		t.Run(kind+"/cancel", func(t *testing.T) {
			setupLoopTarget(t, kind, "OPEN")
			t.Setenv("RESULT", "retry")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			o := testPRLoopOptions()
			if err := executeLoop(ctx, cancelTargetRetry{cancel}, o, []int{274}, issue, ""); !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
		})
		for _, result := range []string{"missing", "denied", "timeout", "retry"} {
			t.Run(kind+"/"+result, func(t *testing.T) {
				setupLoopTarget(t, kind, "OPEN")
				t.Setenv("RESULT", result)
				o := testPRLoopOptions()
				o.PollInterval = time.Millisecond
				o.PhaseTimeout = time.Second
				o.Tracking = "defer"
				if result == "timeout" {
					o.PhaseTimeout = 100 * time.Millisecond
				}
				var out bytes.Buffer
				err := executeLoop(t.Context(), &out, o, []int{274}, issue, "")
				if err == nil || isWrongTarget(err) != (result == "retry") {
					t.Fatalf("%v\n%s", err, out.String())
				}
				switch result {
				case "denied":
					if !strings.Contains(err.Error(), "403") {
						t.Fatal(err)
					}
				case "timeout":
					if !errors.Is(err, context.DeadlineExceeded) {
						t.Fatal(err)
					}
				case "retry":
					if !strings.Contains(out.String(), "retrying") {
						t.Fatal(out.String())
					}
				}
			})
		}
	}
}

func TestLoopTargetWorker(t *testing.T) {
	setupLoopTarget(t, "PullRequest", "CLOSED")
	oldModel, oldHost := model, ollamaHost
	t.Cleanup(func() { model, ollamaHost = oldModel, oldHost })
	dir := taskTestState(t)
	const id = "0000000000000001"
	saveTaskJob(t, dir, id, jobRunning, "issue-loop", []int{274, 298}, nil)
	if err := runLoopWorker(t.Context(), io.Discard, dir, id); !isWrongTarget(err) {
		t.Fatal(err)
	}
	saveTaskJob(t, dir, id, jobFailed, "issue-loop", []int{274, 298}, nil)
	h, err := readLoopHistory()
	if err != nil {
		t.Fatal(err)
	}
	w := historyWindow{through: time.Now()}
	stats := summarizeLoopHistory(h, w)
	failures := summarizeLoopFailures(h, w)
	if stats.Tasks[inputError] != 1 || stats.Decided != 0 || len(failures.Failures) != 1 || failures.Failures[0].Category != inputError {
		t.Fatal(stats, failures)
	}
	checkTimelineFormats(t, []string{"--issue", "274"}, []string{inputError}, []string{"pane", "branch", "--observe"})
}
