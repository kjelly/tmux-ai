package cmd

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/llmore/tmux-ai/internal/tmux"
)

const (
	jobQueued      = "queued"
	jobRunning     = "running"
	jobStopping    = "stopping"
	jobStopped     = "stopped"
	jobInterrupted = "interrupted"
	jobFailed      = "failed"
	jobDone        = "done"
)

type loopJobSpec struct {
	Kind, Dir, TMUX, TMUXPane, Server string
	IssueAgent, Model, Host           string
	LegacyDiagnostics                 bool
	// Panes pins the identity of each pane the job was submitted with.
	Panes   map[string]string `json:",omitempty"`
	Numbers []int
	Options prLoopOptions
}

type loopJob struct {
	ID, State, Detail string
	Created           time.Time
	Spec              loopJobSpec
	Hold              bool
}

type loopItemResult struct {
	PR     int
	Reason string
	Paused bool
}

type loopProgress struct {
	Returns []readyReturn `json:",omitempty"`
	// Latest confirmed outcome by job item, independent of the resume cursor.
	Results               map[int]loopItemResult `json:",omitempty"`
	Index, Item, PR       int
	Phase, Pane, Identity string
	Dependencies          *issueDependencyState `json:",omitempty"`
	DeferredIssues        []int                 `json:",omitempty"`
	// ReadyPane and ReadyIdentity name the Ready agent the job launched for
	// the current item, which must be gone for a resume in the Ready phase
	// without confirmation.
	ReadyPane, ReadyIdentity string `json:",omitempty"`
}

const loopPhaseBatchDeferred = "batch finished with deferred tracking issues"

type loopRequest struct {
	Action, ID string
	Spec       *loopJobSpec
	Confirm    bool
	Retry      bool
}

type loopView struct {
	ID, State, Detail, Kind, Dir, Repo string
	Numbers                            []int
	Progress                           loopProgress
}

type loopResponse struct {
	ID, Error string
	Jobs      []loopView
}

func loopStateDir() (string, error) {
	root := os.Getenv("XDG_STATE_HOME")
	if !filepath.IsAbs(root) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		root = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(root, "tmux-ai", "server"), nil
}

func prepareLoopDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("loop server state directory must be private: %s", dir)
	}
	return nil
}

var errLoopLocked = errors.New("another tmux-ai loop is active")

func lockLoopFile(path string, mode int) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(file.Fd()), mode|syscall.LOCK_NB); err != nil {
		file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errLoopLocked
		}
		return nil, err
	}
	return file, nil
}

func loopJobPath(dir, id, suffix string) string {
	return filepath.Join(dir, id+suffix)
}

func saveLoopJSON(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return atomicReplaceFile(path, append(data, '\n'))
}

func readLoopJSON(path string, value any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, value)
}

func validLoopID(id string) bool {
	_, err := hex.DecodeString(id)
	return len(id) == 16 && err == nil
}

type loopServer struct {
	dir    string
	mu     sync.Mutex
	jobs   []*loopJob
	wake   chan struct{}
	active context.CancelFunc
	// executor runs tmux for a resume; nil uses the default tmux.
	executor tmux.Executor
}

func (s *loopServer) persist(job *loopJob, next loopJob) error {
	if err := saveLoopJSON(loopJobPath(s.dir, next.ID, ".job.json"), next); err != nil {
		return err
	}
	*job = next
	return nil
}

func (s *loopServer) load() error {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".job.json")
		if !ok || !validLoopID(id) {
			continue
		}
		job := new(loopJob)
		if err := readLoopJSON(loopJobPath(s.dir, id, ".job.json"), job); err != nil {
			return err
		}
		if job.ID != id {
			return fmt.Errorf("job record ID does not match filename: %s", id)
		}
		if job.State == jobRunning || job.State == jobStopping {
			p, err := s.progress(job)
			if err := s.persist(job, recoverRunningJob(*job, p, err)); err != nil {
				return err
			}
		}
		s.jobs = append(s.jobs, job)
	}
	slices.SortStableFunc(s.jobs, func(a, b *loopJob) int { return a.Created.Compare(b.Created) })
	return nil
}

// recoverRunningJob returns the record of a job that was running when its
// server exited. Hold the queue only for work that may have been dispatched. A
// preview dispatches nothing, and a runner that saved no item was still waiting
// for its turn, for example behind a foreground loop. progressErr is the error
// from reading the job's saved progress.
func recoverRunningJob(job loopJob, p loopProgress, progressErr error) loopJob {
	next := job
	next.State, next.Detail = jobInterrupted, "Server exited before the runner reported its result. Inspect the log and pane before resuming."
	next.Hold = !job.Spec.Options.DryRun && (progressErr != nil || p.Item != 0)
	if progressErr == nil && p.Phase == loopPhaseBatchDeferred {
		next.State, next.Detail = jobFailed, deferredIssueBatch(p.DeferredIssues).Error()
		next.Hold = false
	}
	return next
}

