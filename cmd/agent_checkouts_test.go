package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/llmore/tmux-ai/internal/agentsession"
	"github.com/llmore/tmux-ai/internal/tmux"
)

// checkoutsEnv points the cache and state directories at temp directories
// and returns the managed checkout root.
func checkoutsEnv(t *testing.T) string {
	t.Helper()
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := filepath.Join(cache, "tmux-ai")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	return root
}

func fakeClone(t *testing.T, root, name string) string {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func saveLaunch(t *testing.T, dir string, status agentsession.Status, pid int) *agentsession.Record {
	t.Helper()
	rec, err := agentsession.Create("claude", dir, "task")
	if err != nil {
		t.Fatal(err)
	}
	rec.OwnedCheckout, rec.Status, rec.RunnerPID = true, status, pid
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	return rec
}

// markOwned writes the marker tmux-ai leaves inside a clone it created.
func markOwned(t *testing.T, dir string) {
	t.Helper()
	if err := writeCheckoutMarker(dir); err != nil {
		t.Fatal(err)
	}
}

func TestCheckoutsListReasons(t *testing.T) {
	root := checkoutsEnv(t)
	failed := fakeClone(t, root, "pr-loop-1")
	interrupted := fakeClone(t, root, "issue-loop-2")
	withPane := fakeClone(t, root, "pr-loop-3")
	orphan := fakeClone(t, root, "pr-loop-4")
	fakeClone(t, root, "unrelated-dir")
	for _, d := range []string{failed, interrupted, withPane, orphan} {
		markOwned(t, d)
	}
	f := saveLaunch(t, failed, agentsession.StatusFailed, os.Getpid())
	i := saveLaunch(t, interrupted, agentsession.StatusRunning, deadPID(t))
	ex := tmux.NewFakeExecutor()
	ex.ExecResult["list-panes -a -F "+checkoutPanesFormat] = "%7\t" + withPane + "/sub\n"
	var out bytes.Buffer
	if err := listManagedCheckoutsTo(context.Background(), ex, &out); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{
		failed, interrupted, withPane, orphan, "24 B",
		"session archive failed for launch " + f.ID,
		"launch " + i.ID + " was interrupted",
		"pane %7 is working in it", "yes: %7",
		"unknown: no launch record and no pane inside it", "Runner using it:",
		"never deletes a checkout", "It cannot see a running loop",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("list lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "unrelated-dir") {
		t.Errorf("list shows a directory tmux-ai did not create:\n%s", got)
	}
}

func TestCheckoutsListEmpty(t *testing.T) {
	checkoutsEnv(t)
	var out bytes.Buffer
	if err := listManagedCheckoutsTo(context.Background(), tmux.NewFakeExecutor(), &out); err != nil || !strings.Contains(out.String(), "No managed checkouts.") {
		t.Fatalf("%v: %s", err, out.String())
	}
}

func TestCheckoutsListShowsUnknown(t *testing.T) {
	root := checkoutsEnv(t)
	dir := fakeClone(t, root, "pr-loop-1")
	markOwned(t, dir)
	rec := saveLaunch(t, dir, agentsession.StatusFailed, os.Getpid())
	if err := os.WriteFile(filepath.Join(filepath.Dir(rec.BindingPath()), "record.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	ex := tmux.NewFakeExecutor()
	ex.ExecError = os.ErrPermission
	var out bytes.Buffer
	if err := listManagedCheckoutsTo(context.Background(), ex, &out); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{dir, "unknown (cannot list tmux panes", "Launches:           unknown (", "cannot check for panes using it"} {
		if !strings.Contains(got, want) {
			t.Errorf("list lacks %q:\n%s", want, got)
		}
	}
}

// The command only reads: nothing under the cache or the state directory,
// and no launch record, changes.
func TestCheckoutsListChangesNothing(t *testing.T) {
	root := checkoutsEnv(t)
	dir := fakeClone(t, root, "pr-loop-1")
	saveLaunch(t, dir, agentsession.StatusFailed, deadPID(t))
	snapshot := func() string {
		var b strings.Builder
		for _, base := range []string{os.Getenv("XDG_CACHE_HOME"), os.Getenv("XDG_STATE_HOME")} {
			_ = filepath.WalkDir(base, func(path string, d os.DirEntry, err error) error {
				if err != nil {
					return nil
				}
				info, _ := d.Info()
				b.WriteString(path)
				if info != nil && !d.IsDir() {
					data, _ := os.ReadFile(path)
					b.WriteString(info.ModTime().String() + string(data))
				}
				b.WriteString("\n")
				return nil
			})
		}
		return b.String()
	}
	before := snapshot()
	ex := tmux.NewFakeExecutor()
	ex.ExecResult["list-panes -a -F "+checkoutPanesFormat] = ""
	if err := listManagedCheckoutsTo(context.Background(), ex, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if after := snapshot(); after != before {
		t.Fatalf("listing changed files:\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

func TestCheckoutsCommandHasNoRemoveFlag(t *testing.T) {
	if newCheckoutsCommand().Flags().Lookup("remove") != nil {
		t.Fatal("checkouts must not offer deletion")
	}
}

// A matching name is not proof. A foreign directory, and a directory that
// replaced a removed clone at the same path, are listed as unknown, with no
// claim that a runner kept them.
func TestCheckoutsListLabelsUnconfirmedDirectoriesUnknown(t *testing.T) {
	root := checkoutsEnv(t)
	reused := fakeClone(t, root, "pr-loop-1")
	markOwned(t, reused)
	saveLaunch(t, reused, agentsession.StatusFailed, deadPID(t))
	if err := os.RemoveAll(reused); err != nil { // normal cleanup; the record stays
		t.Fatal(err)
	}
	fakeClone(t, root, "pr-loop-1") // a foreign repository now at that path
	notGit := filepath.Join(root, "issue-loop-5")
	if err := os.Mkdir(notGit, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(notGit, "notes.txt"), []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	ex := tmux.NewFakeExecutor()
	ex.ExecResult["list-panes -a -F "+checkoutPanesFormat] = ""
	var out bytes.Buffer
	if err := listManagedCheckoutsTo(context.Background(), ex, &out); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{reused, notGit, "unknown (no tmux-ai marker inside)", "do not remove it unless you recognize it"} {
		if !strings.Contains(got, want) {
			t.Errorf("list lacks %q:\n%s", want, got)
		}
	}
	for _, bad := range []string{"yes (tmux-ai marker inside)", "kept by a runner", "no known user now", "Kept because", "session archive failed"} {
		if strings.Contains(got, bad) {
			t.Errorf("list claims %q for an unconfirmed directory:\n%s", bad, got)
		}
	}
}
