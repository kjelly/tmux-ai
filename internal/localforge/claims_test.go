package localforge

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

var (
	issueTask = Task{"issue", 1}
	prTask    = Task{"pr", 1}
	first     = Reservation{"round-1", "%1", "receipt-1", "slot-1"}
	next      = Reservation{"round-2", "%2", "receipt-2", "slot-2"}
	createPR  = Request{Kind: "pr", Action: "create", Title: "fix", Head: "fix", Closes: []int{1}, Draft: true}
)

func claimRepo(t *testing.T, linked bool) (string, *Store) {
	t.Helper()
	bin := t.TempDir()
	marker := filepath.Join(bin, "gh-called")
	t.Setenv("GH_MARKER", marker)
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\ntouch \"$GH_MARKER\"\nexit 99\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Cleanup(func() {
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Error("unexpected gh call")
		}
	})
	dir := source(t)
	repo := mustInit(t, dir)
	runGit(t, repo.BareDir, "branch", "fix", "main")
	s := testStore(t, dir)
	for i := 0; i < 2; i++ {
		if _, err := s.Apply(t.Context(), Request{Kind: "issue", Action: "create", Title: "work"}, ""); err != nil {
			t.Fatal(err)
		}
	}
	if linked {
		if _, err := s.Apply(t.Context(), createPR, ""); err != nil {
			t.Fatal(err)
		}
	}
	return dir, s
}

type fakeDispatcher struct {
	sends, checks int
	send          func(Claim, Record) error
	check         func(Claim, Record) (bool, error)
}

func (f *fakeDispatcher) Send(_ context.Context, c Claim, r Record) error {
	f.sends++
	if f.send != nil {
		return f.send(c, r)
	}
	return nil
}
func (f *fakeDispatcher) Confirm(_ context.Context, c Claim, r Record) (bool, error) {
	f.checks++
	if f.check != nil {
		return f.check(c, r)
	}
	return false, nil
}