func (s *loopServer) notify() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *loopServer) progress(job *loopJob) (loopProgress, error) {
	var progress loopProgress
	err := readLoopJSON(loopJobPath(s.dir, job.ID, ".progress.json"), &progress)
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	return progress, err
}

func (s *loopServer) request(req loopRequest) (loopResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch req.Action {
	case "status":
		return loopResponse{}, nil
	case "list":
		result := loopResponse{Jobs: make([]loopView, 0, len(s.jobs))}
		for _, job := range s.jobs {
			p, err := s.progress(job)
			if err != nil {
				return loopResponse{}, err
			}
			result.Jobs = append(result.Jobs, loopView{job.ID, job.State, job.Detail, job.Spec.Kind,
				job.Spec.Dir, job.Spec.Options.Repo, job.Spec.Numbers, p})
		}
		return result, nil
	case "submit":
		if req.Spec == nil || len(req.Spec.Numbers) == 0 || !filepath.IsAbs(req.Spec.Dir) ||
			(req.Spec.Kind != "pr-loop" && req.Spec.Kind != "issue-loop") {
			return loopResponse{}, errors.New("invalid loop request")
		}
		var token [8]byte
		if _, err := rand.Read(token[:]); err != nil {
			return loopResponse{}, err
		}
		job := new(loopJob)
		next := loopJob{ID: hex.EncodeToString(token[:]), State: jobQueued, Created: time.Now(), Spec: *req.Spec}
		if err := s.persist(job, next); err != nil {
			return loopResponse{}, err
		}
		s.jobs = append(s.jobs, job)
		s.notify()
		return loopResponse{ID: job.ID}, nil
	case "stop", "resume", "release":
		for _, job := range s.jobs {
			if job.ID == req.ID {
				return loopResponse{}, s.change(job, req)
			}
		}
		return loopResponse{}, fmt.Errorf("unknown job %q", req.ID)
	default:
		return loopResponse{}, fmt.Errorf("unknown server action %q", req.Action)
	}
}

func (s *loopServer) change(job *loopJob, req loopRequest) error {
	next := *job
	switch req.Action {
	case "stop":
		switch job.State {
		case jobQueued:
			next.State, next.Detail = jobStopped, "Stopped before dispatch."
		case jobRunning:
			next.State, next.Detail = jobStopping, "Stopping runner. Inspect any agent pane it leaves open."
		case jobStopping, jobStopped:
			return nil
		default:
			return fmt.Errorf("job %s is %s", job.ID, job.State)
		}
	case "resume":
		if job.State != jobStopped && job.State != jobInterrupted && job.State != jobFailed {
			return fmt.Errorf("job %s is %s", job.ID, job.State)
		}
		// A resumed job does not take over the agents it left: it runs the
		// current item again from the GitHub state.
		if !req.Confirm || !req.Retry {
			if err := s.resumeReady(job); err != nil {
				return err
			}
		}
		next.State, next.Detail = jobQueued, ""
		// --retry allows the dispatch that --observe would skip.
		next.Spec.Options.Observe = false
	case "release":
		if !job.Hold || (job.State != jobStopped && job.State != jobFailed && job.State != jobInterrupted) {
			return fmt.Errorf("job %s does not hold the queue", job.ID)
		}
		if !req.Confirm {
			return errors.New("inspect the job log and stop any remaining agent, then use --confirmed")
		}
		// The agents were inspected, so the job no longer holds repository capacity.
		if err := releaseJobLeases(s.dir, job.ID); err != nil {
			return err
		}
		next.Hold = false
		next.Detail = "Queue released by the user. Resume with --confirmed --retry after checking the retained work."
	}
	if err := s.persist(job, next); err != nil {
		return err
	}
	if next.State == jobStopping && s.active != nil {
		s.active()
	}
	s.notify()
	return nil
}

func (s *loopServer) take(ctx context.Context) (loopJob, context.Context, context.CancelFunc, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return loopJob{}, nil, nil, err
	}
	var candidate *loopJob
	for _, job := range s.jobs {
		if job.Hold {
			if job.State != jobQueued {
				return loopJob{}, nil, nil, nil
			}
			candidate = job
		}
		if candidate == nil && job.State == jobQueued {
			candidate = job
		}
	}
	if candidate == nil {
		return loopJob{}, nil, nil, nil
	}
	next := *candidate
	next.State = jobRunning
	if err := s.persist(candidate, next); err != nil {
		return loopJob{}, nil, nil, err
	}
	run, cancel := context.WithCancel(ctx)
	s.active = cancel
	return next, run, cancel, nil
}

