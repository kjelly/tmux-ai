package cmd

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

func newLoopStatsCommand() *cobra.Command {
	c := loopCommand("stats", "Summarize local background tasks and independent reviews offline")
	c.Args = cobra.NoArgs
	var since, repo string
	var asJSON bool
	c.Flags().StringVar(&since, "since", "30d", "Include results within this duration (e.g. 30d or 48h)")
	c.Flags().StringVar(&repo, "repo", "", "Only include this GitHub repository (owner/name)")
	c.Flags().BoolVar(&asJSON, "json", false, "Print statistics as JSON")
	c.PersistentPreRunE = func(*cobra.Command, []string) error { return nil }
	c.RunE = func(cmd *cobra.Command, _ []string) error {
		now := time.Now()
		from, err := statsCutoff(since, now)
		if err != nil {
			return err
		}
		if repo != "" && (strings.Count(repo, "/") != 1 || historyRepo(repo) == "") {
			return fmt.Errorf("expected --repo owner/name")
		}
		h, err := readLoopHistory()
		if err != nil {
			return fmt.Errorf("cannot locate local loop history")
		}
		report := summarizeLoopHistory(h, historyWindow{from, now, historyRepo(repo)})
		if asJSON {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(report)
		}
		return report.write(cmd.OutOrStdout())
	}
	return c
}

type stageStats struct {
	Samples int      `json:"samples"`
	Unknown int      `json:"unknown"`
	Median  *float64 `json:"median_seconds"`
	P90     *float64 `json:"p90_seconds"`
	values  []float64
}

func (s *stageStats) add(ms *int64) {
	if ms == nil || *ms < 0 {
		s.Unknown++
		return
	}
	s.values = append(s.values, float64(*ms)/1000)
}

func (s *stageStats) finish() {
	n := len(s.values)
	if n == 0 {
		return
	}
	slices.Sort(s.values)
	s.Samples = n
	median := (s.values[(n-1)/2] + s.values[n/2]) / 2
	p90 := s.values[(9*n-1)/10]
	s.Median, s.P90 = &median, &p90
	s.values = nil
}

type loopStats struct {
	Tasks          map[string]int         `json:"tasks"`
	Decided        int                    `json:"decided"`
	Completion     *float64               `json:"completion_rate"`
	Retries        int                    `json:"task_retries"`
	Rounds         int                    `json:"review_rounds"`
	PRs            int                    `json:"reviewed_prs"`
	VerdictRetries int                    `json:"verdict_retries"`
	UnknownJobs    int                    `json:"unknown_repo_jobs"`
	UnknownRounds  int                    `json:"unknown_repo_rounds"`
	Invalid        int                    `json:"invalid_records"`
	Stages         map[string]*stageStats `json:"stages"`
	Notes          []string               `json:"notes"`
}

var statsStages = []string{"issue", "handoff", "draft", "ci_wait", "candidate", "review", "verification", "ready"}

func summarizeLoopHistory(h loopHistory, w historyWindow) loopStats {
	s := loopStats{Tasks: map[string]int{}, Stages: map[string]*stageStats{}, Invalid: h.invalid}
	for _, name := range statsStages {
		s.Stages[name] = &stageStats{}
	}
	for _, state := range []string{taskDone, jobFailed, taskRunning, taskQueued, taskBlocked, taskCancelled, "unknown"} {
		s.Tasks[state] = 0
	}
	total := 0
	for _, j := range h.jobs {
		if !w.includes(j.updated) {
			continue
		}
		if j.repo == "" {
			s.UnknownJobs++
		}
		if w.repo != "" && w.repo != j.repo {
			continue
		}
		tasks, active := savedJobTasks(j.job, j.progress, "")
		for i, t := range tasks {
			state := t.State
			result, confirmed := j.progress.Results[t.Number]
			if confirmed && result.Reason == "" && !result.Paused {
				state = "unknown"
				s.Invalid++
			} else if !confirmed && j.job.State == jobFailed && i == active && j.progress.Phase != loopPhaseBatchDeferred && !slices.Contains(j.progress.DeferredIssues, t.Number) {
				state = jobFailed
			} else if !confirmed && j.job.State == jobDone && state == taskBlocked && !strings.HasPrefix(t.Phase, "left to a person") && !slices.Contains(j.progress.DeferredIssues, t.Number) {
				state = "unknown"
			}
			s.Tasks[state]++
			total++
		}
		s.readJobLog(j, tasks)
	}
	s.Decided = s.Tasks[taskDone] + s.Tasks[jobFailed]
	if s.Decided > 0 {
		rate := float64(s.Tasks[taskDone]) / float64(s.Decided)
		s.Completion = &rate
	}
	type prKey struct {
		repo   string
		number int
	}
	prs := map[prKey]bool{}
	for _, ledger := range h.ledgers {
		for _, r := range ledger {
			if !w.includes(r.at) {
				continue
			}
			if r.repo == "" {
				s.UnknownRounds++
			}
			if w.repo != "" && w.repo != r.repo {
				continue
			}
			if r.repo != "" {
				prs[prKey{r.repo, r.PR}] = true
			}
			s.Rounds++
			s.VerdictRetries += max(0, r.VerdictRetries)
			var ci, review *int64
			if r.Timing != nil {
				ci, review = r.Timing.CIWaitMS, r.Timing.ReviewMS
			}
			s.Stages["ci_wait"].add(ci)
			s.Stages["review"].add(review)
		}
	}
	s.PRs = len(prs)
	for _, stage := range s.Stages {
		stage.finish()
	}
	if total == 0 && s.Rounds == 0 {
		s.Notes = append(s.Notes, "No matching local history.")
	}
	if s.Decided == 0 {
		s.Notes = append(s.Notes, "No confirmed completion denominator.")
	}
	if s.Invalid > 0 {
		s.Notes = append(s.Notes, "Skipped unreadable, corrupt or incomplete records.")
	}
	s.Notes = append(s.Notes, "Tasks use background job result or progress file times (shared by batch). Foreground history is incomplete. Only done and failed decide completion.",
		"Reviews use result time independently. Unlinked reviews do not imply tasks or merges. Unknown sources are global only and excluded from distinct PRs.",
		"Retries require repeated item headings. CI wait and review use rounds. Other stages use recorded log intervals only. Missing logs and fields limit coverage.")
	return s
}

