package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
	"unicode"

	"github.com/llmore/tmux-ai/internal/agentsession"
	"github.com/llmore/tmux-ai/internal/tmux"
	"github.com/spf13/cobra"
)

// The task projection answers "what is each loop item doing" for a
// coordinator. It keeps no state of its own: every call rebuilds the answer
// from records the loop already saves, so a restart loses nothing and nothing
// can disagree with the loop.
//
//   - A held admission lease identifies a running foreground item.
//   - Server job records and their progress say which items are queued,
//     running, finished, stopped or failed. They are authoritative.
//   - Agent launch records (agent-sessions) list the attempts of an item and
//     their native session IDs.
//   - Draft review rounds (review-rounds.json) are the evidence for the
//     item's PR: reviewed HEAD, live base and the next action.
//   - The recorded pane is only an observation. It is trusted as the current
//     worker only while tmux still reports the identity saved with it, and its
//     screen can raise needs_input but never completes or fails a task.
const (
	taskQueued     = "queued"
	taskRunning    = "running"
	taskNeedsInput = "needs_input"
	taskBlocked    = "blocked"
	taskDone       = "done"
	taskCancelled  = "cancelled"
)

var taskStates = []string{taskQueued, taskRunning, taskNeedsInput, taskBlocked, taskDone, taskCancelled}

// Basis says what a task's state rests on.
const (
	basisJob  = "job record"
	basisPane = "pane screen (observed)"
)

// Pane statuses. Only "live" names a current worker.
const (
	taskPaneLive    = "live"
	taskPaneExited  = "exited"
	taskPaneGone    = "gone"
	taskPaneStale   = "stale"
	taskPaneUnknown = "unknown"
)

// taskPaneTimeout bounds the tmux calls made for one task's pane.
const taskPaneTimeout = 5 * time.Second

