package cmd

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/llmore/tmux-ai/internal/tmux"
)

const flockPair = "158:    FLOCK ADVISORY WRITE 2849894 00:2e:24115336 0 EOF\n158: -> FLOCK ADVISORY WRITE 2907016 00:2e:24115336 0 EOF\n"

func fakeLockProcess(proc fstest.MapFS, pid, parent int, name string, start, cpu int) {
	proc[fmt.Sprintf("%d/stat", pid)] = &fstest.MapFile{Data: fmt.Appendf(nil, "%d (%s) S %d 100 100 1 100 0 0 0 0 0 %d 0 0 0 0 0 0 0 %d", pid, name, parent, cpu, start)}
}

func TestPaneFlock(t *testing.T) {
	for _, phase := range []prPhase{issueImplementation, prDraft} {
		t.Run(string(phase), func(t *testing.T) {
			ex := tmux.NewFakeExecutor()
			for _, pane := range []string{"%1", "%2"} {
				ex.ExecResult["display-message -p -t "+pane+" "+paneStateFormat] = "0|0||claude\t1\t995\t0\t0\t120\t40\t0\t100"
				ex.Captures[pane] = "still"
			}
			proc := fstest.MapFS{"100/task/100/children": {Data: []byte("2907016 102")}, "2907016/wchan": {Data: []byte("locks_lock_inode_wait")}}
			fakeLockProcess(proc, 100, 1, "claude", 1, 0)
			fakeLockProcess(proc, 2907016, 100, "private", 2, 0)
			fakeLockProcess(proc, 2849894, 1, "holder", 3, 0)
			fakeLockProcess(proc, 102, 100, "private.test", 4, 0)
			var out strings.Builder
			w := prPaneWatch{executor: ex, out: &out, proc: proc, quiet: true, alertInput: phase == issueImplementation, diagnoseAfter: time.Second}
			pane := "%1"
			poll := func(sec int64, locks string, want ...string) {
				t.Helper()
				proc["locks"] = &fstest.MapFile{Data: []byte(locks)}
				out.Reset()
				if err := w.poll(t.Context(), phase, pane, time.Unix(sec, 0)); err != nil {
					t.Fatal(err)
				}
				got := out.String()
				if strings.Contains(got, "private") || len(want) == 0 && strings.Contains(got, "FLOCK") {
					t.Fatalf("at %d unexpected %q", sec, got)
				}
				for _, s := range want {
					if !strings.Contains(got, s) {
						t.Fatalf("at %d missing %q in %q", sec, s, got)
					}
				}
			}
			poll(0, "")
			poll(1, flockPair)
			poll(2, "")
			poll(3, flockPair)
			fakeLockProcess(proc, 102, 100, "private.test", 4, 1)
			poll(5, strings.ReplaceAll(flockPair, "158:", "5:"), "FLOCK WRITE", "waiter PID 2907016", "holder PID 2849894", time.Unix(3, 0).Format(time.RFC3339), "2s", "CPU activity")
			poll(6, flockPair)
			fakeLockProcess(proc, 77, 1, "other", 5, 0)
			changed := strings.ReplaceAll(flockPair, "2849894", "77")
			poll(7, changed)
			poll(8, changed, "holder PID 77", "5s")
			poll(9, changed[:len(changed)-4])
			delete(proc, "77/stat")
			poll(10, changed)
			w.proc = deniedPaneProc{}
			poll(11, "")
			w.proc = proc
			poll(12, "", "FLOCK wait ended", "2907016")
			poll(13, "")
			poll(14, flockPair)
			fakeLockProcess(proc, 2907016, 100, "private", 8, 0)
			poll(15, flockPair)
			pane = "%2"
			poll(16, flockPair)
			phase = prSupplementalReview
			poll(17, flockPair)
			fakeLockProcess(proc, 2849894, 1, "holder", 9, 0)
			poll(18, flockPair)
			poll(19, flockPair, "holder PID 2849894")
			delete(proc, "2907016/stat")
			poll(20, flockPair)
			poll(21, "", "FLOCK wait ended")
			fakeLockProcess(proc, 2907016, 100, "private", 10, 0)
			poll(22, flockPair)
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if err := w.poll(ctx, phase, pane, time.Unix(23, 0)); err != context.Canceled || out.Len() != 0 {
				t.Fatalf("cancel: %v %s", err, out.String())
			}
			w.diagnoseAfter = 0
			poll(23, flockPair)
			poll(24, flockPair)
		})
	}
}

