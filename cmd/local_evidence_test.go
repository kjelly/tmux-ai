package cmd

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/llmore/tmux-ai/internal/localforge"
)

func evidenceFixture(t *testing.T) (*localforge.Store, localforge.Revision, string, string) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	ctx := t.Context()
	dir := initPRCheckoutRepository(t, filepath.Join(t.TempDir(), "source"))
	repo, err := localforge.Init(ctx, dir, "main")
	if err != nil {
		t.Fatal(err)
	}
	s, err := localforge.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	marker := filepath.Join(t.TempDir(), "unexpected")
	payload := "touch " + marker
	if err := os.WriteFile(filepath.Join(dir, "checks.sh"), []byte(payload), 0700); err != nil {
		t.Fatal(err)
	}
	checkoutGit(t, dir, "add", "checks.sh")
	checkoutGit(t, dir, "-c", "user.name=Test", "-c", "user.email=t@example.org", "commit", "-qm", "head")
	if err := repo.Publish(ctx, dir, "feature", "", checkoutGit(t, dir, "rev-parse", "HEAD")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Apply(ctx, localforge.Request{Kind: "issue", Action: "create", Title: "issue", Body: payload}, ""); err != nil {
		t.Fatal(err)
	}
	pr, err := s.Apply(ctx, localforge.Request{Kind: "pr", Action: "create", Title: "pr", Head: "feature", Draft: true, Body: payload, Closes: []int{1}}, "")
	if err != nil {
		t.Fatal(err)
	}
	rev, err := s.CurrentRevision(ctx, pr.Number)
	if err != nil {
		t.Fatal(err)
	}
	return s, rev, dir, marker
}

func TestLocalChecks(t *testing.T) {
	ctx := t.Context()
	s, rev, source, marker := evidenceFixture(t)
	if err := runLocalChecks(ctx, s, rev, nil); err != nil {
		t.Fatal(err)
	}
	if ev, err := readLocalEvidence(ctx, s, rev, nil); err != nil || len(ev.Checks) != 0 {
		t.Fatalf("unset checks: %+v %v", ev, err)
	}
	switchFile := filepath.Join(t.TempDir(), "fixed")
	specs := []localforge.CheckSpec{
		{Name: "optional", Argv: []string{"/bin/sh", "-c", "touch artifact; exit 16"}, Timeout: time.Second},
		{Name: "required", Argv: []string{"/bin/sh", "-c", `git rev-parse HEAD; test ! -f artifact && test -f checks.sh && test -f "$1"`, "check", switchFile}, Timeout: 3 * time.Second, Required: true},
		{Name: "slow", Argv: []string{"/bin/sh", "-c", "sleep 20"}, Timeout: 100 * time.Millisecond, Required: true},
	}
	if err := runLocalChecks(ctx, s, rev, specs); err != nil {
		t.Fatal(err)
	}
	ev, err := readLocalEvidence(ctx, s, rev, specs)
	if err != nil || len(ev.Checks) != 3 {
		t.Fatalf("checks: %+v %v", ev, err)
	}
	optional, required, slow := ev.Checks[0], ev.Checks[1], ev.Checks[2]
	if optional.Blocks() || optional.ExitCode == nil || *optional.ExitCode != 16 || !required.Blocks() || !slow.TimedOut || !slow.Blocks() {
		t.Fatal(ev.Checks)
	}
	if out, err := os.ReadFile(required.Output); err != nil || !strings.HasPrefix(string(out), rev.Head+"\n") {
		t.Fatalf("log %s: %v", out, err)
	}
	for _, path := range []string{marker, filepath.Join(source, "artifact")} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unexpected write: %s", path)
		}
	}
	if err := os.WriteFile(switchFile, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := runLocalChecks(ctx, s, rev, specs[1:2]); err != nil {
		t.Fatal(err)
	}
	results, err := s.CheckResults(ctx, rev, specs)
	if err != nil || results[1].Blocks() || results[1].ID == required.ID || !results[2].Blocks() {
		t.Fatalf("rerun %+v: %v", results, err)
	}
	specs[1].Argv = []string{"/bin/false"}
	results, err = s.CheckResults(ctx, rev, specs)
	if err != nil || !results[1].Blocks() || results[1].ID != 0 {
		t.Fatalf("changed command reused evidence: %+v %v", results, err)
	}
	if err := runLocalChecks(ctx, s, rev, []localforge.CheckSpec{{Name: "bad", Argv: []string{"./checks.sh"}, Timeout: time.Second}}); !errors.Is(err, localforge.ErrInput) {
		t.Fatal(err)
	}
}

func TestLocalEvidenceRevision(t *testing.T) {
	for _, branch := range []string{"feature", "main"} {
		t.Run(branch, func(t *testing.T) {
			ctx := t.Context()
			s, rev, _, _ := evidenceFixture(t)
			o := prLoopOptions{Forge: "local", ForgeRepoID: s.Repo.ID}
			gate, err := o.reviewGate("", rev.PR)
			if err != nil {
				t.Fatal(err)
			}
			round := reviewRound{Head: rev.Head, Base: rev.Base, ReportedChecks: []string{"go test ./..."}, Outcome: reviewPassed, Reason: "passed", Next: "ready"}
			if err := gate.recordReviewRound(round, nil); err != nil {
				t.Fatal(err)
			}
			specs := []localforge.CheckSpec{{Name: "test", Argv: []string{"/bin/true"}, Required: true, Timeout: time.Second}}
			if err := runLocalChecks(ctx, s, rev, specs); err != nil {
				t.Fatal(err)
			}
			ev, err := readLocalEvidence(ctx, s, rev, specs)
			if err != nil || len(ev.Rounds) != 1 || ev.Checks[0].Blocks() {
				t.Fatalf("read evidence: %+v %v", ev, err)
			}
			got := ev.Rounds[0]
			if got.Next != "ready" || got.Outcome != reviewPassed || len(got.ReportedChecks) != 1 || got.ReportedChecks[0] != "go test ./..." {
				t.Fatal(got)
			}
			next := rev.Head
			if branch == "feature" {
				next = rev.Base
			}
			checkoutGit(t, s.Repo.BareDir, "update-ref", "refs/heads/"+branch, next)
			if _, err := readLocalEvidence(ctx, s, rev, specs); !errors.Is(err, localforge.ErrRevisionChanged) {
				t.Fatal(err)
			}
			live, err := s.CurrentRevision(ctx, rev.PR)
			if err != nil {
				t.Fatal(err)
			}
			ev, err = readLocalEvidence(ctx, s, live, specs)
			if err != nil || len(ev.Rounds) != 0 || !ev.Checks[0].Blocks() {
				t.Fatalf("reused stale evidence: %+v %v", ev, err)
			}
		})
	}
}