func phase(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func expire(t *testing.T, s *Store) {
	t.Helper()
	if _, err := s.db.Exec("UPDATE task_claims SET expires=0"); err != nil {
		t.Fatal(err)
	}
}

// The helper exits without Finish, leaving a durable pending dispatch.
func TestClaimProcess(t *testing.T) {
	dir := os.Getenv("TMUX_AI_TEST_CLAIM_DIR")
	if dir == "" {
		return
	}
	ctx := phase(t)
	s := testStore(t, dir)
	id := os.Getenv("TMUX_AI_TEST_CLAIM_ENTRY")
	if err := os.WriteFile(filepath.Join(dir, id+".ready"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "start")); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	d := &fakeDispatcher{send: func(c Claim, r Record) error {
		file, err := os.OpenFile(filepath.Join(dir, "enter"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		defer file.Close()
		if _, err = fmt.Fprintln(file, r.Kind); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, c.Receipt), []byte(c.Operation), 0600); err != nil {
			return err
		}
		if r.Kind == "issue" {
			_, err = s.ApplyClaim(ctx, c, "create", createPR)
		}
		return err
	}}
	_, err := s.DispatchTask(ctx, Task{id[:len(id)-1], 1}, Reservation{"round-1", "pane" + id, "receipt" + id, "slot" + id}, time.Minute, d)
	if err != nil && !errors.Is(err, ErrClaimed) {
		t.Fatal(err)
	}
}

func TestClaimProcesses(t *testing.T) {
	for _, entry := range []string{"issue", "pr"} {
		t.Run(entry, func(t *testing.T) {
			dir, s := claimRepo(t, entry == "pr")
			ctx := phase(t)
			ids := []string{"issue1", entry + "2"}
			var cmds []*exec.Cmd
			var output [2]bytes.Buffer
			for i, id := range ids {
				cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestClaimProcess$")
				cmd.Env = append(os.Environ(), "TMUX_AI_TEST_CLAIM_DIR="+dir, "TMUX_AI_TEST_CLAIM_ENTRY="+id)
				cmd.Stdout = &output[i]
				cmd.Stderr = &output[i]
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				cmds = append(cmds, cmd)
			}
			for _, id := range ids {
				for {
					if _, err := os.Stat(filepath.Join(dir, id+".ready")); err == nil {
						break
					}
					select {
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					case <-time.After(time.Millisecond):
					}
				}
			}
			if err := os.WriteFile(filepath.Join(dir, "start"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			for i, cmd := range cmds {
				if err := cmd.Wait(); err != nil {
					t.Fatalf("%v %s", err, output[i].String())
				}
			}
			if b, err := os.ReadFile(filepath.Join(dir, "enter")); err != nil || string(b) != entry+"\n" {
				t.Fatalf("Enter: %q %v", b, err)
			}
			if prs, err := s.List(ctx, "pr", "all"); err != nil || len(prs) != 1 {
				t.Fatalf("PRs: %v %v", prs, err)
			}
			expire(t, s)
			restart := testStore(t, dir)
			d := &fakeDispatcher{check: func(c Claim, r Record) (bool, error) {
				receipt, err := os.ReadFile(filepath.Join(dir, c.Receipt))
				return c.Kind == entry && string(receipt) == c.Operation && r.Kind == "pr" && r.Number == 1, err
			}}
			c, err := restart.DispatchTask(ctx, prTask, next, time.Minute, d)
			if err != nil || d.sends != 0 || d.checks != 1 {
				t.Fatalf("restart %v %+v", err, d)
			}
			if err := restart.Finish(ctx, c); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestClaimRecovery(t *testing.T) {
	for _, entry := range []Task{issueTask, prTask} {
		t.Run(entry.Kind, func(t *testing.T) {
			dir, s := claimRepo(t, entry == prTask)
			ctx := phase(t)
			d := new(fakeDispatcher)
			old, err := s.DispatchTask(ctx, entry, first, time.Minute, d)
			if err != nil {
				t.Fatal(err)
			}
			q := Request{Kind: entry.Kind, Number: 1, Action: "comment", Body: "once"}
			if _, err := s.ApplyClaim(ctx, old, "reply", q); err != nil {
				t.Fatal(err)
			}
			if entry == issueTask {
				if _, err := s.ApplyClaim(ctx, old, "create", createPR); err != nil {
					t.Fatal(err)
				}
			}
			expire(t, s)
			if err := s.Renew(ctx, old, time.Minute); !errors.Is(err, ErrLeaseLost) {
				t.Fatal(err)
			}
			s.Close()
			s = testStore(t, dir)
			if _, err := s.DispatchTask(ctx, Task{"issue", 2}, first, time.Minute, d); !errors.Is(err, ErrClaimed) {
				t.Fatal(err)
			}
			if _, err := s.DispatchTask(ctx, entry, next, time.Minute, d); !errors.Is(err, ErrUnconfirmed) {
				t.Fatal(err)
			}
			expire(t, s)
			d.check = func(c Claim, r Record) (bool, error) {
				if c.Reservation != first || c.Task != entry || r.Kind != "pr" {
					t.Fatalf("lost state: %+v %+v", c, r)
				}
				if d.checks < 4 {
					return false, ErrTransient
				}
				return true, nil
			}
			c, err := s.DispatchTask(ctx, entry, next, time.Minute, d)
			if err != nil || d.checks != 4 || d.sends != 1 {
				t.Fatalf("%v %+v", err, d)
			}
			if err := s.Finish(ctx, old); !errors.Is(err, ErrLeaseLost) {
				t.Fatal(err)
			}
			if _, err := s.ApplyClaim(ctx, old, "stale", q); !errors.Is(err, ErrLeaseLost) {
				t.Fatal(err)
			}
			if r, err := s.ApplyClaim(ctx, c, "reply", q); err != nil || len(r.Comments) != 1 {
				t.Fatalf("%+v %v", r, err)
			}
			if entry == issueTask {
				if r, err := s.ApplyClaim(ctx, c, "retry", createPR); err != nil || r.Number != 1 {
					t.Fatalf("%+v %v", r, err)
				}
			}
			if err := s.Finish(ctx, c); err != nil {
				t.Fatal(err)
			}
			finished := c.Reservation
			if entry == issueTask {
				finished = next
				review, err := s.DispatchTask(ctx, entry, next, time.Minute, d)
				if err != nil || review.Task != prTask {
					t.Fatal(review, err)
				}
				if err := s.Finish(ctx, review); err != nil {
					t.Fatal(err)
				}
			}
			before := d.sends
			if _, err := s.DispatchTask(ctx, prTask, finished, time.Minute, d); !errors.Is(err, ErrCompleted) || d.sends != before {
				t.Fatal(err)
			}
		})
	}
}

func TestClaimPhaseBounds(t *testing.T) {
	for _, entry := range []Task{issueTask, prTask} {
		t.Run(entry.Kind, func(t *testing.T) {
			_, s := claimRepo(t, entry == prTask)
			ctx := phase(t)
			d := new(fakeDispatcher)
			lock, err := s.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Rollback()
			dispatch := func(ctx context.Context) error {
				_, err := s.DispatchTask(ctx, entry, first, time.Minute, d)
				return err
			}
			short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
			defer cancel()
			start := time.Now()
			if err := dispatch(short); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > time.Second || d.sends != 0 {
				t.Fatal(err)
			}
			canceled, stop := context.WithCancel(ctx)
			time.AfterFunc(30*time.Millisecond, stop)
			if err := dispatch(canceled); !errors.Is(err, context.Canceled) || d.sends != 0 {
				t.Fatal(err)
			}
			time.AfterFunc(40*time.Millisecond, func() { lock.Rollback() })
			d.send = func(Claim, Record) error { return ErrTransient }
			if err := dispatch(ctx); !errors.Is(err, ErrTransient) || d.sends != 1 {
				t.Fatal(err)
			}
			expire(t, s)
			d.check = func(Claim, Record) (bool, error) { return false, ErrTransient }
			// A deadline bounds polling, not the number of SQLite reads a
			// loaded runner can complete. Check retry progress separately.
			short, timeout := context.WithTimeout(ctx, 500*time.Millisecond)
			defer timeout()
			if err := dispatch(short); !errors.Is(err, context.DeadlineExceeded) || d.sends != 1 {
				t.Fatal(err, d.checks)
			}
			expire(t, s)
			canceled, stop = context.WithCancel(ctx)
			before := d.checks
			d.check = func(Claim, Record) (bool, error) {
				if d.checks == before+2 {
					stop()
				}
				return false, ErrTransient
			}
			if err := dispatch(canceled); !errors.Is(err, context.Canceled) || d.checks != before+2 || d.sends != 1 {
				t.Fatal(err)
			}
			expire(t, s)
			d.check = func(Claim, Record) (bool, error) { return true, nil }
			if err := dispatch(ctx); err != nil || d.sends != 1 {
				t.Fatal(err, d.sends)
			}
		})
	}
}

func TestClaimRechecksLinksOnRetry(t *testing.T) {
	_, s := claimRepo(t, false)
	ctx := phase(t)
	d := new(fakeDispatcher)
	if _, err := s.DispatchTask(t.Context(), issueTask, first, time.Minute, d); !errors.Is(err, ErrInput) {
		t.Fatal(err)
	}
	if _, err := s.DispatchTask(ctx, issueTask, first, time.Minute, d); err != nil {
		t.Fatal(err)
	}
	expire(t, s)
	d.check = func(c Claim, r Record) (bool, error) {
		if d.checks == 1 {
			if r.Kind != "issue" {
				t.Fatal(r.Kind)
			}
			if _, err := s.Apply(ctx, createPR, ""); err != nil {
				t.Fatal(err)
			}
			return false, ErrTransient
		}
		return c.Reservation == first && r.Kind == "pr", nil
	}
	c, err := s.DispatchTask(ctx, issueTask, next, time.Minute, d)
	if err != nil || d.sends != 1 || d.checks != 2 {
		t.Fatal(err, d)
	}
	if err := s.Finish(ctx, c); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Apply(ctx, createPR, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DispatchTask(ctx, issueTask, next, time.Minute, d); !errors.Is(err, ErrAmbiguous) || d.sends != 1 {
		t.Fatal(err)
	}
}

// A concurrent CLI reader permits BEGIN IMMEDIATE but can block COMMIT.
// The lease advances only after the reader releases its shared lock.
func TestClaimCommitBusy(t *testing.T) {
	dir, s := claimRepo(t, true)
	ctx := phase(t)
	d := new(fakeDispatcher)
	c, err := s.DispatchTask(ctx, prTask, first, time.Minute, d)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := OpenPreview(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	tx, err := reader.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = readRecord(ctx, tx, "pr", 1); err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(ctx, 75*time.Millisecond)
	defer cancel()
	if err = s.Renew(short, c, time.Minute); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("locked commit: %v", err)
	}
	time.AfterFunc(50*time.Millisecond, func() { tx.Rollback() })
	if err = s.Renew(ctx, c, time.Minute); err != nil {
		t.Fatal(err)
	}
	if err = s.Finish(ctx, c); err != nil || d.sends != 1 {
		t.Fatal(err, d.sends)
	}
}

func TestClaimCancellationBeforeCommit(t *testing.T) {
	_, s := claimRepo(t, true)
	ctx, cancel := context.WithCancel(phase(t))
	defer cancel()
	err := s.claimTx(ctx, func(tx *sql.Tx) error {
		cancel()
		// Synchronize with the automatic rollback to exercise the case where
		// database/sql returns ErrTxDone rather than the cancellation cause.
		_ = tx.Rollback()
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("lost cancellation: %v", err)
	}
}
