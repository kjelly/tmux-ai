package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Unexpected calls panic instead of silently inheriting a GitHub implementation.
type memoryLoopForge struct {
	loopForge
	reads []int
	fail  error
}

func (*memoryLoopForge) name() string { return "memory" }

func (*memoryLoopForge) repository(context.Context, string) (issueLoopRepository, error) {
	return issueLoopRepository{ID: "R", path: "demo"}, nil
}

func (*memoryLoopForge) issue(_ context.Context, r issueLoopRepository, n int, _ time.Duration) (issueLoopStatus, error) {
	var s issueLoopStatus
	s.Issue.Number = n
	s.Issue.State = "OPEN"
	return s, nil
}

func (*memoryLoopForge) linkedPR(r issueLoopRepository, s issueLoopStatus) (issueLoopPR, error) {
	return issueLoopPR{Number: s.Issue.Number + 1, State: "OPEN", URL: "change-8"}, nil
}

func (f *memoryLoopForge) phase(_ context.Context, repo string, n int) (prPhase, error) {
	f.reads = append(f.reads, n)
	return prDraft, f.fail
}

func (*memoryLoopForge) prompts(bool) (string, string) { return "draft {pr}", "ready {pr}" }

func (*memoryLoopForge) hasLabel(context.Context, string, int, string) (bool, error) {
	return false, nil
}

func (*memoryLoopForge) list(context.Context, string, string, string) ([]loopItem, error) {
	return []loopItem{{Number: 7, Title: "task"}}, nil
}

func (*memoryLoopForge) relations(context.Context, issueLoopRepository, int, string) ([]string, error) {
	return nil, nil
}

func TestForgeLoopEntrypoints(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	for _, issues := range []bool{true, false} {
		f := &memoryLoopForge{}
		ctx := context.WithValue(t.Context(), forgeContextKey{}, f)
		cmd := newLoopCommand(issues)
		cmd.SetArgs([]string{"7", "--agent", "codex", "--repo", "demo", "--dry-run", "--stable-polls", "1"})
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		if err := cmd.ExecuteContext(ctx); err != nil {
			t.Fatalf("%v: %s", err, out.String())
		}
		want := 7
		if issues {
			want = 8
		}
		if !slices.Equal(f.reads, []int{want}) {
			t.Fatalf("queries %v, output %s", f.reads, out.String())
		}
		if strings.Contains(out.String(), "github.com") {
			t.Fatal(out.String())
		}
		if issues {
			l := issueLoop{repo: issueLoopRepository{ID: "R", path: "demo"}}
			if err := l.verifyHandoff(ctx, 7, 8); err != nil {
				t.Fatal(err)
			}
			if err := l.verifyHandoff(ctx, 7, 9); err == nil {
				t.Fatal("accepted unrelated PR")
			}
		}
	}
}

func TestForgeBindingAndRecovery(t *testing.T) {
	var job loopJob
	if err := json.Unmarshal([]byte(`{"Spec":{"Options":{"Repo":"o/r"}}}`), &job); err != nil {
		t.Fatal(err)
	}
	o := job.Spec.Options
	if err := o.validateForge(githubForge{}); err != nil {
		t.Fatal(err)
	}
	f := &memoryLoopForge{fail: errors.New("read failed")}
	ctx := context.WithValue(t.Context(), forgeContextKey{}, f)
	if err := executeLoop(ctx, io.Discard, o, []int{7}, true, ""); err == nil || len(f.reads) != 0 {
		t.Fatal("legacy job changed backend")
	}
	o.Forge = f.name()
	data, err := json.Marshal(o)
	if err != nil {
		t.Fatal(err)
	}
	var saved prLoopOptions
	if err = json.Unmarshal(data, &saved); err != nil || saved.validateForge(githubForge{}) == nil || saved.validateForge(f) != nil {
		t.Fatalf("lost backend: %s", data)
	}
	if _, err := queryPRPhase(ctx, "demo", 7); !errors.Is(err, f.fail) || len(f.reads) != 1 {
		t.Fatal(err)
	}
	ids, err := selectLoopNumbers(ctx, "PR", "demo", "", io.Discard, func(_ string, rows []string) ([]string, error) { return rows, nil })
	if err != nil || len(ids) != 1 || ids[0] != 7 {
		t.Fatalf("%v: %v", ids, err)
	}
}

func TestForgeAdmissionIsolation(t *testing.T) {
	dir := t.TempDir() + "/state"
	admission := func(backend string) *loopAdmission {
		a, err := newLoopAdmission(dir, issueLoopRepository{ID: "R", host: "example.org", backend: backend}, 2, "")
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	legacy, gh, other := admission(""), admission("github"), admission("memory")
	if gh.dir != legacy.dir || gh.dir == other.dir {
		t.Fatalf("admission namespaces: %s %s %s", legacy.dir, gh.dir, other.dir)
	}
}

func (*memoryLoopForge) validateSelector(string) error { return nil }

func TestForgeSessionAndReviewIdentity(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	o := prLoopOptions{Forge: "memory", ForgeRepoID: "ID", Repo: "demo"}
	pr, err := o.sessionTarget("pr", "change-7", 7)
	if err != nil {
		t.Fatal(err)
	}
	gate, err := o.reviewGate("change-7", 7)
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range []struct {
		backend, id, kind string
		n                 int
	}{
		{"other", "ID", "pr", 7}, {"memory", "id", "pr", 7}, {"memory", "ID", "issue", 7}, {"memory", "ID", "pr", 8},
	} {
		other := o
		other.Forge, other.ForgeRepoID = change.backend, change.id
		s, err := other.sessionTarget(change.kind, "change-7", change.n)
		if err != nil || s.hash == pr.hash {
			t.Fatalf("session collision %+v: %v", change, err)
		}
		if change.kind == "pr" {
			g, err := other.reviewGate("change-7", change.n)
			if err != nil || g.dir == gate.dir || g.url != "change-7" {
				t.Fatalf("review identity %+v: %v", change, err)
			}
		}
	}
}

func TestForgeSavedRepositoryDryRun(t *testing.T) {
	// Submission resolves an implicit repository before a background PR dry-run.
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(`#!/bin/sh
case "$1 $2" in
 "repo view") echo '{"id":"R","url":"https://github.com/o/r","defaultBranchRef":{"name":"main"}}' ;;
 "pr view") echo '{"number":7,"state":"MERGED"}' ;;
 *) exit 1 ;;
esac
`), 0700); err != nil {
		t.Fatal(err)
	}
	o := prLoopOptions{Repo: "github.com/o/r", ForgeRepoID: "R", DryRun: true, StablePolls: 1}
	if err := executeLoop(t.Context(), io.Discard, o, []int{7}, false, ""); err != nil {
		t.Fatal(err)
	}
	o.ForgeRepoID = "different"
	if err := executeLoop(t.Context(), io.Discard, o, []int{7}, false, ""); err == nil || !strings.Contains(err.Error(), "identity changed") {
		t.Fatalf("changed repository: %v", err)
	}
}
