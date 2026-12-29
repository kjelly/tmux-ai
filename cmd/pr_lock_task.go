package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/llmore/tmux-ai/internal/tmux"
)

// Keep the identity separate from its printable label. A replacement task
// can have the same checkout basename, pane number and issue.
type relatedTask struct {
	label, token  string
	pane          admissionPane
	agent, runner lockHolder
}

func lockEntries(root fs.FS, path string, limit int) ([]fs.DirEntry, bool) {
	f, err := root.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	d, ok := f.(fs.ReadDirFile)
	if !ok {
		return nil, false
	}
	entries, err := d.ReadDir(limit + 1)
	return entries, (err == nil || err == io.EOF) && len(entries) <= limit
}

func lockRecord(path string, dst any) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxLockBytes {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxLockBytes+1))
	return err == nil && len(data) <= maxLockBytes && json.Unmarshal(data, dst) == nil
}

// FLOCK belongs to an open file description. A PID in /proc/locks can
// outlive its association with that description if another process inherited
// the descriptor. Require the named process itself to still have the lock.
// For a runner, match the open file against the exact lease on disk.
func ownsFlock(ctx context.Context, proc fs.FS, pid, object string, lease os.FileInfo) bool {
	entries, ok := lockEntries(proc, pid+"/fdinfo", 256)
	if !ok {
		return false
	}
	for _, entry := range entries {
		if ctx.Err() != nil {
			return false
		}
		if lease != nil {
			info, err := fs.Stat(proc, pid+"/fd/"+entry.Name())
			if err != nil || !os.SameFile(info, lease) {
				continue
			}
		}
		f, err := proc.Open(pid + "/fdinfo/" + entry.Name())
		if err != nil {
			continue
		}
		data, err := io.ReadAll(io.LimitReader(f, 16385))
		f.Close()
		if err != nil || len(data) > 16384 {
			continue
		}
		for line := range strings.Lines(string(data)) {
			if row, ok := strings.CutPrefix(line, "lock:"); ok {
				m := flockRow.FindStringSubmatch(strings.TrimSpace(row))
				if m != nil && m[2] == "" && m[4] == pid && (lease != nil && m[3] == "WRITE" || lease == nil && m[5] == object) {
					return true
				}
			}
		}
	}
	return false
}

type holderLease struct {
	record admissionRecord
	path   string
	pane   admissionPane
	runner lockHolder
}

// Only visit admission records. Historical attempts and closed panes do not
// establish ownership. An incomplete scan cannot establish uniqueness.
func findHolderLease(ctx context.Context, dir string, ancestors map[string]string) (holderLease, bool) {
	var found holderLease
	root := os.DirFS(filepath.Join(dir, "admission"))
	budget := 256
	repos, ok := lockEntries(root, ".", budget)
	if !ok {
		return found, false
	}
	budget -= len(repos)
	for _, repo := range repos {
		if ctx.Err() != nil || !repo.IsDir() {
			return found, false
		}
		entries, ok := lockEntries(root, repo.Name(), budget)
		if !ok {
			return found, false
		}
		budget -= len(entries)
		for _, entry := range entries {
			if ctx.Err() != nil {
				return found, false
			}
			name := entry.Name()
			if !strings.HasPrefix(name, "lease-") || !strings.HasSuffix(name, ".json") {
				continue
			}
			path := filepath.Join(dir, "admission", repo.Name(), name)
			var r admissionRecord
			if !lockRecord(path, &r) || !validLoopID(r.Token) || name != "lease-"+r.Token+".json" {
				return found, false
			}
			if !r.Dispatched || r.PID <= 0 || len(r.Panes) == 0 {
				continue
			}
			pane := r.Panes[len(r.Panes)-1]
			parts := strings.Split(pane.Identity, "\t")
			if len(parts) != 3 || ancestors[parts[2]] == "" {
				continue
			}
			pid := strconv.Itoa(r.PID)
			_, fields := readPaneProcess(os.DirFS("/proc"), pid)
			if fields == nil {
				return found, false
			}
			candidate := holderLease{r, path, pane, lockHolder{pid, fields[19]}}
			if found.path != "" || !candidate.live(ctx) {
				return found, false
			}
			found = candidate
		}
	}
	return found, found.path != ""
}

func (l holderLease) live(ctx context.Context) bool {
	proc := os.DirFS("/proc")
	info, err := os.Stat(strings.TrimSuffix(l.path, ".json") + ".lock")
	if err != nil || !ownsFlock(ctx, proc, l.runner.pid, "", info) {
		return false
	}
	_, fields := readPaneProcess(proc, l.runner.pid)
	return fields != nil && fields[19] == l.runner.start
}

var lockRepo = regexp.MustCompile(`^([a-zA-Z0-9_.-]+/){1,2}[a-zA-Z0-9_.-]+$`)
var lockPane = regexp.MustCompile(`^%[0-9]+$`)