func (s *loopServer) finish(id string, interrupted bool, runErr error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active = nil
	for _, job := range s.jobs {
		if job.ID != id {
			continue
		}
		next := *job
		switch {
		case runErr == nil:
			next.State, next.Detail = jobDone, ""
		case job.State == jobStopping:
			next.State, next.Detail = jobStopped, "Stopped runner. Check the log and any retained pane before resuming."
		case interrupted:
			next.State, next.Detail = jobInterrupted, "Server stopped. Inspect the log and pane before resuming."
		default:
			next.State, next.Detail = jobFailed, runErr.Error()
		}
		p, err := s.progress(job)
		if err != nil {
			return err
		}
		next.Hold = next.State != jobDone && p.Phase != inputError && !job.Spec.Options.DryRun && p.Item != 0
		if next.State == jobFailed && p.Phase == loopPhaseBatchDeferred {
			next.Detail = deferredIssueBatch(p.DeferredIssues).Error()
			next.Hold = false
		}
		return s.persist(job, next)
	}
	return fmt.Errorf("missing running job %s", id)
}

func (s *loopServer) schedule(ctx context.Context) error {
	for {
		job, run, cancel, err := s.take(ctx)
		if err != nil {
			return err
		}
		if job.ID == "" {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-s.wake:
			}
			continue
		}
		err = s.run(run, job)
		cancel()
		if err := s.finish(job.ID, ctx.Err() != nil, err); err != nil {
			return err
		}
	}
}

func (s *loopServer) run(ctx context.Context, job loopJob) error {
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	log, err := os.OpenFile(loopJobPath(s.dir, job.ID, ".log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer log.Close()
	fmt.Fprintf(log, "\n%s %s %v\n", time.Now().Format(time.RFC3339), job.Spec.Kind, job.Spec.Numbers)
	parentRead, parentWrite, err := os.Pipe()
	if err != nil {
		return err
	}
	defer parentWrite.Close()
	defer parentRead.Close()
	worker := exec.CommandContext(ctx, executable, "loop-worker", s.dir, job.ID)
	worker.ExtraFiles = []*os.File{parentRead}
	worker.Dir = job.Spec.Dir
	worker.Env = append(os.Environ(), "TMUX="+job.Spec.TMUX, "TMUX_PANE="+job.Spec.TMUXPane)
	worker.Stdout, worker.Stderr = log, log
	worker.Cancel = func() error { return worker.Process.Signal(syscall.SIGTERM) }
	worker.WaitDelay = 45 * time.Second
	return worker.Run()
}

func serveLoopJobs(ctx context.Context, dir string) error {
	if err := prepareLoopDir(dir); err != nil {
		return err
	}
	lock, err := lockLoopFile(filepath.Join(dir, "server.lock"), syscall.LOCK_EX)
	if err != nil {
		return err
	}
	defer lock.Close()
	socket := filepath.Join(dir, "socket")
	if info, err := os.Lstat(socket); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return fmt.Errorf("refusing to replace non-socket %s", socket)
		}
		if err := os.Remove(socket); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	s := &loopServer{dir: dir, wake: make(chan struct{}, 1)}
	if err := s.load(); err != nil {
		return err
	}
	listener, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	defer listener.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	api := &http.Server{
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			var req loopRequest
			var result loopResponse
			if r.Method != http.MethodPost || r.URL.Path != "/" {
				result.Error = "invalid server request"
			} else if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
				result.Error = err.Error()
			} else if req.Action == "shutdown" {
				defer cancel()
			} else if response, err := s.request(req); err != nil {
				result.Error = err.Error()
			} else {
				result = response
			}
			_ = json.NewEncoder(w).Encode(result)
		}),
	}
	scheduling := make(chan error, 1)
	go func() {
		scheduling <- s.schedule(ctx)
		cancel()
	}()
	go func() {
		<-ctx.Done()
		shutdown, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		_ = api.Shutdown(shutdown)
	}()
	serveErr := api.Serve(listener)
	cancel()
	runErr := <-scheduling
	if !errors.Is(runErr, context.Canceled) {
		return runErr
	}
	if !errors.Is(serveErr, http.ErrServerClosed) {
		return serveErr
	}
	return nil
}

func loopCall(ctx context.Context, dir string, input loopRequest) (loopResponse, error) {
	body, err := json.Marshal(input)
	if err != nil {
		return loopResponse{}, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://tmux-ai/", bytes.NewReader(body))
	if err != nil {
		return loopResponse{}, err
	}
	transport := &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", filepath.Join(dir, "socket"))
		},
	}
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		return loopResponse{}, fmt.Errorf("connect to tmux-ai server (tmux-ai server start): %w", err)
	}
	defer response.Body.Close()
	var result loopResponse
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		return loopResponse{}, err
	}
	if result.Error != "" {
		return loopResponse{}, errors.New(result.Error)
	}
	return result, nil
}
