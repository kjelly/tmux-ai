package localforge

import (
	"errors"
	"strings"
	"testing"
)

func testStore(t *testing.T, dir string) *Store {
	t.Helper()
	s, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestRecordTransactions(t *testing.T) {
	ctx := t.Context()
	dir := source(t)
	if _, err := Open(ctx, dir); !errors.Is(err, ErrMissing) {
		t.Fatal(err)
	}
	repo := mustInit(t, dir)
	for _, branch := range []string{"a", "b"} {
		runGit(t, repo.BareDir, "branch", branch, "main")
	}
	s := testStore(t, dir)
	apply := func(q Request, op string) Record {
		t.Helper()
		r, err := s.Apply(ctx, q, op)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	issue := Request{Kind: "issue", Action: "create", Title: "first"}
	apply(issue, "create")
	issue.Title = "second"
	apply(issue, "")
	if _, err := s.Apply(ctx, issue, "create"); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	pr := Request{Kind: "pr", Action: "create", Title: "review", Head: "a", Draft: true, Closes: []int{1}, References: []int{2}}
	for _, tc := range []struct {
		head string
		refs []int
		want error
	}{
		{"missing", nil, ErrRef}, {"a~0", nil, ErrRef}, {"main", nil, ErrRef}, {"a", []int{1}, ErrInput}, {"a", []int{2, 99}, ErrMissing},
	} {
		q := pr
		q.Head, q.References = tc.head, tc.refs
		if _, err := s.Apply(ctx, q, "pr1"); !errors.Is(err, tc.want) {
			t.Fatalf("expected %v got %v", tc.want, err)
		}
	}
	if rows, err := s.List(ctx, "pr", "all"); err != nil || len(rows) != 0 {
		t.Fatalf("partial insert: %v %v", rows, err)
	}
	if r := apply(pr, "pr1"); r.Number != 1 || r.State != "draft" || r.HeadOID != runGit(t, repo.BareDir, "rev-parse", "refs/heads/a") || len(r.Links) != 2 {
		t.Fatal(r)
	}
	if _, err := s.ResolvePR(ctx, 2); !errors.Is(err, ErrMissing) {
		t.Fatal(err)
	}
	if r, err := s.ResolvePR(ctx, 1); err != nil || r.Number != 1 {
		t.Fatalf("%v %v", r, err)
	}
	pr.Head = "b"
	pr.Draft = false
	apply(pr, "pr2")
	if _, err := s.ResolvePR(ctx, 1); !errors.Is(err, ErrAmbiguous) || !strings.Contains(err.Error(), "[1 2]") {
		t.Fatal(err)
	}
	apply(Request{Kind: "pr", Action: "close", Number: 2}, "")
	if r, err := s.ResolvePR(ctx, 1); err != nil || r.Number != 1 {
		t.Fatalf("%v %v", r, err)
	}
	for _, action := range []string{"ready", "draft", "close"} {
		q := Request{Kind: "pr", Action: action, Number: 1}
		apply(q, action)
		if _, err := s.Apply(ctx, q, ""); !errors.Is(err, ErrTransition) {
			t.Fatalf("%s %v", action, err)
		}
	}
	if r := apply(Request{Kind: "issue", Action: "view", Number: 1}, ""); r.State != "open" || len(r.Links) != 2 {
		t.Fatal(r)
	}
	if r := apply(Request{Kind: "pr", Action: "ready", Number: 1}, "ready"); r.State != "closed" {
		t.Fatal(r)
	}
	if _, err := s.Apply(ctx, Request{Kind: "pr", Action: "ready", Number: 1}, ""); !errors.Is(err, ErrTransition) {
		t.Fatal(err)
	}
	if rows, err := s.List(ctx, "pr", "open"); err != nil || len(rows) != 0 {
		t.Fatalf("%v %v", rows, err)
	}
	if rows, err := s.List(ctx, "pr", "closed"); err != nil || len(rows) != 2 {
		t.Fatalf("%v %v", rows, err)
	}
}

func TestRecordConcurrentRetry(t *testing.T) {
	dir := source(t)
	mustInit(t, dir)
	ctx := t.Context()
	stores := []*Store{testStore(t, dir), testStore(t, dir)}
	for i, q := range []Request{
		{Kind: "issue", Action: "create", Title: "same"},
		{Kind: "issue", Action: "comment", Number: 1, Body: "once"},
	} {
		results := make(chan error, 8)
		for j := range 8 {
			go func() { _, err := stores[j%2].Apply(ctx, q, []string{"create", "comment"}[i]); results <- err }()
		}
		for range 8 {
			if err := <-results; err != nil {
				t.Error(err)
			}
		}
	}
	for _, s := range stores {
		s.Close()
	}
	s := testStore(t, dir)
	rows, err := s.List(ctx, "issue", "all")
	if err != nil || len(rows) != 1 {
		t.Fatalf("%v %v", rows, err)
	}
	r, err := s.Apply(ctx, Request{Kind: "issue", Action: "view", Number: 1}, "")
	if err != nil || len(r.Comments) != 1 || r.Comments[0].Body != "once" {
		t.Fatalf("%v %v", r, err)
	}
}

func TestUpgradeInitializedForge(t *testing.T) {
	dir := source(t)
	repo := mustInit(t, dir)
	s := testStore(t, dir)
	if _, err := s.db.Exec("DROP TABLE task_claims; DROP TABLE local_checks; DROP TABLE review_index; DROP TABLE record_operations; DROP TABLE comments; DROP TABLE links; DROP TABLE records; PRAGMA user_version=1"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	upgraded := testStore(t, dir)
	if upgraded.Repo != repo {
		t.Fatal("upgrade changed identity")
	}
	if _, err := upgraded.List(t.Context(), "issue", "open"); err != nil {
		t.Fatal(err)
	}
}