func (l holderLease) label(dir string) string {
	r := l.record
	var issue, pr int
	var repo, checkout string
	if r.JobID == "" {
		item := foregroundItem{Token: r.Token, Started: r.Started}
		var f foregroundItem
		if !lockRecord(filepath.Join(dir, "foreground", item.filename()), &f) ||
			f.Token != r.Token || !f.Started.Equal(r.Started) ||
			f.Namespace != filepath.Base(filepath.Dir(l.path)) || f.State != taskRunning {
			return ""
		}
		issue, pr, repo, checkout = f.Issue, f.PR, f.Repo, f.Checkout
	} else {
		var j loopJob
		var p loopProgress
		if !validLoopID(r.JobID) || !lockRecord(loopJobPath(dir, r.JobID, ".job.json"), &j) || j.ID != r.JobID || j.State != jobRunning ||
			!lockRecord(loopJobPath(dir, r.JobID, ".progress.json"), &p) || p.Pane != l.pane.ID || p.Identity != l.pane.Identity {
			return ""
		}
		tasks, i := savedJobTasks(j, p, "")
		if i < 0 || tasks[i].State != taskRunning || tasks[i].Number != p.Item {
			return ""
		}
		if tasks[i].Kind == "issue" {
			issue = p.Item
		}
		pr, repo, checkout = tasks[i].PR, tasks[i].Repo, j.Spec.Dir
	}
	var claims []string
	var item string
	if issue > 0 {
		claims = append(claims, fmt.Sprintf("issue#%d", issue))
		item = fmt.Sprintf("Issue #%d", issue)
	}
	if pr > 0 {
		claims = append(claims, fmt.Sprintf("pr#%d", pr))
		item = fmt.Sprintf("PR #%d", pr)
		if issue > 0 {
			item += fmt.Sprintf(" (Issue #%d)", issue)
		}
	}
	base := filepath.Base(checkout)
	if item == "" || !slices.Equal(r.Claims, claims) || !lockRepo.MatchString(repo) ||
		!filepath.IsAbs(checkout) || base == "/" || strings.IndexFunc(base, func(r rune) bool { return !strconv.IsPrint(r) }) >= 0 {
		return ""
	}
	return fmt.Sprintf("%s %s, %s, pane %s", strings.TrimPrefix(repo, "github.com/"), item, base, l.pane.ID)
}

// Linux exposes start times in USER_HZ (100 ticks/s). A descendant
// already running before this lease cannot be attributed to its dispatch.
// A pane process born after the record was saved indicates PID reuse.
func (l holderLease) matchesLifetime(proc fs.FS, paneStart, holderStart string) bool {
	data, err := fs.ReadFile(proc, "uptime")
	if err != nil {
		return false
	}
	seconds, _, _ := strings.Cut(string(data), " ")
	uptime, err := strconv.ParseFloat(seconds, 64)
	if err != nil || uptime <= 0 {
		return false
	}
	boot := time.Now().Add(-time.Duration(uptime * float64(time.Second)))
	tick := time.Second / 100
	pane, _ := strconv.ParseUint(paneStart, 10, 64)
	holder, _ := strconv.ParseUint(holderStart, 10, 64)
	info, err := os.Stat(l.path)
	return err == nil && !l.record.Started.IsZero() && !boot.Add(time.Duration(holder)*tick+tick).Before(l.record.Started) &&
		!boot.Add(time.Duration(pane)*tick-tick).After(info.ModTime())
}

func resolveLockTask(ctx context.Context, ex tmux.Executor, proc fs.FS, key lockWait, holder lockHolder) (relatedTask, map[paneProcess]uint64) {
	if ctx.Err() != nil || ex == nil || !ownsFlock(ctx, proc, holder.pid, key.deviceInode, nil) {
		return relatedTask{}, nil
	}
	ancestors := map[string]string{}
	for pid := holder.pid; pid != "1" && len(ancestors) < 64 && ctx.Err() == nil; {
		_, fields := readPaneProcess(proc, pid)
		if fields == nil || ancestors[pid] != "" {
			break
		}
		ancestors[pid] = fields[19]
		pid = fields[1]
	}
	dir, err := loopStateDir()
	if err != nil || ancestors[holder.pid] != holder.start {
		return relatedTask{}, nil
	}
	l, ok := findHolderLease(ctx, dir, ancestors)
	if !ok || !lockPane.MatchString(l.pane.ID) {
		return relatedTask{}, nil
	}
	parts := strings.Split(l.pane.Identity, "\t")
	pid, err := strconv.Atoi(parts[2])
	if err != nil || pid <= 0 || parts[0] == "" || parts[1] == "" || !l.matchesLifetime(proc, ancestors[parts[2]], holder.start) {
		return relatedTask{}, nil
	}
	out, err := ex.ExecContext(ctx, "-S", parts[0], "display-message", "-p", "-t", l.pane.ID, loopPaneIdentity+"\t#{pane_dead}\t#{pane_current_command}")
	command, ok := strings.CutPrefix(strings.TrimSuffix(out, "\n"), l.pane.Identity+"\t0\t")
	if err != nil || !ok || command == "" || isShellCommand(command) {
		return relatedTask{}, nil
	}
	tree := samplePaneProcesses(ctx, proc, paneState{PID: pid, Command: command})
	_, paneStat := readPaneProcess(proc, parts[2])
	if paneStat == nil || paneStat[19] != ancestors[parts[2]] || tree.children[holder.pid].start != holder.start || ancestors[tree.agentPID] != tree.agentStart {
		return relatedTask{}, nil
	}
	label := l.label(dir)
	var current admissionRecord
	if label == "" || !lockRecord(l.path, &current) ||
		current.Token != l.record.Token || current.JobID != l.record.JobID || current.PID != l.record.PID ||
		!current.Started.Equal(l.record.Started) || !current.Dispatched ||
		!slices.Equal(current.Claims, l.record.Claims) || !slices.Equal(current.Panes, l.record.Panes) ||
		!l.live(ctx) || !ownsFlock(ctx, proc, holder.pid, key.deviceInode, nil) || ctx.Err() != nil {
		return relatedTask{}, nil
	}
	return relatedTask{label, l.record.Token, l.pane, lockHolder{tree.agentPID, tree.agentStart}, l.runner}, tree.tests
}
