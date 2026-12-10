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

func TestCheckoutsListReasons(t *testing.T) {
	root := checkoutsEnv(t)
	failed := fakeClone(t, root, "pr-loop-1")
	interrupted := fakeClone(t, root, "issue-loop-2")
	withPane := fakeClone(t, root, "pr-loop-3")
	orphan := fakeClone(t, root, "pr-loop-4")
	fakeClone(t, root, "unrelated-dir")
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
		failed, interrupted, withPane, orphan, "5 B",
		"session archive failed for launch " + f.ID,
		"launch " + i.ID + " was interrupted",
		"pane %7 is working in it", "yes: %7",
		"no launch record; kept by a runner",
		"never deletes a kept checkout",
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
	for _, want := range []string{dir, "Pane inside:  unknown (", "Launches:     unknown (", "cannot check for panes using it"} {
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