type taskPane struct {
	Socket string `json:"socket,omitempty"`
	ID     string `json:"id"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
}

type taskAttempt struct {
	ID       string    `json:"id"`
	Agent    string    `json:"agent,omitempty"`
	Phase    string    `json:"phase,omitempty"`
	Status   string    `json:"status"`
	Error    string    `json:"error,omitempty"`
	Worktree string    `json:"worktree,omitempty"`
	Sessions []string  `json:"native_sessions,omitempty"`
	Started  time.Time `json:"started_at"`
}

// taskEvidence is the saved result of the latest independent Draft review.
type taskEvidence struct {
	Round          int      `json:"round"`
	Outcome        string   `json:"outcome"`
	Head           string   `json:"head_sha,omitempty"`
	Base           string   `json:"base_sha,omitempty"`
	Reason         string   `json:"reason,omitempty"`
	Next           string   `json:"next_action,omitempty"`
	VerifiedChecks []string `json:"verified_checks,omitempty"`
	Approved       bool     `json:"draft_approved"`
}

type taskView struct {
	Source    string        `json:"source"`
	RunnerPID int           `json:"runner_pid,omitempty"`
	Agent     string        `json:"agent"`
	ID        string        `json:"id"`
	Repo      string        `json:"repo,omitempty"`
	Kind      string        `json:"kind"`
	Number    int           `json:"number"`
	Job       string        `json:"job,omitempty"`
	JobState  string        `json:"job_state,omitempty"`
	State     string        `json:"state"`
	Basis     string        `json:"basis"`
	Phase     string        `json:"phase"`
	Reason    string        `json:"reason,omitempty"`
	Next      string        `json:"next,omitempty"`
	PR        int           `json:"pr,omitempty"`
	PRURL     string        `json:"pr_url,omitempty"`
	Pane      *taskPane     `json:"pane,omitempty"`
	Attempts  []taskAttempt `json:"attempts,omitempty"`
	Evidence  *taskEvidence `json:"evidence,omitempty"`
}

type taskReport struct {
	Tasks    []taskView `json:"tasks"`
	Warnings []string   `json:"warnings,omitempty"`
}

func init() {
	rootCmd.AddCommand(newTasksCommand())
}

func newTasksCommand() *cobra.Command {
	group := loopCommand("tasks", "List foreground loop items and background jobs")
	group.PersistentPreRunE = func(*cobra.Command, []string) error { return nil }
	group.Long = `List foreground items with admission leases and all saved server job items.
No running server is needed. Use the task ID from list with tasks show.

State is one of queued, running, needs_input, blocked, done or cancelled.
A foreground runner holds its lease while running. For needs_input,
the recorded pane still has its saved identity and its screen asks a person
for a response. A pane that closed or was replaced is shown as gone or stale
and is never counted as the current worker.`

	var asJSON bool
	var states []string
	list := loopCommand("list", "List tasks with their state, reason, next step and PR")
	list.Args = cobra.NoArgs
	list.Flags().BoolVar(&asJSON, "json", false, "Print the full projection as JSON")
	list.Flags().StringSliceVar(&states, "state", nil, "Only tasks in these states ("+strings.Join(taskStates, ", ")+")")
	list.RunE = func(cmd *cobra.Command, _ []string) error {
		report, err := loadTaskReport(cmd.Context(), states)
		if err != nil {
			return err
		}
		if asJSON {
			return writeTaskJSON(cmd.OutOrStdout(), report)
		}
		return writeTaskTable(cmd.OutOrStdout(), cmd.ErrOrStderr(), report)
	}
	show := loopCommand("show TASK", "Show one task: attempts, pane and review evidence")
	show.Args = cobra.ExactArgs(1)
	show.RunE = func(cmd *cobra.Command, args []string) error {
		report, err := loadTaskReport(cmd.Context(), nil)
		if err != nil {
			return err
		}
		for _, task := range report.Tasks {
			if task.ID == args[0] {
				return writeTaskDetail(cmd.OutOrStdout(), task)
			}
		}
		return fmt.Errorf("no task %q; run tmux-ai tasks list", args[0])
	}
	group.AddCommand(list, show)
	return group
}

func loadTaskReport(ctx context.Context, states []string) (taskReport, error) {
	for _, state := range states {
		if !slices.Contains(taskStates, state) {
			return taskReport{}, fmt.Errorf("unknown state %q; use one of %s", state, strings.Join(taskStates, ", "))
		}
	}
	dir, err := loopStateDir()
	if err != nil {
		return taskReport{}, err
	}
	report, err := buildTasks(ctx, tmux.NewExecutor(), dir)
	if err != nil {
		return taskReport{}, err
	}
	if len(states) > 0 {
		report.Tasks = slices.DeleteFunc(report.Tasks, func(t taskView) bool { return !slices.Contains(states, t.State) })
	}
	return report, nil
}

func writeTaskJSON(out io.Writer, report taskReport) error {
	if report.Tasks == nil {
		report.Tasks = []taskView{}
	}
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "%s\n", data)
	return err
}

func writeTaskTable(out, errOut io.Writer, report taskReport) error {
	for _, warning := range report.Warnings {
		fmt.Fprintln(errOut, "warning:", warning)
	}
	table := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "TASK\tSOURCE\tPID\tSTATE\tREPO\tITEM\tPHASE\tAGENT\tPR\tPANE\tREASON\tNEXT")
	for _, t := range report.Tasks {
		pane := "-"
		if t.Pane != nil {
			pane = t.Pane.location()
		}
		pid := "-"
		if t.RunnerPID > 0 {
			pid = fmt.Sprint(t.RunnerPID)
		}
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\t%s #%d\t%s\t%s\t%s\t%s\t%s\t%s\n",
			t.ID, t.Source, pid, t.State, orDash(t.Repo), t.Kind, t.Number, orDash(t.Phase), orDash(t.Agent), t.prLabel(), pane, orDash(t.Reason), orDash(t.Next))
	}
	return table.Flush()
}

func (p taskPane) location() string {
	return strings.TrimSpace(p.Socket + " " + p.ID + " " + p.Status)
}

func (t taskView) prLabel() string {
	if t.PRURL == "" && t.PR != 0 {
		return fmt.Sprintf("#%d", t.PR)
	}
	return orDash(t.PRURL)
}

func orDefault(text, fallback string) string {
	if text == "" {
		return fallback
	}
	return text
}

func orDash(text string) string {
	if text == "" {
		return "-"
	}
	return text
}

func writeTaskDetail(out io.Writer, t taskView) error {
	fmt.Fprintf(out, "Task:     %s\n", t.ID)
	fmt.Fprintf(out, "Item:     %s #%d in %s\n", t.Kind, t.Number, orDash(t.Repo))
	fmt.Fprintf(out, "State:    %s (basis: %s)\n", t.State, t.Basis)
	fmt.Fprintf(out, "Source:   %s\n", t.Source)
	if t.Job != "" {
		fmt.Fprintf(out, "Owner:    job %s, %s\n", t.Job, t.JobState)
	} else {
		fmt.Fprintf(out, "Runner:   PID %d\n", t.RunnerPID)
	}
	fmt.Fprintf(out, "Agent:    %s\n", orDash(t.Agent))
	fmt.Fprintf(out, "Phase:    %s\n", orDash(t.Phase))
	fmt.Fprintf(out, "Reason:   %s\n", orDash(t.Reason))
	fmt.Fprintf(out, "Next:     %s\n", orDash(t.Next))
	fmt.Fprintf(out, "PR:       %s\n", t.prLabel())
	if t.Pane != nil {
		fmt.Fprintf(out, "Pane:     %s", t.Pane.location())
		if t.Pane.Detail != "" {
			fmt.Fprintf(out, " (%s)", t.Pane.Detail)
		}
		fmt.Fprintln(out)
	}
	if e := t.Evidence; e != nil {
		fmt.Fprintf(out, "Review:   round %d %s; HEAD %s, base %s; Draft approved: %t\n", e.Round, orDash(e.Outcome), orDash(e.Head), orDash(e.Base), e.Approved)
		if e.Reason != "" {
			fmt.Fprintf(out, "          reason: %s\n", e.Reason)
		}
		if e.Next != "" {
			fmt.Fprintf(out, "          next: %s\n", e.Next)
		}
		if len(e.VerifiedChecks) > 0 {
			fmt.Fprintf(out, "          verified checks: %s\n", strings.Join(e.VerifiedChecks, ", "))
		}
	}
	for _, a := range t.Attempts {
		fmt.Fprintf(out, "Attempt:  %s %s %s, %s", a.ID, orDash(a.Agent), orDash(a.Phase), a.Status)
		if a.Error != "" {
			fmt.Fprintf(out, ": %s", a.Error)
		}
		fmt.Fprintf(out, "\n          worktree %s; native sessions %s\n", orDash(a.Worktree), orDash(strings.Join(a.Sessions, ", ")))
	}
	return nil
}

// buildTasks rebuilds the projection from the loop state in dir. ex reaches
// the tmux servers that the saved panes belong to.
func buildTasks(ctx context.Context, ex tmux.Executor, dir string) (taskReport, error) {
	var report taskReport
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return report, nil
	}
	if err != nil {
		return report, err
	}
	var jobs []loopJob
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".job.json")
		if !ok || !validLoopID(id) {
			continue
		}
		var job loopJob
		if err := readLoopJSON(filepath.Join(dir, entry.Name()), &job); err != nil {
			report.Warnings = append(report.Warnings, fmt.Sprintf("job %s is unreadable: %v", id, err))
			continue
		}
		if job.ID != id {
			report.Warnings = append(report.Warnings, fmt.Sprintf("job record %s names job %s; skipped", id, job.ID))
			continue
		}
		jobs = append(jobs, job)
	}
	slices.SortStableFunc(jobs, func(a, b loopJob) int { return a.Created.Compare(b.Created) })

	launches, err := agentsession.List()
	if err != nil {
		report.Warnings = append(report.Warnings, fmt.Sprintf("agent launch records are unreadable, so attempts are omitted: %v", err))
	}
	serverUp, _ := taskLockHeld(filepath.Join(dir, "server.lock"))
	for _, job := range jobs {
		var progress loopProgress
		progressErr := readLoopJSON(loopJobPath(dir, job.ID, ".progress.json"), &progress)
		if errors.Is(progressErr, os.ErrNotExist) {
			progressErr = nil
		}
		if progressErr != nil {
			report.Warnings = append(report.Warnings, fmt.Sprintf("job %s has unreadable progress: %v", job.ID, progressErr))
		}
		// With no server nobody runs a job saved as running; the next server
		// start records it the same way.
		if !serverUp && (job.State == jobRunning || job.State == jobStopping) {
			job = recoverRunningJob(job, progress, progressErr)
		}
		report.Tasks = append(report.Tasks, projectJobTasks(ctx, ex, job, progress, launches)...)
	}
	report.addForegroundTasks(ctx, ex, dir, launches)
	return report, nil
}

// Probe only existing locks. Admission's normal scan can reclaim leases,
// and lockLoopFile would recreate a lock removed during a query.
func taskLockHeld(path string) (bool, error) {
	file, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer file.Close()
	err = syscall.Flock(int(file.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return true, nil
	}
	return false, err
}

func projectJobTasks(ctx context.Context, ex tmux.Executor, job loopJob, progress loopProgress, launches []*agentsession.Record) []taskView {
	if len(job.Spec.Numbers) == 0 {
		return nil
	}
	// All items share the same resume action, including those waiting behind
	// the current item. Check the Ready pane at most once per job.
	var resume string
	switch job.State {
	case jobStopped, jobInterrupted, jobFailed:
		resume = jobResumeHint(ctx, ex, &job, progress)
	}
	tasks, active := savedJobTasks(job, progress, resume)
	for i := range tasks {
		t := &tasks[i]
		if i == active && progress.Pane != "" {
			observeTaskPane(ctx, ex, t, progress)
		}
		if job.Spec.Options.Forge == "local" {
			t.Repo = "local:" + job.Spec.Options.ForgeRepoID
		} else {
			attachTaskPR(t)
		}
		for _, rec := range launches {
			if rec.JobID == job.ID && rec.Item == t.Number {
				t.Attempts = append(t.Attempts, taskAttemptOf(rec))
				if t.Pane != nil && t.Pane.Status == taskPaneLive && matchesTaskLaunch(rec, progress.Pane, progress.Identity) {
					t.Agent = rec.Agent
				}
			}
		}
		sortTaskAttempts(t)
	}
	return tasks
}

// savedJobTasks projects only the persisted batch, without probing panes or reading PR evidence.
func savedJobTasks(job loopJob, progress loopProgress, resume string) ([]taskView, int) {
	active := -1
	kind := "pr"
	if job.Spec.Kind == "issue-loop" {
		kind = "issue"
	}
	numbers := job.Spec.Numbers
	if kind == "issue" && progress.Dependencies != nil {
		numbers = slices.Concat(numbers, progress.Dependencies.Extra)
	}
	current := min(max(progress.Index, 0), len(numbers)-1)
	var tasks []taskView
	for i, number := range numbers {
		// A retry reuses the original task identity. Show its latest position.
		if len(numbers) > len(job.Spec.Numbers) && slices.Contains(numbers[i+1:], number) {
			continue
		}
		t := taskView{
			ID: fmt.Sprintf("%s/%d", job.ID, number), Repo: job.Spec.Options.Repo, Kind: kind, Number: number,
			Source: "background", Job: job.ID, JobState: job.State, Basis: basisJob,
		}
		if kind == "pr" {
			t.PR = number
		}
		result, confirmed := progress.Results[number]
		switch {
		case confirmed:
			if kind == "issue" {
				t.PR = result.PR
			}
			t.State, t.Reason, t.Phase = taskDone, result.Reason, result.Reason
			if result.Paused {
				projectPausedTask(&t, result.Reason)
			}
		case i == current:
			projectCurrentTask(&t, job, progress, resume)
		case i < current:
			projectUnconfirmedTask(&t)
		default:
			projectLaterTask(&t, job, numbers[current], resume)
		}
		if slices.Contains(progress.DeferredIssues, number) && !(i >= len(job.Spec.Numbers) && i >= current && job.State == jobRunning && progress.Phase != "issue deferred") {
			t.State, t.Reason = taskBlocked, "deferred: its remaining work is not finished"
			t.Next = "check the issue or its blockers, then run it again"
		}
		if i == current && progress.Item == number {
			active = len(tasks)
			if !confirmed {
				if kind == "issue" {
					t.PR = progress.PR
				}
				t.Phase = progress.Phase
			}
		}
		tasks = append(tasks, t)
	}
	return tasks, active
}

// projectCurrentTask sets the state of the item the job is on.
func projectCurrentTask(t *taskView, job loopJob, progress loopProgress, resume string) {
	started := progress.Item == t.Number
	phase := progress.Phase
	// The runner saves an item's admission wait before it saves the item, so
	// the wait belongs to the item the position names.
	waiting := strings.HasPrefix(phase, "admission ")
	paused := started && strings.HasPrefix(phase, "left to a person")
	switch job.State {
	case jobQueued:
		t.State, t.Reason = taskQueued, "the job is waiting for the loop server to dispatch it"
		t.Next = "tmux-ai server start, if the server is not running"
	case jobDone:
		switch {
		case paused:
			projectPausedTask(t, phase)
		case started && (phase == string(prMerged) || phase == "complete" || phase == "no PR work needed" || phase == "preview complete" || phase == "tracking issue closed"):
			t.State, t.Reason = taskDone, phase
		default:
			projectUnconfirmedTask(t)
		}
	case jobRunning, jobStopping:
		t.State = taskRunning
		switch {
		case waiting:
			t.State, t.Reason = taskQueued, "waiting for a write slot: "+strings.TrimPrefix(phase, "admission ")
		case !started:
			t.Reason = "the runner has not reported this item yet"
		case phase == "no PR work needed" || phase == "preview complete":
			t.State, t.Reason = taskDone, phase
		case paused:
			projectPausedTask(t, phase)
		default:
			t.Reason = phase
		}
		if job.State == jobStopping {
			t.Reason = strings.TrimSpace(t.Reason + " (stop requested)")
		}
	case jobStopped:
		t.State, t.Reason = taskCancelled, orDefault(job.Detail, "the job was stopped")
		t.Next = resume
	case jobInterrupted:
		t.State, t.Reason = taskBlocked, orDefault(job.Detail, "the job was interrupted")
		t.Next = resume
	case jobFailed:
		if phase == loopPhaseBatchDeferred {
			projectUnconfirmedTask(t)
			break
		}
		t.State, t.Reason = taskBlocked, orDefault(job.Detail, "the job failed")
		t.Next = "tmux-ai jobs logs " + job.ID + ", then " + resume
	default:
		t.State, t.Reason = taskBlocked, "unknown job state "+job.State
	}
}

func projectUnconfirmedTask(t *taskView) {
	t.State, t.Reason = taskBlocked, "cannot confirm the outcome from the saved job progress"
	t.Next = "check tmux-ai jobs logs " + t.Job + " and verify the item"
}

func projectPausedTask(t *taskView, phase string) {
	t.State, t.Reason = taskBlocked, phase
	t.Next = "remove the label on the PR to let the loop continue it"
}

// projectLaterTask sets the state of an item the job has not reached.
func projectLaterTask(t *taskView, job loopJob, current int, resume string) {
	switch job.State {
	case jobDone:
		projectUnconfirmedTask(t)
	case jobStopped:
		t.State, t.Reason = taskCancelled, "the job stopped before this item"
	case jobInterrupted, jobFailed:
		t.State, t.Reason = taskBlocked, fmt.Sprintf("the job stopped at item #%d", current)
		t.Next = resume
	default:
		t.State, t.Reason = taskQueued, fmt.Sprintf("waiting behind item #%d", current)
	}
}

func jobResumeHint(ctx context.Context, ex tmux.Executor, job *loopJob, progress loopProgress) string {
	ctx, cancel := context.WithTimeout(ctx, taskPaneTimeout)
	defer cancel()
	resume := "tmux-ai jobs resume " + job.ID
	if checkReadyResume(ctx, ex, job, progress) != nil {
		resume += " --confirmed --retry"
	} else if !job.Hold {
		return resume
	}
	if job.Hold {
		return "inspect the retained work, then tmux-ai jobs release " + job.ID + " --confirmed or " + resume
	}
	return "inspect the job log and any retained work, then " + resume
}

// observeTaskPane checks the pane the job saved against tmux. A running item
// whose live pane shows a request for a person becomes needs_input.
func observeTaskPane(ctx context.Context, ex tmux.Executor, t *taskView, progress loopProgress) {
	pane, screen := inspectTaskPane(ctx, ex, progress.Pane, progress.Identity, t.State == taskRunning)
	t.Pane = &pane
	if pane.Status != taskPaneLive || screen == "" {
		return
	}
	if activity, _ := inspectPRPaneScreen(screen); activity != prPaneNeedsInput {
		return
	}
	if key, row := activeInputRequest(screen, true, false); key != "" {
		t.State, t.Basis = taskNeedsInput, basisPane
		t.Reason = fmt.Sprintf("pane %s asks for a response: %q", pane.ID, humanInputExcerpt(row))
		t.Next = "respond in pane " + pane.ID + "; the loop keeps waiting"
	}
}

func humanInputExcerpt(row string) string {
	text := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, row)
	if runes := []rune(text); len(runes) > 120 {
		return string(runes[:120]) + "…"
	}
	return text
}

// inspectTaskPane reports whether the pane saved with identity is still the
// pane the job started. Pane IDs repeat after a tmux server restart, so a pane
// is current only while its server, start time and process still match. The
// screen is returned only for a live pane and only when asked for.
func inspectTaskPane(ctx context.Context, ex tmux.Executor, id, identity string, withScreen bool) (taskPane, string) {
	pane := taskPane{ID: id}
	parts := strings.Split(identity, "\t")
	if len(parts) != 3 || slices.Contains(parts, "") || id == "" {
		pane.Status, pane.Detail = taskPaneUnknown, "no identity was saved with the pane"
		return pane, ""
	}
	socket := parts[0]
	pane.Socket = socket
	ctx, cancel := context.WithTimeout(ctx, taskPaneTimeout)
	defer cancel()
	out, err := ex.ExecContext(ctx, "-S", socket, "display-message", "-p", "-t", id, loopPaneIdentity+"\t#{pane_dead}")
	if err != nil {
		if isTmuxServerAbsent(err) || strings.Contains(err.Error(), "can't find pane") {
			pane.Status, pane.Detail = taskPaneGone, "tmux no longer has this pane"
			return pane, ""
		}
		pane.Status, pane.Detail = taskPaneUnknown, err.Error()
		return pane, ""
	}
	fields := strings.Split(strings.TrimRight(out, "\n"), "\t")
	switch {
	case len(fields) != 4 || (fields[3] != "0" && fields[3] != "1"):
		pane.Status, pane.Detail = taskPaneUnknown, "tmux did not report the pane identity"
	case strings.Join(fields[:3], "\t") != identity:
		pane.Status, pane.Detail = taskPaneStale, "the pane ID now belongs to another process"
	case fields[3] == "1":
		pane.Status, pane.Detail = taskPaneExited, "the agent in the pane has exited"
	default:
		pane.Status = taskPaneLive
	}
	if pane.Status != taskPaneLive || !withScreen {
		return pane, ""
	}
	screen, err := ex.ExecContext(ctx, "-S", socket, "capture-pane", "-p", "-t", id)
	if err != nil {
		pane.Detail = "could not read the screen: " + err.Error()
		return pane, ""
	}
	return pane, screen
}

func matchesTaskLaunch(rec *agentsession.Record, pane, identity string) bool {
	return pane != "" && rec.Pane == pane && rec.TmuxSocket != "" && rec.TmuxStarted != "" &&
		strings.HasPrefix(identity, rec.TmuxSocket+"\t"+rec.TmuxStarted+"\t")
}

func sortTaskAttempts(t *taskView) {
	slices.SortFunc(t.Attempts, func(a, b taskAttempt) int { return a.Started.Compare(b.Started) })
}

func taskAttemptOf(rec *agentsession.Record) taskAttempt {
	a := taskAttempt{
		ID: rec.ID, Agent: rec.Agent, Phase: rec.Phase, Status: string(rec.Status), Error: rec.Error,
		Worktree: rec.WorkDir, Started: rec.StartedAt,
	}
	for _, s := range rec.Sessions {
		a.Sessions = append(a.Sessions, s.ID)
	}
	return a
}

// attachTaskPR sets the PR link and the saved review evidence of a task that
// has a PR number.
func attachTaskPR(t *taskView) {
	if t.PR == 0 {
		return
	}
	host, path, ok := splitTaskRepo(t.Repo)
	if !ok {
		return
	}
	t.PRURL = fmt.Sprintf("https://%s/%s/pull/%d", host, path, t.PR)
	gate, err := newDraftReadyGate(t.PRURL, t.PR)
	if err != nil {
		return
	}
	rounds, roundsErr := gate.reviewRounds()
	approval, approvalErr := gate.readApproval()
	hasRounds := roundsErr == nil && len(rounds) > 0
	approved := approvalErr == nil && approval != nil
	if !hasRounds && !approved {
		return
	}
	t.Evidence = &taskEvidence{Approved: approved}
	if !hasRounds {
		return
	}
	last := rounds[len(rounds)-1]
	t.Evidence.Round, t.Evidence.Outcome = last.Round, string(last.Outcome)
	t.Evidence.Head, t.Evidence.Base = last.Head, last.Base
	t.Evidence.Reason, t.Evidence.Next = last.Reason, last.Next
	t.Evidence.VerifiedChecks = last.VerifiedChecks
}

// splitTaskRepo splits a repository selector, HOST/OWNER/NAME or OWNER/NAME,
// the way gh reads one. A job saved without a repository has none.
func splitTaskRepo(selector string) (host, path string, ok bool) {
	parts := strings.Split(selector, "/")
	switch {
	case len(parts) == 2 && parts[0] != "" && parts[1] != "":
		return "github.com", selector, true
	case len(parts) == 3 && !slices.Contains(parts, ""):
		return parts[0], parts[1] + "/" + parts[2], true
	}
	return "", "", false
}
