package localforge

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
	"testing"
)

func reviewed(rev Revision) MergeGate {
	return func(got Revision) ([]CheckSpec, error) {
		if got != rev {
			return nil, ErrRevisionChanged
		}
		return nil, nil
	}
}

func mergeFixture(t *testing.T) (string, *Store, Revision) {
	t.Helper()
	dir := source(t)
	r := mustInit(t, dir)
	head := commitRevision(t, dir, "feature")
	if err := r.Publish(t.Context(), dir, "feature", "", head); err != nil {
		t.Fatal(err)
	}
	s := testStore(t, dir)
	for _, q := range []Request{{Kind: "issue", Title: "close"}, {Kind: "issue", Title: "keep"}, {Kind: "pr", Head: "feature", Title: "test", Body: "closes #2", Closes: []int{1}, References: []int{2}}} {
		q.Action = "create"
		if _, err := s.Apply(t.Context(), q, ""); err != nil {
			t.Fatal(err)
		}
	}
	rev, err := s.CurrentRevision(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	return dir, s, rev
}

func assertMergeState(t *testing.T, s *Store, target string) {
	t.Helper()
	for _, q := range []Request{{Kind: "pr", Number: 1}, {Kind: "issue", Number: 1}, {Kind: "issue", Number: 2}} {
		q.Action = "view"
		r, err := s.Apply(t.Context(), q, "")
		if err != nil {
			t.Fatal(err)
		}
		want := "open"
		if q.Kind == "pr" {
			want = "ready"
			if target != "" {
				want = "merged"
			}
			if r.MergeOID != target {
				t.Fatal(r)
			}
		} else if q.Number == 1 && target != "" {
			want = "closed"
		}
		if r.State != want {
			t.Fatalf("want %s got %+v", want, r)
		}
	}
}

func TestMergeRestart(t *testing.T) {
	if stage := os.Getenv("TMUX_AI_TEST_MERGE_STOP"); stage != "" {
		s := testStore(t, os.Getenv("TMUX_AI_TEST_MERGE_DIR"))
		rev, err := s.CurrentRevision(t.Context(), 1)
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.merge(t.Context(), 1, reviewed(rev), func(at string) {
			if at == stage {
				os.Exit(73)
			}
		})
		t.Fatalf("did not stop: %v", err)
	}
	for _, stage := range []string{"intent", "git", "sqlite"} {
		t.Run(stage, func(t *testing.T) {
			dir, s, rev := mergeFixture(t)
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestMergeRestart$")
			cmd.Env = append(os.Environ(), "TMUX_AI_TEST_MERGE_DIR="+dir, "TMUX_AI_TEST_MERGE_STOP="+stage)
			out, err := cmd.CombinedOutput()
			if err == nil || cmd.ProcessState.ExitCode() != 73 {
				t.Fatalf("%v %s", err, out)
			}
			bare := s.Repo.BareDir
			var target, id string
			if err = s.db.QueryRow("SELECT id,json_extract(request,'$.Target') FROM record_operations").Scan(&id, &target); err != nil {
				t.Fatal(err)
			}
			t.Logf("head=%s base=%s target=%s", rev.Head, rev.Base, target)
			marker := runGit(t, bare, "for-each-ref", "--format=%(objectname)", "refs/tmux-ai/merges/1")
			base := runGit(t, bare, "rev-parse", "main")
			if stage == "intent" {
				if marker != "" || base != rev.Base {
					t.Fatal(marker, base)
				}
			} else if marker != target || base != target {
				t.Fatal(marker, base)
			}
			if stage == "sqlite" {
				assertMergeState(t, s, target)
			} else {
				assertMergeState(t, s, "")
			}
			for i := 0; i < 2; i++ {
				restarted := testStore(t, dir)
				result, err := restarted.Merge(t.Context(), 1, reviewed(rev))
				if err != nil || result.OperationID != id || result.Target != target {
					t.Fatal(result, err)
				}
				assertMergeState(t, restarted, target)
			}
			if runGit(t, bare, "rev-parse", "main") != target || runGit(t, bare, "rev-parse", "refs/tmux-ai/merges/1") != target || runGit(t, bare, "show", "-s", "--format=%P", target) != rev.Base+" "+rev.Head || runGit(t, dir, "rev-parse", "HEAD") != rev.Head {
				t.Fatal("unexpected merge graph")
			}
			runGit(t, bare, "update-ref", "-d", "refs/tmux-ai/merges/1")
			if _, err = s.Merge(t.Context(), 1, reviewed(rev)); !errors.Is(err, ErrConflict) {
				t.Fatal(err)
			}
		})
	}
}

func TestMergeMovedRef(t *testing.T) {
	for _, branch := range []string{"main", "feature"} {
		t.Run(branch, func(t *testing.T) {
			dir, s, rev := mergeFixture(t)
			next := commitRevision(t, dir, "next")
			bare := s.Repo.BareDir
			runGit(t, bare, "fetch", dir, next)
			calls := 0
			_, err := s.Merge(t.Context(), 1, func(got Revision) ([]CheckSpec, error) {
				calls++
				if calls == 2 {
					runGit(t, bare, "update-ref", "refs/heads/"+branch, next)
				}
				return reviewed(rev)(got)
			})
			if err == nil || calls != 2 || runGit(t, bare, "rev-parse", branch) != next || runGit(t, bare, "for-each-ref", "refs/tmux-ai/merges") != "" {
				t.Fatalf("unexpected transaction: %v", err)
			}
			if branch == "feature" && runGit(t, bare, "rev-parse", "main") != rev.Base {
				t.Fatal("base moved")
			}
			assertMergeState(t, s, "")
		})
	}
}

func TestMergeConflict(t *testing.T) {
	dir, s, rev := mergeFixture(t)
	runGit(t, dir, "checkout", "--detach", rev.Base)
	rev.Base = commitRevision(t, dir, "other")
	bare := s.Repo.BareDir
	runGit(t, bare, "fetch", dir, "HEAD:refs/heads/main")
	if _, err := s.Merge(t.Context(), 1, reviewed(rev)); err == nil {
		t.Fatal("merged conflict")
	}
	if runGit(t, bare, "rev-parse", "main") != rev.Base || runGit(t, bare, "rev-parse", "feature") != rev.Head {
		t.Fatal("refs changed")
	}
	assertMergeState(t, s, "")
}

func TestMergeCompetingPRs(t *testing.T) {
	dir, s, rev := mergeFixture(t)
	other := testStore(t, dir)
	second := commitRevision(t, dir, "second")
	if err := s.Repo.Publish(t.Context(), dir, "second", "", second); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Apply(t.Context(), Request{Action: "create", Kind: "pr", Title: "other", Head: "second"}, ""); err != nil {
		t.Fatal(err)
	}
	r2 := rev
	r2.PR, r2.Head = 2, second
	ready := make(chan struct{}, 2)
	start := make(chan struct{})
	done := make(chan error, 2)
	for store, r := range map[*Store]Revision{s: rev, other: r2} {
		go func() {
			_, err := store.merge(t.Context(), r.PR, reviewed(r), func(stage string) {
				if stage == "intent" {
					ready <- struct{}{}
					<-start
				}
			})
			done <- err
		}()
	}
	for range 2 {
		select {
		case <-ready:
		case err := <-done:
			close(start)
			t.Fatal(err)
		}
	}
	close(start)
	a, b := <-done, <-done
	if a == nil {
		a, b = b, a
	}
	if b != nil || !errors.Is(a, ErrRevisionChanged) {
		t.Fatal(a, b)
	}
	for _, r := range []Revision{rev, r2} {
		pr, err := s.Apply(t.Context(), Request{Action: "view", Kind: "pr", Number: r.PR}, "")
		if err != nil {
			t.Fatal(err)
		}
		marker := runGit(t, s.Repo.BareDir, "for-each-ref", "--format=%(objectname)", "refs/tmux-ai/merges/"+strconv.Itoa(r.PR))
		if marker != pr.MergeOID || marker != "" && marker != runGit(t, s.Repo.BareDir, "rev-parse", "main") {
			t.Fatal(pr)
		}
	}
}

func TestMergeSamePR(t *testing.T) {
	dir, s, rev := mergeFixture(t)
	other := testStore(t, dir)
	var result MergeResult
	m, err := s.merge(t.Context(), 1, reviewed(rev), func(stage string) {
		if stage == "intent" {
			var err error
			result, err = other.Merge(t.Context(), 1, reviewed(rev))
			if err != nil {
				t.Fatal(err)
			}
		}
	})
	if err != nil || m != result || m.Target == "" {
		t.Fatal(m, result, err)
	}
	assertMergeState(t, s, m.Target)
	var count int
	if err = s.db.QueryRow("SELECT count(*) FROM record_operations").Scan(&count); err != nil || count != 1 {
		t.Fatal(count, err)
	}
}
