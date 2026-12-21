package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/llmore/tmux-ai/internal/tmux"
)

// The state directory must be private, which a test's own temp dir is not.
func admissionState(t *testing.T) string { return filepath.Join(t.TempDir(), "state") }

func admissionRepo(id string) issueLoopRepository {
	return issueLoopRepository{ID: id, host: "github.com", path: "owner/" + id}
}

func testAdmission(t *testing.T, state, repoID string, limit int) *loopAdmission {
	t.Helper()
	a, err := newLoopAdmission(state, admissionRepo(repoID), limit, "")
	if err != nil {
		t.Fatal(err)
	}
	a.probe = func(context.Context, admissionPane) (bool, error) { return true, nil }
	return a
}

func mustAdmit(t *testing.T, a *loopAdmission, claim string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := a.acquire(ctx, []string{claim}, nil); err != nil {
		t.Fatalf("acquire %s: %v", claim, err)
	}
}

func fastAdmissionPoll(t *testing.T) {
	t.Helper()
	previous := admissionPoll
	admissionPoll = 5 * time.Millisecond
	t.Cleanup(func() { admissionPoll = previous })
}

// Two writers hold the repository; a third waits, reports why, and enters
// once, only after one of them lets go.
func TestAdmissionThirdWriterWaitsForRelease(t *testing.T) {
	fastAdmissionPoll(t)
	state := admissionState(t)
	first, second, third := testAdmission(t, state, "r", 0), testAdmission(t, state, "r", 0), testAdmission(t, state, "r", 0)
	mustAdmit(t, first, "issue#1")
	mustAdmit(t, second, "issue#2")

	reasons := make(chan string, 8)
	done := make(chan error, 1)
	go func() {
		_, err := third.acquire(context.Background(), []string{"issue#3"}, func(reason string) { reasons <- reason })
		done <- err
	}()
	select {
	case reason := <-reasons:
		for _, want := range []string{"owner/r: 2 of 2 write slots in use", "1 waiting"} {
			if !strings.Contains(reason, want) {
				t.Fatalf("reason = %q, want %q", reason, want)
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatal("third writer did not report why it waits")
	}
	select {
	case err := <-done:
		t.Fatalf("third writer entered while two were active: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	// A human wait keeps the slot: nothing was released.
	first.release()
	first.release() // a stale release changes nothing
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if third.token == "" || second.token == "" {
		t.Fatal("holders lost their slots")
	}
	if got := len(mustScan(t, third).leases); got != 2 {
		t.Fatalf("active leases = %d, want 2", got)
	}
	second.release()
	third.release()
	if got := len(mustScan(t, third).leases); got != 0 {
		t.Fatalf("capacity leaked: %d leases remain", got)
	}
}

func mustScan(t *testing.T, a *loopAdmission) admissionScan {
	t.Helper()
	var scan admissionScan
	err := a.withGate(context.Background(), func() (err error) {
		scan, err = a.scan(context.Background())
		return
	})
	if err != nil {
		t.Fatal(err)
	}
	return scan
}

func TestAdmissionScopeAndLimits(t *testing.T) {
	fastAdmissionPoll(t)
	state := admissionState(t)
	tryOnce := func(a *loopAdmission, claim string) error {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
		defer cancel()
		_, err := a.acquire(ctx, []string{claim}, nil)
		return err
	}
	t.Run("clones and aliases of one repository share capacity, other repositories do not", func(t *testing.T) {
		a := testAdmission(t, state, "same", 1)
		alias := &loopAdmission{}
		*alias = *testAdmission(t, state, "same", 1)
		alias.repo = "owner/renamed"
		other := testAdmission(t, state, "other", 1)
		mustAdmit(t, a, "pr#1")
		defer a.release()
		if err := tryOnce(alias, "pr#2"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("alias err = %v, want to wait", err)
		}
		mustAdmit(t, other, "pr#2")
		other.release()
	})
	t.Run("the lowest limit among active and requested applies", func(t *testing.T) {
		state := admissionState(t)
		strict, loose := testAdmission(t, state, "r", 1), testAdmission(t, state, "r", 5)
		mustAdmit(t, strict, "pr#1")
		defer strict.release()
		if err := tryOnce(loose, "pr#2"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want to wait behind a limit of 1", err)
		}
		// An older job record has no limit and gets the default of two.
		old, err := newLoopAdmission(state, admissionRepo("fresh"), 0, "")
		if err != nil || old.limit != defaultMaxParallel {
			t.Fatalf("limit = %d, %v; want %d", old.limit, err, defaultMaxParallel)
		}
	})
	t.Run("a lease keeps its runner's request so a later runner is not held to a released limit", func(t *testing.T) {
		state := admissionState(t)
		a, b, c, d := testAdmission(t, state, "r", 2), testAdmission(t, state, "r", 3), testAdmission(t, state, "r", 3), testAdmission(t, state, "r", 3)
		mustAdmit(t, a, "pr#1")
		mustAdmit(t, b, "pr#2")
		defer b.release()
		a.release()
		mustAdmit(t, c, "pr#3")
		defer c.release()
		mustAdmit(t, d, "pr#4")
		defer d.release()
		for _, lease := range mustScan(t, d).leases {
			if lease.Limit != 3 {
				t.Fatalf("lease %v stores limit %d, want its runner's request of 3", lease.Claims, lease.Limit)
			}
		}
	})
	t.Run("the same item or PR cannot be claimed twice", func(t *testing.T) {
		state := admissionState(t)
		issue, direct, again := testAdmission(t, state, "r", 5), testAdmission(t, state, "r", 5), testAdmission(t, state, "r", 5)
		mustAdmit(t, issue, "issue#7")
		defer issue.release()
		if err := tryOnce(again, "issue#7"); !errors.Is(err, errAdmissionDuplicate) {
			t.Fatalf("duplicate issue err = %v", err)
		}
		mustAdmit(t, direct, "pr#40")
		defer direct.release()
		// The issue resolves to a PR another runner already works on.
		if err := issue.bindClaim(context.Background(), "pr#40"); !errors.Is(err, errAdmissionDuplicate) {
			t.Fatalf("bind err = %v", err)
		}
		if err := issue.bindClaim(context.Background(), "pr#41"); err != nil {
			t.Fatal(err)
		}
		if err := tryOnce(testAdmission(t, state, "r", 5), "pr#41"); !errors.Is(err, errAdmissionDuplicate) {
			t.Fatalf("direct PR after bind err = %v", err)
		}
		if got := len(mustScan(t, issue).leases); got != 2 {
			t.Fatalf("binding took another slot: %d leases", got)
		}
	})
}

func TestAdmissionWaiterCancelAndFailClosed(t *testing.T) {
	fastAdmissionPoll(t)
	state := admissionState(t)
	holder, waiter := testAdmission(t, state, "r", 1), testAdmission(t, state, "r", 1)
	mustAdmit(t, holder, "pr#1")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := waiter.acquire(ctx, []string{"pr#2"}, nil); done <- err }()
	time.Sleep(50 * time.Millisecond)
	if got := mustScan(t, holder).waiters; got != 1 {
		t.Fatalf("waiters = %d, want 1", got)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if got := mustScan(t, holder).waiters; got != 0 {
		t.Fatalf("a cancelled waiter is still counted: %d", got)
	}
	holder.release()

	// A record that cannot be read is not capacity that can be handed out.
	if err := os.WriteFile(filepath.Join(holder.dir, "lease-0000000000000001.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := holder.acquire(context.Background(), []string{"pr#3"}, nil); err == nil || !strings.Contains(err.Error(), "unreadable") {
		t.Fatalf("corrupt record err = %v, want fail closed", err)
	}
	// So is a state directory that cannot be used.
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := newLoopAdmission(filepath.Join(file, "state"), admissionRepo("r"), 0, ""); err == nil {
		t.Fatal("an unusable state directory was accepted")
	}
}

// A lock vanishing with its process proves nothing about agents it started.
func TestAdmissionOrphanedLeases(t *testing.T) {
	orphan := func(t *testing.T, state string, record admissionRecord) *loopAdmission {
		t.Helper()
		a := testAdmission(t, state, "r", 1)
		record.Token, record.Limit, record.Claims = "00000000000000aa", 1, []string{"issue#9"}
		if err := saveLoopJSON(a.path("lease-"+record.Token+".json"), record); err != nil {
			t.Fatal(err)
		}
		return a
	}
	pane := admissionPane{ID: "%5", Identity: "/tmp/sock\t1\t2"}
	for _, test := range []struct {
		name       string
		record     admissionRecord
		probe      func(context.Context, admissionPane) (bool, error)
		wantHeld   bool
		wantReason string
	}{
		{"never dispatched", admissionRecord{}, nil, false, ""},
		{"dispatched, no pane recorded", admissionRecord{Dispatched: true}, nil, true, "not shown to be stopped"},
		{"pane still alive", admissionRecord{Dispatched: true, Panes: []admissionPane{pane}},
			func(context.Context, admissionPane) (bool, error) { return true, nil }, true, "not shown to be stopped"},
		{"pane unknown", admissionRecord{Dispatched: true, Panes: []admissionPane{pane}},
			func(context.Context, admissionPane) (bool, error) { return true, errors.New("tmux hung") }, true, "not shown to be stopped"},
		{"pane verified gone", admissionRecord{Dispatched: true, Panes: []admissionPane{pane}},
			func(context.Context, admissionPane) (bool, error) { return false, nil }, false, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			state := admissionState(t)
			a := orphan(t, state, test.record)
			if test.probe != nil {
				a.probe = test.probe
			}
			scan := mustScan(t, a)
			if held := len(scan.leases) == 1; held != test.wantHeld {
				t.Fatalf("held = %v, want %v", held, test.wantHeld)
			}
			if test.wantHeld {
				if reason := a.reason(1, 1, scan); !strings.Contains(reason, test.wantReason) {
					t.Fatalf("reason = %q", reason)
				}
				// The same item cannot be retried while its agents may run.
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				if _, err := a.acquire(ctx, []string{"issue#9"}, nil); !errors.Is(err, errAdmissionDuplicate) {
					t.Fatalf("retry err = %v", err)
				}
			}
		})
	}
	t.Run("a job's resumed runner replaces its own earlier lease once", func(t *testing.T) {
		state := admissionState(t)
		a := orphan(t, state, admissionRecord{Dispatched: true, JobID: "00000000000000bb"})
		a.jobID = "00000000000000bb"
		mustAdmit(t, a, "issue#9")
		defer a.release()
		if got := len(mustScan(t, a).leases); got != 1 {
			t.Fatalf("leases = %d, want the replacement only", got)
		}
	})
	t.Run("a confirmed release drops an exited job's lease but not a live one", func(t *testing.T) {
		state := admissionState(t)
		a := orphan(t, state, admissionRecord{Dispatched: true, JobID: "00000000000000cc"})
		live := testAdmission(t, state, "r", 5)
		live.jobID = "00000000000000cc"
		live.limit = 5
		mustAdmit(t, live, "issue#10")
		defer live.release()
		if err := releaseJobLeases(state, "00000000000000cc"); err != nil {
			t.Fatal(err)
		}
		scan := mustScan(t, a)
		if len(scan.leases) != 1 || scan.leases[0].Token != live.token {
			t.Fatalf("leases after release = %+v", scan.leases)
		}
	})
}

// Many processes race for two slots; no more than two are ever inside, and a
// process that dies, holding a lease with a pane nobody can vouch for, keeps
// its slot until the pane is shown to be gone.
func TestAdmissionAcrossProcesses(t *testing.T) {
	state := admissionState(t)
	work := t.TempDir()
	events := filepath.Join(work, "events")
	start := filepath.Join(work, "start")
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	helper := func(mode, claim string) *exec.Cmd {
		cmd := exec.Command(self, "-test.run=^TestAdmissionHelper$")
		cmd.Env = append(os.Environ(), "TMUXAI_TEST_ADMISSION_HELPER="+mode, "TMUXAI_TEST_ADMISSION_CLAIM="+claim,
			"TMUXAI_TEST_ADMISSION_EVENTS="+events, "TMUXAI_TEST_ADMISSION_START="+start, "XDG_STATE_HOME="+state)
		return cmd
	}
	var workers []*exec.Cmd
	var outputs []*bytes.Buffer
	for i := 0; i < 6; i++ {
		cmd := helper("work", fmt.Sprintf("issue#%d", i))
		out := new(bytes.Buffer)
		cmd.Stdout, cmd.Stderr = out, out
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		workers, outputs = append(workers, cmd), append(outputs, out)
	}
	if err := os.WriteFile(start, nil, 0o600); err != nil { // the barrier
		t.Fatal(err)
	}
	for i, cmd := range workers {
		if err := cmd.Wait(); err != nil {
			t.Fatalf("helper %d: %v\n%s", i, err, outputs[i])
		}
	}
	data, err := os.ReadFile(events)
	if err != nil {
		t.Fatal(err)
	}
	inside, peak, entered := 0, 0, 0
	for _, event := range strings.Fields(string(data)) {
		if event == "enter" {
			inside++
			entered++
		} else {
			inside--
		}
		peak = max(peak, inside)
	}
	if peak != 2 || entered != 6 || inside != 0 {
		t.Fatalf("peak = %d, entered = %d, inside = %d; want 2, 6, 0\n%s", peak, entered, inside, data)
	}

	// A runner is killed after it started an agent.
	crashed := helper("hold", "issue#50")
	crashed.Stdout, crashed.Stderr = os.Stderr, os.Stderr
	if err := crashed.Start(); err != nil {
		t.Fatal(err)
	}
	ready := filepath.Join(work, "held")
	for n := 0; n < 500; n++ {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	a := testAdmission(t, state, "race", 1)
	if _, err := os.Stat(ready); err != nil {
		t.Fatalf("helper never held its lease: %v", err)
	}
	if got := len(mustScan(t, a).leases); got != 1 {
		t.Fatalf("live lease not counted: %d", got)
	}
	if err := crashed.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = crashed.Wait()
	if got := len(mustScan(t, a).leases); got != 1 {
		t.Fatalf("a dead runner's lease was reclaimed without proof its agent stopped: %d", got)
	}
	a.probe = func(context.Context, admissionPane) (bool, error) { return false, nil }
	if got := len(mustScan(t, a).leases); got != 0 {
		t.Fatalf("capacity leaked after the agent was shown to be gone: %d", got)
	}
}

func TestAdmissionHelper(t *testing.T) {
	mode := os.Getenv("TMUXAI_TEST_ADMISSION_HELPER")
	if mode == "" {
		t.Skip("helper process")
	}
	state := os.Getenv("XDG_STATE_HOME")
	a, err := newLoopAdmission(state, admissionRepo("race"), 2, "")
	if err != nil {
		t.Fatal(err)
	}
	if mode == "hold" {
		a.limit = 1
	}
	for {
		if _, err := os.Stat(os.Getenv("TMUXAI_TEST_ADMISSION_START")); err == nil || mode == "hold" {
			break
		}
		time.Sleep(time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := a.acquire(ctx, []string{os.Getenv("TMUXAI_TEST_ADMISSION_CLAIM")}, nil); err != nil {
		t.Fatal(err)
	}
	record := func(event string) {
		file, err := os.OpenFile(os.Getenv("TMUXAI_TEST_ADMISSION_EVENTS"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		fmt.Fprintln(file, event)
	}
	if mode == "hold" {
		a.record.Dispatched = true
		a.record.Panes = []admissionPane{{ID: "%9", Identity: "/tmp/none\t1\t1"}}
		if err := a.save(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(filepath.Dir(os.Getenv("TMUXAI_TEST_ADMISSION_START")), "held"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
		return
	}
	record("enter")
	time.Sleep(30 * time.Millisecond)
	record("leave")
	a.release()
}

// A job shows why it waits and restores its phase once admitted; a runner
// that previews dispatches nothing and leaves no admission state.
func TestAdmitItemReportsWaitInJobProgressAndOutput(t *testing.T) {
	fastAdmissionPoll(t)
	state := admissionState(t)
	holder, runner := testAdmission(t, state, "r", 1), testAdmission(t, state, "r", 1)
	mustAdmit(t, holder, "pr#1")
	progress := &loopProgress{Phase: "checking GitHub"}
	var mu sync.Mutex
	var saved []string
	options := prLoopOptions{jobProgress: progress, saveJobProgress: func() error {
		mu.Lock()
		defer mu.Unlock()
		saved = append(saved, progress.Phase)
		return nil
	}}
	savedCount := func() int { mu.Lock(); defer mu.Unlock(); return len(saved) }
	var out bytes.Buffer
	done := make(chan error, 1)
	go func() { done <- runner.admitItem(context.Background(), &out, options, []string{"pr#2"}) }()
	for n := 0; n < 500; n++ {
		if savedCount() > 0 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	mu.Lock()
	first := ""
	if len(saved) > 0 {
		first = saved[0]
	}
	mu.Unlock()
	if first == "" || !strings.Contains(first, "admission waiting, owner/r: 1 of 1 write slots in use; 1 waiting") {
		t.Fatalf("job phase while waiting = %q", first)
	}
	holder.release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	phase := progress.Phase
	mu.Unlock()
	if phase != "checking GitHub" || !strings.Contains(out.String(), "Admission: admitted, owner/r: 1 of 1") {
		t.Fatalf("phase = %q, output:\n%s", phase, &out)
	}
	runner.release()

	t.Run("dry-run takes no slot", func(t *testing.T) {
		state := admissionState(t)
		t.Setenv("XDG_STATE_HOME", state)
		var out bytes.Buffer
		if err := executeLoop(context.Background(), &out, prLoopOptions{DryRun: true, DraftPane: "x", ReadyPane: "y"}, nil, false, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(state, "tmux-ai", "server", "admission")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("a preview left admission state: %v", err)
		}
	})
}

// The command itself takes the slot before it queries or dispatches anything,
// shows the reason it waits, and leaves no lease behind.
func TestPRLoopCommandAdmission(t *testing.T) {
	fastAdmissionPoll(t)
	run := func(t *testing.T, ctx context.Context) (string, error) {
		t.Helper()
		t.Setenv("TMUXAI_TEST_PR_JSON", `{"number":333,"state":"MERGED"}`)
		command := newPRLoopCommand()
		command.SetArgs([]string{"333", "--repo", "owner/repo", "--draft-pane", "project:1", "--ready-pane", "project:2", "--stable-polls", "1"})
		var out bytes.Buffer
		command.SetOut(&out)
		command.SetErr(&out)
		err := command.ExecuteContext(ctx)
		return out.String(), err
	}
	leases := func(t *testing.T) int {
		t.Helper()
		dir, err := loopStateDir()
		if err != nil {
			t.Fatal(err)
		}
		a, err := newLoopAdmission(dir, admissionRepo("repo-id"), 0, "")
		if err != nil {
			t.Fatal(err)
		}
		return len(mustScan(t, a).leases)
	}
	t.Run("a free repository admits the item and releases its slot", func(t *testing.T) {
		fakePRGH(t)
		t.Setenv("XDG_STATE_HOME", admissionState(t))
		out, err := run(t, context.Background())
		if err != nil || !strings.Contains(out, "Admission: admitted, owner/repo: 1 of 2 write slots in use") {
			t.Fatalf("err = %v, output:\n%s", err, out)
		}
		if got := leases(t); got != 0 {
			t.Fatalf("leases after the loop = %d", got)
		}
	})
	t.Run("a full repository blocks the third item before any dispatch", func(t *testing.T) {
		fakePRGH(t)
		t.Setenv("XDG_STATE_HOME", admissionState(t))
		dir, err := loopStateDir()
		if err != nil {
			t.Fatal(err)
		}
		for _, claim := range []string{"pr#1", "pr#2"} {
			a, err := newLoopAdmission(dir, admissionRepo("repo-id"), 2, "")
			if err != nil {
				t.Fatal(err)
			}
			mustAdmit(t, a, claim)
			defer a.release()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		out, err := run(t, ctx)
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(out, "Admission: waiting, owner/repo: 2 of 2 write slots in use; 1 waiting") {
			t.Fatalf("err = %v, output:\n%s", err, out)
		}
		if got := leases(t); got != 2 {
			t.Fatalf("leases = %d, want only the two holders", got)
		}
	})
}

// A pane started before the loop is work no flock can see: its lease must say
// so before the prompt is sent, or a killed runner's slot is reclaimed while
// the agent still writes.
func TestPRLoopRecordsPrestartedPaneBeforeSending(t *testing.T) {
	if os.Getenv("TMUXAI_LIVE_TMUX") != "1" {
		t.Skip("set TMUXAI_LIVE_TMUX=1 to run live PR loop tests")
	}
	dir := fakePRGH(t)
	repoDir := initPRCheckoutRepository(t, filepath.Join(dir, "repo"))
	t.Setenv("TMUXAI_TEST_CHECKOUT_LOG", filepath.Join(dir, "checkout.log"))
	t.Setenv("TMUXAI_TEST_PR_JSON", `{"number":333,"state":"OPEN","isDraft":true}`)
	t.Setenv("XDG_STATE_HOME", admissionState(t))
	state, err := loopStateDir()
	if err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "commands.log")
	script := filepath.Join(dir, "agent.py")
	const agent = `import sys
log = sys.argv[1]
text = input("> ")
with open(log, "a") as out:
    out.write(text + "\n")
print("\033[2J\033[H(working \u00b7 esc to interrupt)", flush=True)
input()
print("\033[2J\033[H", end="", flush=True)
input("> ")
`
	if err := os.WriteFile(script, []byte(agent), 0o600); err != nil {
		t.Fatal(err)
	}
	ex := tmux.NewExecutor()
	session := fmt.Sprintf("tmuxai-admission-%d", os.Getpid())
	agentCommand := "python3 " + shellQuote(script) + " " + shellQuote(logPath)
	if _, err := ex.Exec("new-session", "-d", "-s", session, "-n", "draft", "-c", repoDir, agentCommand); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = ex.Exec("kill-session", "-t", session) })
	if _, err := ex.Exec("new-window", "-d", "-t", session, "-n", "ready", "-c", repoDir, "sleep 60"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for {
		if st := readPaneState(ex, session+":draft"); st.Known && strings.HasPrefix(st.Command, "python") {
			break
		}
		if err := waitPRPoll(ctx, 20*time.Millisecond); err != nil {
			t.Fatalf("agent did not start: %v", err)
		}
	}
	draftPane, err := ex.ResolveTarget(session + ":draft")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMUX_PANE", draftPane)
	index := func(window string) string {
		out, err := ex.Exec("display-message", "-p", "-t", session+":"+window, "#{window_index}")
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(out)
	}
	command := newPRLoopCommand()
	command.SetContext(ctx)
	command.SetArgs([]string{"333", "--repo", "owner/repo", "--draft-pane", index("draft"), "--ready-pane", index("ready"),
		"--draft-command", "/custom-ready {pr}", "--ready-command", "$custom-review {pr}", "--poll-interval", "25ms", "--submit-delay", "50ms"})
	var out bytes.Buffer
	command.SetOut(&out)
	command.SetErr(&out)
	done := make(chan error, 1)
	go func() { done <- command.Execute() }()
	for {
		if data, _ := os.ReadFile(logPath); len(data) > 0 {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("loop ended before the prompt was sent: %v\n%s", err, out.String())
		case <-time.After(20 * time.Millisecond):
		}
		if ctx.Err() != nil {
			t.Fatalf("prompt was never sent:\n%s", out.String())
		}
	}
	a, err := newLoopAdmission(state, admissionRepo("repo-id"), 0, "")
	if err != nil {
		t.Fatal(err)
	}
	a.probe = func(context.Context, admissionPane) (bool, error) { return true, nil }
	scan := mustScan(t, a)
	if len(scan.leases) != 1 || !scan.leases[0].Dispatched || len(scan.leases[0].Panes) != 1 || scan.leases[0].Panes[0].ID != draftPane {
		t.Fatalf("lease after the prompt was sent = %+v, want Dispatched with pane %s", scan.leases, draftPane)
	}
	// Cancelling the runner does not stop the agent, so the slot and the PR
	// stay claimed until the agent is back at its prompt.
	cancel()
	<-done
	fresh, err := newLoopAdmission(state, admissionRepo("repo-id"), 0, "")
	if err != nil {
		t.Fatal(err)
	}
	retry := func() error {
		retryCtx, stop := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer stop()
		_, err := fresh.acquire(retryCtx, []string{"pr#333"}, nil)
		return err
	}
	if err := retry(); !errors.Is(err, errAdmissionDuplicate) {
		t.Fatalf("retry while the agent works = %v, want %v", err, errAdmissionDuplicate)
	}
	if _, err := ex.Exec("send-keys", "-t", draftPane, "done", "Enter"); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; {
		if err := retry(); err == nil {
			fresh.release()
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the slot was not returned after the agent went idle")
		}
	}
}

// A cancelled or failed item whose agent was dispatched keeps its slot, and a
// plain retry does not start a second agent for the same PR, until the agent
// is shown to be stopped. --observe takes the earlier agent back instead.
func TestAdmissionAbandonedItemKeepsDispatchedSlot(t *testing.T) {
	fastAdmissionPoll(t)
	pane := admissionPane{ID: "%7", Identity: "/tmp/sock\t1\t2"}
	working := true
	probe := func(context.Context, admissionPane) (bool, error) { return working, nil }
	abandoned := func(t *testing.T, state string, dispatched bool) {
		t.Helper()
		a := testAdmission(t, state, "r", 2)
		mustAdmit(t, a, "pr#333")
		if dispatched {
			if err := a.markDispatch(); err != nil {
				t.Fatal(err)
			}
			a.record.Panes = []admissionPane{pane}
			if err := a.save(); err != nil {
				t.Fatal(err)
			}
		}
		a.abandon()
	}
	retry := func(t *testing.T, state string, resume bool) error {
		t.Helper()
		b := testAdmission(t, state, "r", 2)
		b.probe, b.resume = probe, resume
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		_, err := b.acquire(ctx, []string{"pr#333"}, nil)
		if err == nil {
			b.release()
		}
		return err
	}
	t.Run("a retry is refused while the agent works and admitted once it is idle", func(t *testing.T) {
		state := admissionState(t)
		abandoned(t, state, true)
		if err := retry(t, state, false); !errors.Is(err, errAdmissionDuplicate) {
			t.Fatalf("retry while the agent works = %v, want %v", err, errAdmissionDuplicate)
		}
		working = false
		if err := retry(t, state, false); err != nil {
			t.Fatalf("retry after the agent stopped = %v", err)
		}
		working = true
	})
	t.Run("--observe takes the earlier agent's slot back", func(t *testing.T) {
		state := admissionState(t)
		abandoned(t, state, true)
		if err := retry(t, state, true); err != nil {
			t.Fatalf("observe retry = %v", err)
		}
	})
	t.Run("an observer keeps what the earlier runner dispatched until the agent is idle", func(t *testing.T) {
		state := admissionState(t)
		abandoned(t, state, true)
		observer := testAdmission(t, state, "r", 2)
		observer.probe, observer.resume = probe, true
		mustAdmit(t, observer, "pr#333")
		if !observer.record.Dispatched || len(observer.record.Panes) != 1 || observer.record.Panes[0] != pane {
			t.Fatalf("observer lease lost the dispatch: %+v", observer.record)
		}
		if got := len(mustScan(t, observer).leases); got != 1 {
			t.Fatalf("takeover left %d leases, want 1", got)
		}
		observer.abandon() // the observer is cancelled too
		if err := retry(t, state, false); !errors.Is(err, errAdmissionDuplicate) {
			t.Fatalf("plain retry after the observer was cancelled = %v, want %v", err, errAdmissionDuplicate)
		}
		working = false
		defer func() { working = true }()
		if err := retry(t, state, false); err != nil {
			t.Fatalf("retry after the agent stopped = %v", err)
		}
	})
	t.Run("an item that never dispatched returns its slot", func(t *testing.T) {
		state := admissionState(t)
		abandoned(t, state, false)
		if err := retry(t, state, false); err != nil {
			t.Fatalf("retry = %v", err)
		}
	})
}

func TestAdmissionRunPaneRetry(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	script := `#!/bin/sh
case "$3" in
 display-message)
   if [ "$6" = "%719" ]; then echo "can't find pane" >&2; exit 1; fi
   printf '/server\t123\t456\t0\t0\ttmux-ai'
   case "$7" in *@tmux_ai_run_socket*) printf '\t%s' "$RUN_SOCKET";; esac ;;
 capture-pane) echo 'Loop task exited successfully.' ;;
 *) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	gh := `#!/bin/sh
case "$1 $2" in
 "repo view") echo '{"id":"r","url":"https://github.com/owner/r","defaultBranchRef":{"name":"main"}}' ;;
 "api graphql") echo '{"data":{"node":{"issue":{"number":26,"url":"https://github.com/owner/r/issues/26","state":"CLOSED","timelineItems":{"nodes":[{"closer":{"number":32,"state":"MERGED","baseRepository":{"id":"r"}}}]}}}}}' ;;
 "pr view") echo '{"number":32,"state":"MERGED","url":"https://github.com/owner/r/pull/32","headRefName":"pr-32"}' ;;
 *) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(gh), 0700); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(dir, "run")
	t.Setenv("RUN_SOCKET", socket)
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	for _, claim := range []string{"issue#26", "pr#32"} {
		t.Run(claim, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", admissionState(t))
			state, err := loopStateDir()
			if err != nil {
				t.Fatal(err)
			}
			first := testAdmission(t, state, "r", 2)
			mustAdmit(t, first, claim)
			defer first.release()
			first.record.Panes = []admissionPane{
				{ID: "%719", Identity: "/server\t123\t444"},
				{ID: "%721", Identity: "/server\t123\t456"},
			}
			if err := first.markDispatch(); err != nil {
				t.Fatal(err)
			}
			retry := func() error {
				cmd := newPRLoopCommand()
				if claim == "issue#26" {
					cmd = newIssueLoopCommand()
				}
				_, number, _ := strings.Cut(claim, "#")
				cmd.SetArgs([]string{number, "--repo", "owner/r", "--draft-agent", "claude", "--ready-agent", "codex", "--stable-polls", "1"})
				var out bytes.Buffer
				cmd.SetOut(&out)
				cmd.SetErr(&out)
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				return cmd.ExecuteContext(ctx)
			}
			if err := retry(); !errors.Is(err, errAdmissionDuplicate) || strings.Contains(err.Error(), "kill-pane") || strings.Contains(err.Error(), "switch-client") {
				t.Fatalf("live runner: %v", err)
			}
			first.abandon()
			t.Setenv("RUN_SOCKET", socket+".missing")
			retryErr := retry()
			if !errors.Is(retryErr, errAdmissionDuplicate) {
				t.Fatalf("unreachable helper: %v", retryErr)
			}
			_, afterInspect, found := strings.Cut(retryErr.Error(), "tmux switch-client -t %721")
			if !found || !strings.Contains(afterInspect, "tmux kill-pane -t %721") {
				t.Fatalf("unreachable helper: %v", retryErr)
			}
			t.Setenv("RUN_SOCKET", socket)
			for _, busy := range []bool{true, false} {
				done := make(chan error, 1)
				go func() {
					conn, err := listener.Accept()
					if err == nil {
						defer conn.Close()
						conn.SetDeadline(time.Now().Add(3 * time.Second))
						var req loopRunRequest
						err = json.NewDecoder(conn).Decode(&req)
						if err == nil && req != (loopRunRequest{PID: 456}) {
							err = fmt.Errorf("unexpected request %+v", req)
						}
						if err == nil {
							err = json.NewEncoder(conn).Encode(loopRunStatus{Busy: busy})
						}
					}
					done <- err
				}()
				err := retry()
				if busy && !errors.Is(err, errAdmissionDuplicate) || !busy && err != nil {
					t.Fatalf("busy=%v: %v", busy, err)
				}
				select {
				case err := <-done:
					if err != nil {
						t.Fatal(err)
					}
				case <-time.After(time.Second):
					t.Fatal("missing helper status query")
				}
			}
		})
	}
}