func TestPaneFlockRejectsUnverified(t *testing.T) {
	proc := fstest.MapFS{}
	fakeLockProcess(proc, 2907016, 100, "private", 2, 0)
	fakeLockProcess(proc, 2849894, 1, "holder", 3, 0)
	tree := paneProcesses{children: map[string]paneProcess{"2907016": {"100", "1", "2907016", "2"}}}
	for name, table := range map[string]string{
		"device":    strings.Replace(flockPair, "00:2e", "00:2f", 1),
		"inode":     strings.Replace(flockPair, "24115336", "24115337", 1),
		"type":      strings.Replace(flockPair, "FLOCK", "POSIX", 1),
		"group":     strings.Replace(flockPair, "158:", "159:", 1),
		"unrelated": strings.Replace(flockPair, "2907016", "12345", 1),
		"truncated": flockPair[:len(flockPair)-1],
		"limit":     flockPair + strings.Repeat(" ", maxLockBytes) + "\n",
	} {
		proc["locks"] = &fstest.MapFile{Data: []byte(table)}
		sample := sampleLocks(t.Context(), proc, tree)
		if (sample != nil) != (name == "unrelated") || sample != nil && len(sample.waits) != 0 {
			t.Errorf("%s: %v", name, sample)
		}
	}
}

func TestPaneRealFlock(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	// Each child holds the directory lock until its stdin closes.
	start := func() (string, io.WriteCloser, io.Reader) {
		t.Helper()
		cmd := exec.CommandContext(ctx, "python3", "-c", `
import fcntl, os, sys
fd = os.open(sys.argv[1], os.O_RDONLY)
fcntl.flock(fd, fcntl.LOCK_EX)
print("L", flush=True)
sys.stdin.read()
`, dir)
		in, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { in.Close(); cmd.Wait() })
		return strconv.Itoa(cmd.Process.Pid), in, out
	}
	acquired := func(out io.Reader) {
		t.Helper()
		var b [1]byte
		if _, err := io.ReadFull(out, b[:]); err != nil || b[0] != 'L' {
			t.Fatalf("acquiring flock: %q %v", b, err)
		}
	}
	holder, release, ready := start()
	acquired(ready)
	waiter, _, next := start()
	proc := os.DirFS("/proc")
	_, stat := readPaneProcess(proc, waiter)
	if stat == nil {
		t.Fatal("missing waiter")
	}
	tree := paneProcesses{agentPID: "100", agentStart: "1", children: map[string]paneProcess{waiter: {"100", "1", waiter, stat[19]}}}
	var out strings.Builder
	w := prPaneWatch{out: &out, diagnoseAfter: time.Second}
	for !strings.Contains(out.String(), "waiter PID "+waiter+", holder PID "+holder+",") {
		select {
		case <-ctx.Done():
			t.Fatalf("no matching flock: %s", out.String())
		case <-time.After(10 * time.Millisecond):
			w.observeLocks(ctx, proc, tree, time.Now())
		}
	}
	for key := range w.locks {
		if !ownsFlock(ctx, proc, holder, key.deviceInode, nil) {
			t.Fatal("holder descriptor did not match /proc/locks")
		}
	}
	release.Close()
	acquired(next)
	w.observeLocks(ctx, proc, tree, time.Now())
	if !strings.Contains(out.String(), "FLOCK wait ended") {
		t.Fatal(out.String())
	}
}

// lockTables serves one table per read, like a lock table changing between reads.
type lockTables struct {
	fstest.MapFS
	next []string
}

func (p *lockTables) Open(name string) (fs.File, error) {
	if name == "locks" {
		p.MapFS[name] = &fstest.MapFile{Data: []byte(p.next[0])}
		p.next = p.next[1:]
	}
	return p.MapFS.Open(name)
}

func TestPaneFlockRechecksMissingRow(t *testing.T) {
	proc := &lockTables{MapFS: fstest.MapFS{}}
	fakeLockProcess(proc.MapFS, 2907016, 100, "private", 2, 0)
	fakeLockProcess(proc.MapFS, 2849894, 1, "holder", 3, 0)
	tree := paneProcesses{agentPID: "100", agentStart: "1", children: map[string]paneProcess{"2907016": {"100", "1", "2907016", "2"}}}
	var out strings.Builder
	w := prPaneWatch{out: &out, diagnoseAfter: time.Second}
	for i, step := range []struct {
		tables []string
		want   string
	}{
		{[]string{flockPair}, ""},
		{[]string{flockPair}, "holder PID 2849894"},
		{[]string{"", flockPair}, ""}, // row skipped by the first read
		{[]string{"", "158: FLOCK"}, ""},
		{[]string{flockPair}, ""},
		{[]string{"", ""}, "FLOCK wait ended"},
	} {
		out.Reset()
		proc.next = step.tables
		w.observeLocks(t.Context(), proc, tree, time.Unix(int64(i), 0))
		if got := out.String(); (got == "") != (step.want == "") || !strings.Contains(got, step.want) || len(proc.next) != 0 {
			t.Fatalf("step %d: %q, unread %d", i, got, len(proc.next))
		}
	}
}
