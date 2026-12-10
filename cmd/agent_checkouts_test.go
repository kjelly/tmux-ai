package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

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

// markOwned writes the marker tmux-ai leaves inside a clone it created.
func markOwned(t *testing.T, dir string) {
	t.Helper()
	if err := writeCheckoutMarker(dir); err != nil {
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
	markOwned(t, dir)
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
	markOwned(t, dir)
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

func TestCheckoutsRemoveDeletesManagedClone(t *testing.T) {
	root := checkoutsEnv(t)
	dir := fakeClone(t, root, "issue-loop-8")
	other := fakeClone(t, root, "pr-loop-9")
	saveLaunch(t, dir, agentsession.StatusFailed, deadPID(t))
	markOwned(t, dir)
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
	dir := fakeClone(t, root, "pr-loop-1") // looks right but has no tmux-ai marker
	err := removeManagedCheckout(context.Background(), tmux.NewFakeExecutor(), &bytes.Buffer{}, dir)
	if err == nil || !strings.Contains(err.Error(), "no tmux-ai marker") {
		t.Fatalf("err = %v", err)
	}
	if _, statErr := os.Stat(dir); statErr != nil {
		t.Fatal(statErr)
	}
}

// Old launch records and a reused path prove nothing: only a marker inside
// the directory that exists now does.
func TestCheckoutsRemoveRefusesReusedPath(t *testing.T) {
	root := checkoutsEnv(t)
	dir := fakeClone(t, root, "pr-loop-1")
	markOwned(t, dir)
	saveLaunch(t, dir, agentsession.StatusArchived, os.Getpid())
	if err := os.RemoveAll(dir); err != nil { // normal cleanup; the record stays
		t.Fatal(err)
	}
	fakeClone(t, root, "pr-loop-1") // a foreign repository at the same path
	err := removeManagedCheckout(context.Background(), tmux.NewFakeExecutor(), &bytes.Buffer{}, dir)
	if err == nil || !strings.Contains(err.Error(), "no tmux-ai marker") {
		t.Fatalf("err = %v", err)
	}
	if _, statErr := os.Stat(dir); statErr != nil {
		t.Fatalf("foreign directory removed: %v", statErr)
	}
	var out bytes.Buffer
	if err := listManagedCheckoutsTo(context.Background(), tmux.NewFakeExecutor(), &out); err != nil || !strings.Contains(out.String(), "No managed checkouts.") {
		t.Fatalf("list shows the foreign directory: %v: %s", err, out.String())
	}
}

// holdSharedLoopLock plays a running pr-loop or issue-loop: its own open
// file description holds the shared lock until the test releases it.
func holdSharedLoopLock(t *testing.T) (release func()) {
	t.Helper()
	f, err := openLoopLock()
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	release = func() { once.Do(func() { f.Close() }) }
	t.Cleanup(release)
	return release
}

func TestCheckoutsRemoveRefusesWhileRunnerHoldsLock(t *testing.T) {
	root := checkoutsEnv(t)
	dir := fakeClone(t, root, "pr-loop-1")
	markOwned(t, dir)
	release := holdSharedLoopLock(t)
	ex := tmux.NewFakeExecutor()
	ex.ExecResult["list-panes -a -F "+checkoutPanesFormat] = ""
	err := removeManagedCheckout(context.Background(), ex, &bytes.Buffer{}, dir)
	if err == nil || !strings.Contains(err.Error(), "pr-loop or issue-loop is running") {
		t.Fatalf("err = %v", err)
	}
	if _, statErr := os.Stat(dir); statErr != nil {
		t.Fatal(statErr)
	}
	release() // the runner exits; the lock goes with it
	if err := removeManagedCheckout(context.Background(), ex, &bytes.Buffer{}, dir); err != nil {
		t.Fatalf("no runner, still refused: %v", err)
	}
}

// A runner that starts during --remove waits for the lock, so it never
// meets a clone that is being deleted.
func TestLoopRunnerWaitsForRemoval(t *testing.T) {
	checkoutsEnv(t)
	unlock, err := lockNoLoopRunners()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- acquireLoopRunnerLock(context.Background()) }()
	select {
	case err := <-done:
		t.Fatalf("runner started during removal: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	unlock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runner still waiting after removal ended")
	}
	if _, err := lockNoLoopRunners(); err == nil {
		t.Fatal("exclusive lock granted to --remove while the runner holds its lock")
	}
	for _, f := range loopLockHeld {
		f.Close()
	}
	loopLockHeld = nil
}

func TestLoopRunnerWaitStopsWithContext(t *testing.T) {
	checkoutsEnv(t)
	unlock, err := lockNoLoopRunners()
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := acquireLoopRunnerLock(ctx); err == nil {
		t.Fatal("acquired during removal")
	}
}
