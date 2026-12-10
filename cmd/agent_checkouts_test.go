package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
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

// markOwned writes the owner marker a runner leaves, for a finished runner.
func markOwned(t *testing.T, dir string, pid int) {
	t.Helper()
	if err := writeOwnerMarker(dir, pid); err != nil {
		t.Fatal(err)
	}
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
	foreign := fakeClone(t, root, "pr-loop-5") // matching name, no owner marker
	for _, d := range []string{failed, interrupted, withPane, orphan} {
		markOwned(t, d, deadPID(t))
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
		failed, interrupted, withPane, orphan, "5 B",
		"session archive failed for launch " + f.ID,
		"launch " + i.ID + " was interrupted",
		"pane %7 is working in it", "yes: %7",
		"no launch record; kept by a runner",
		"agent-sessions checkouts --remove PATH",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("list lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, foreign) {
		t.Errorf("list shows a directory without an owner marker:\n%s", got)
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

func TestCheckoutsRemoveRefusesPane(t *testing.T) {
	root := checkoutsEnv(t)
	dir := fakeClone(t, root, "pr-loop-1")
	markOwned(t, dir, deadPID(t))
	ex := tmux.NewFakeExecutor()
	ex.ExecResult["list-panes -a -F "+checkoutPanesFormat] = "%7\t" + dir + "\n"
	err := removeManagedCheckout(context.Background(), ex, &bytes.Buffer{}, dir)
	if err == nil || !strings.Contains(err.Error(), "pane %7 is working in it") {
		t.Fatalf("err = %v", err)
	}
	if _, statErr := os.Stat(dir); statErr != nil {
		t.Fatalf("checkout removed: %v", statErr)
	}
}

func TestCheckoutsRemoveRefusesWhenPanesUnknown(t *testing.T) {
	root := checkoutsEnv(t)
	dir := fakeClone(t, root, "pr-loop-1")
	markOwned(t, dir, deadPID(t))
	ex := tmux.NewFakeExecutor()
	ex.ExecError = os.ErrPermission
	if err := removeManagedCheckout(context.Background(), ex, &bytes.Buffer{}, dir); err == nil {
		t.Fatal("removed without knowing the panes")
	}
	if _, statErr := os.Stat(dir); statErr != nil {
		t.Fatal(statErr)
	}
}

func TestCheckoutsRemoveRefusesForeignDirectories(t *testing.T) {
	root := checkoutsEnv(t)
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Join(outside, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	other := fakeClone(t, root, "my-project")
	nested := fakeClone(t, filepath.Join(root, "pr-loop-1"), "pr-loop-2")
	link := filepath.Join(root, "pr-loop-9")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	notGit := filepath.Join(root, "issue-loop-5")
	if err := os.Mkdir(notGit, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{
		"outside the cache": outside, "other name": other, "nested": nested,
		"symlink": link, "not a clone": notGit, "the cache root": root, "relative": "pr-loop-1",
	} {
		ex := tmux.NewFakeExecutor()
		if err := removeManagedCheckout(context.Background(), ex, &bytes.Buffer{}, path); err == nil || !strings.Contains(err.Error(), "refusing to remove") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	for _, p := range []string{outside, other, nested, notGit} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s was removed: %v", p, err)
		}
	}
}

func TestCheckoutsRemoveRefusesLiveRunner(t *testing.T) {
	root := checkoutsEnv(t)
	dir := fakeClone(t, root, "pr-loop-1")
	markOwned(t, dir, deadPID(t))
	rec := saveLaunch(t, dir, agentsession.StatusRunning, os.Getpid())
	err := removeManagedCheckout(context.Background(), tmux.NewFakeExecutor(), &bytes.Buffer{}, dir)
	if err == nil || !strings.Contains(err.Error(), "launch "+rec.ID+" is still running") {
		t.Fatalf("err = %v", err)
	}
}

func TestCheckoutsRemoveDeletesManagedClone(t *testing.T) {
	root := checkoutsEnv(t)
	dir := fakeClone(t, root, "issue-loop-8")
	other := fakeClone(t, root, "pr-loop-9")
	saveLaunch(t, dir, agentsession.StatusFailed, deadPID(t))
	markOwned(t, dir, deadPID(t))
	ex := tmux.NewFakeExecutor()
	ex.ExecResult["list-panes -a -F "+checkoutPanesFormat] = "%1\t/tmp/elsewhere\n"
	var out bytes.Buffer
	if err := removeManagedCheckout(context.Background(), ex, &out, dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("checkout still there: %v", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatalf("another checkout was removed: %v", err)
	}
	if !strings.Contains(out.String(), "Removed managed checkout "+dir) {
		t.Fatalf("output: %s", out.String())
	}
}

func TestCheckoutsRemoveRefusesForeignRepositoryWithManagedName(t *testing.T) {
	root := checkoutsEnv(t)
	dir := fakeClone(t, root, "pr-loop-1") // looks right but tmux-ai never created it
	err := removeManagedCheckout(context.Background(), tmux.NewFakeExecutor(), &bytes.Buffer{}, dir)
	if err == nil || !strings.Contains(err.Error(), "no owner marker") {
		t.Fatalf("err = %v", err)
	}
	if _, statErr := os.Stat(dir); statErr != nil {
		t.Fatal(statErr)
	}
}

func TestCheckoutsRemoveRefusesUnreadableLaunchRecord(t *testing.T) {
	root := checkoutsEnv(t)
	dir := fakeClone(t, root, "pr-loop-1")
	markOwned(t, dir, deadPID(t))
	rec := saveLaunch(t, dir, agentsession.StatusFailed, deadPID(t))
	if err := os.WriteFile(filepath.Join(filepath.Dir(rec.BindingPath()), "record.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := removeManagedCheckout(context.Background(), tmux.NewFakeExecutor(), &bytes.Buffer{}, dir)
	if err == nil || !strings.Contains(err.Error(), "refusing to remove") {
		t.Fatalf("err = %v", err)
	}
	if _, statErr := os.Stat(dir); statErr != nil {
		t.Fatal(statErr)
	}
}

func TestCheckoutsRemoveRefusesRunnerWithoutLaunchRecord(t *testing.T) {
	root := checkoutsEnv(t)
	dir := fakeClone(t, root, "pr-loop-1")
	markOwned(t, dir, os.Getpid()) // runner alive, no launch saved yet
	err := removeManagedCheckout(context.Background(), tmux.NewFakeExecutor(), &bytes.Buffer{}, dir)
	if err == nil || !strings.Contains(err.Error(), "may still be running") {
		t.Fatalf("err = %v", err)
	}
	if _, statErr := os.Stat(dir); statErr != nil {
		t.Fatal(statErr)
	}
}

// After a runner removes its clone and marker, a foreign repository may be
// created at the same path; the leftover launch record must not vouch for it.
func TestCheckoutsRemoveRefusesReusedPath(t *testing.T) {
	root := checkoutsEnv(t)
	dir := fakeClone(t, root, "pr-loop-1")
	markOwned(t, dir, deadPID(t))
	saveLaunch(t, dir, agentsession.StatusArchived, deadPID(t))
	// Normal cleanup: clone and marker go, the record stays.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(ownerMarkerPath(dir))
	fakeClone(t, root, "pr-loop-1")
	assertRefused := func(when string) {
		t.Helper()
		err := removeManagedCheckout(context.Background(), tmux.NewFakeExecutor(), &bytes.Buffer{}, dir)
		if err == nil || !strings.Contains(err.Error(), "no owner marker") {
			t.Fatalf("%s: err = %v", when, err)
		}
		if _, statErr := os.Stat(dir); statErr != nil {
			t.Fatalf("%s: foreign directory removed: %v", when, statErr)
		}
	}
	assertRefused("record only")
	// A stale marker left for the old directory does not match the new one.
	if err := os.WriteFile(ownerMarkerPath(dir), []byte(strconv.Itoa(deadPID(t))+" 1:1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	assertRefused("stale marker")
	var out bytes.Buffer
	if err := listManagedCheckoutsTo(context.Background(), tmux.NewFakeExecutor(), &out); err != nil || !strings.Contains(out.String(), "No managed checkouts.") {
		t.Fatalf("list shows the foreign directory: %v: %s", err, out.String())
	}
}
