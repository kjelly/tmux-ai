package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/llmore/tmux-ai/internal/localforge"
)

func TestLocalMergeCommand(t *testing.T) {
	s, rev, dir, marker := evidenceFixture(t)
	t.Chdir(dir)
	ctx := t.Context()
	merge := func(want string) string {
		t.Helper()
		var buf bytes.Buffer
		c := recordCommand("pr")
		c.SetArgs([]string{"merge", "1", "--forge", "local", "--json"})
		c.SetOut(&buf)
		c.SetErr(&buf)
		err := c.ExecuteContext(context.Background())
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Fatalf("want %q got %v: %s", want, err, buf.String())
		}
		return buf.String()
	}
	merge("invalid_transition")
	if _, err := s.Apply(ctx, localforge.Request{Kind: "pr", Action: "ready", Number: 1}, ""); err != nil {
		t.Fatal(err)
	}
	merge("passing review")
	o := prLoopOptions{Forge: "local", ForgeRepoID: s.Repo.ID}
	gate, err := o.reviewGate("", 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, base := range []string{rev.Head, rev.Base} {
		if err = gate.recordReviewRound(reviewRound{Head: rev.Head, Base: base, Outcome: reviewPassed, Reason: "passed", Next: "ready", ReportedChecks: []string{"unit"}}, nil); err != nil {
			t.Fatal(err)
		}
		if base != rev.Base {
			merge("passing review")
		}
	}
	specs := []localforge.CheckSpec{{Name: "unit", Argv: []string{"/bin/true"}, Required: true, Timeout: time.Second}}
	data, _ := json.Marshal(specs)
	path := filepath.Join(filepath.Dir(s.Repo.BareDir), "checks.json")
	if err = os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	merge("required check")
	id, err := s.BeginCheck(ctx, rev, specs[0], "failed.log")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.FinishCheck(ctx, id, 1, false); err != nil {
		t.Fatal(err)
	}
	merge("failed.log")
	if err = runLocalChecks(ctx, s, rev, specs); err != nil {
		t.Fatal(err)
	}
	out := merge("")
	if !json.Valid([]byte(out)) || out != merge("") {
		t.Fatal(out)
	}
	if _, err = os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("executed untrusted content")
	}
}