var itemHeading = regexp.MustCompile(`^\[[0-9]+/[0-9]+\] (Issue|PR) #([0-9]+)$`)
var stageLine = regexp.MustCompile(`^(Issue|PR) #([0-9]+) timing: finished (issue|handoff|draft|candidate|verification|ready) elapsed=(\S+) total=\S+$`)

func (s *loopStats) readJobLog(j historyJob, tasks []taskView) {
	info, err := os.Lstat(j.logPath)
	if os.IsNotExist(err) {
		return
	}
	if err != nil || !info.Mode().IsRegular() {
		s.Invalid++
		return
	}
	f, err := os.Open(j.logPath)
	if err != nil {
		s.Invalid++
		return
	}
	defer f.Close()
	items, prs, seen := map[int]bool{}, map[int]bool{}, map[int]bool{}
	for _, t := range tasks {
		items[t.Number] = true
		prs[t.PR] = true
	}
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		if m := itemHeading.FindStringSubmatch(line); m != nil {
			n, _ := strconv.Atoi(m[2])
			if items[n] && (m[1] == "Issue") == (j.job.Spec.Kind == "issue-loop") {
				if seen[n] {
					s.Retries++
				}
				seen[n] = true
			}
		}
		if m := stageLine.FindStringSubmatch(line); m != nil {
			n, _ := strconv.Atoi(m[2])
			if m[1] == "Issue" && (!items[n] || j.job.Spec.Kind != "issue-loop") || m[1] == "PR" && !prs[n] {
				continue
			}
			d, err := time.ParseDuration(m[4])
			if err != nil || d < 0 {
				s.Stages[m[3]].add(nil)
				continue
			}
			ms := d.Milliseconds()
			s.Stages[m[3]].add(&ms)
		}
	}
	if scanner.Err() != nil {
		s.Invalid++
	}
}

func statsValue(n *float64) string {
	if n == nil {
		return "unknown"
	}
	return strconv.FormatFloat(*n, 'f', -1, 64)
}

func (s loopStats) write(out io.Writer) error {
	var b strings.Builder
	for _, state := range slices.Sorted(maps.Keys(s.Tasks)) {
		fmt.Fprintf(&b, "%s=%d ", state, s.Tasks[state])
	}
	fmt.Fprintf(&b, "completion_rate=%s", statsValue(s.Completion))
	if s.Decided > 0 {
		fmt.Fprintf(&b, " (%d/%d)", s.Tasks[taskDone], s.Decided)
	}
	fmt.Fprintf(&b, "\ntask_retries=%d review_rounds=%d reviewed_prs=%d verdict_retries=%d\nunknown_repo_jobs=%d unknown_repo_rounds=%d invalid_records=%d\n", s.Retries, s.Rounds, s.PRs, s.VerdictRetries, s.UnknownJobs, s.UnknownRounds, s.Invalid)
	fmt.Fprintln(&b, "stage samples median_seconds p90_seconds unknown")
	for _, name := range statsStages {
		v := s.Stages[name]
		fmt.Fprintf(&b, "%s %d %s %s %d\n", name, v.Samples, statsValue(v.Median), statsValue(v.P90), v.Unknown)
	}
	for _, note := range s.Notes {
		fmt.Fprintln(&b, note)
	}
	_, err := io.WriteString(out, b.String())
	return err
}
