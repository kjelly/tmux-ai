package localforge

import (
	"errors"
	"testing"
	"time"
)

func TestCheckAttempts(t *testing.T) {
	ctx := t.Context()
	dir := source(t)
	repo := mustInit(t, dir)
	runGit(t, repo.BareDir, "branch", "feature", "main")
	s := testStore(t, dir)
	pr, err := s.Apply(ctx, Request{Kind: "pr", Action: "create", Title: "first", Head: "feature"}, "")
	if err != nil {
		t.Fatal(err)
	}
	rev, err := s.CurrentRevision(ctx, pr.Number)
	if err != nil {
		t.Fatal(err)
	}
	spec := CheckSpec{Name: "test", Argv: []string{"/bin/true"}, Required: true, Timeout: time.Second}
	start := func() int64 {
		t.Helper()
		id, err := s.BeginCheck(ctx, rev, spec, "log")
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	verify := func(id int64, blocked bool) {
		t.Helper()
		results, err := s.CheckResults(ctx, rev, []CheckSpec{spec})
		if err != nil || len(results) != 1 || results[0].ID != id || results[0].Blocks() != blocked {
			t.Fatalf("%+v %v", results, err)
		}
	}
	first := start()
	if err := s.FinishCheck(ctx, first, 0, false); err != nil {
		t.Fatal(err)
	}
	verify(first, false)
	older, latest := start(), start()
	verify(latest, true)
	if err := s.FinishCheck(ctx, latest, 17, false); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishCheck(ctx, older, 0, false); err != nil {
		t.Fatal(err)
	}
	verify(latest, true)
	if err := s.FinishCheck(ctx, latest, 0, false); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	s.Close()
	s = testStore(t, dir)
	verify(latest, true)
	foreign := rev
	foreign.RepoID = "other"
	if _, err := s.CheckResults(ctx, foreign, []CheckSpec{spec}); !errors.Is(err, ErrRevisionChanged) {
		t.Fatal(err)
	}
}
