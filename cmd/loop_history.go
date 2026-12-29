package cmd

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

func newHistoryCommand[T interface{ write(io.Writer) error }](name, description string, read func() (loopHistory, error), summarize func(loopHistory, historyWindow) T) *cobra.Command {
	c := loopCommand(name, description)
	c.Args = cobra.NoArgs
	var since, repo, checkout string
	if name != "retro" {
		c.Flags().StringVar(&checkout, "checkout", "", "Only include tasks launched from this checkout directory")
	}
	var asJSON bool
	c.Flags().StringVar(&since, "since", "30d", "Include results within this duration (e.g. 30d or 48h)")
	c.Flags().StringVar(&repo, "repo", "", "Only include this GitHub repository (owner/name)")
	c.Flags().BoolVar(&asJSON, "json", false, "Print report as JSON")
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
		h, err := read()
		if err != nil {
			return fmt.Errorf("cannot locate local loop history")
		}
		if checkout != "" {
			path, err := filepath.Abs(checkout)
			if err != nil {
				return err
			}
			h.filterCheckout(path)
		}
		report := summarize(h, historyWindow{from, now, historyRepo(repo)})
		if asJSON {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(report)
		}
		return report.write(cmd.OutOrStdout())
	}
	return c
}

type historyWindow struct {
	from, through time.Time
	repo          string
}

func (w historyWindow) includes(at time.Time) bool {
	return !at.IsZero() && !at.Before(w.from) && !at.After(w.through)
}

func historyRepo(selector string) string {
	host, path, ok := splitTaskRepo(selector)
	if !ok {
		return ""
	}
	return strings.ToLower(host + "/" + path)
}

type historyJob struct {
	job           loopJob
	progress      loopProgress
	repo, logPath string
	updated       time.Time
}

// Keep ledger order and identity even for old rounds without a PR URL.
// Missing millisecond fields are distinct from an observed zero.
type historyRound struct {
	reviewRound
	Timing *struct {
		CIWaitMS      *int64 `json:"ci_wait_ms"`
		ReviewMS      *int64 `json:"review_ms"`
		ObservedFrom  string `json:"observed_from"`
		ReviewStarted string `json:"review_started"`
		Resumed       *bool  `json:"resumed"`
	} `json:"timing"`
	repo string
	at   time.Time
}

func (h *loopHistory) filterCheckout(path string) {
	h.foreground = slices.DeleteFunc(h.foreground, func(f foregroundItem) bool { return f.Checkout != path })
	h.jobs = slices.DeleteFunc(h.jobs, func(j historyJob) bool { return j.job.Spec.Dir != path })
	// Review ledgers have no checkout identity.
	h.ledgers = nil
	h.byCheckout = true
}

type loopHistory struct {
	foreground []foregroundItem
	byCheckout bool
	jobs       []historyJob
	ledgers    [][]historyRound
	invalid    int
}

func readLoopHistory() (loopHistory, error) {
	var h loopHistory
	server, err := loopStateDir()
	if err != nil {
		return h, err
	}
	entries, err := os.ReadDir(server)
	if err != nil && !os.IsNotExist(err) {
		h.invalid++
	}
	h.readForeground(server)
	serverUp, _ := taskLockHeld(filepath.Join(server, "server.lock"))
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".job.json")
		if !ok {
			continue
		}
		var j historyJob
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || !validLoopID(id) {
			h.invalid++
			continue
		}
		if err := readLoopJSON(filepath.Join(server, entry.Name()), &j.job); err != nil || j.job.ID != id ||
			len(j.job.Spec.Numbers) == 0 || j.job.State == "" ||
			(j.job.Spec.Kind != "issue-loop" && j.job.Spec.Kind != "pr-loop") {
			h.invalid++
			continue
		}
		if j.job.Spec.Options.DryRun {
			continue
		}
		j.repo = historyRepo(j.job.Spec.Options.Repo)
		j.logPath = loopJobPath(server, id, ".log")
		j.updated = info.ModTime()
		path := loopJobPath(server, id, ".progress.json")
		p, err := os.Lstat(path)
		if err == nil {
			if !p.Mode().IsRegular() || readLoopJSON(path, &j.progress) != nil {
				h.invalid++
				continue
			}
			if p.ModTime().After(j.updated) || j.job.State == jobRunning {
				j.updated = p.ModTime()
			}
		} else if !os.IsNotExist(err) {
			h.invalid++
			continue
		}
		// Match tasks: with no server, nobody runs a job saved as running.
		if !serverUp && (j.job.State == jobRunning || j.job.State == jobStopping) {
			j.job = recoverRunningJob(j.job, j.progress, nil)
		}
		h.jobs = append(h.jobs, j)
	}
	return h.readLedgers()
}

func (h loopHistory) readLedgers() (loopHistory, error) {
	root, err := draftReadyRoot()
	if err != nil {
		return h, err
	}
	dirs, err := os.ReadDir(root)
	if err != nil && !os.IsNotExist(err) {
		h.invalid++
	}
	for _, dir := range dirs {
		if !dir.IsDir() {
			continue
		}
		gate := draftReadyGate{dir: filepath.Join(root, dir.Name())}
		data, err := gate.reviewData()
		if err != nil {
			h.invalid++
			continue
		}
		if data == nil {
			continue
		}
		var rows []json.RawMessage
		if json.Unmarshal(data, &rows) != nil || rows == nil {
			h.invalid++
			continue
		}
		ledger := make([]historyRound, len(rows))
		for i, row := range rows {
			r := &ledger[i]
			if json.Unmarshal(row, r) != nil {
				h.invalid++
				*r = historyRound{}
				continue
			}
			normalizeReviewRound(&r.reviewRound)
			repo, _ := reviewRepoFromPRURL(r.PRURL, r.PR)
			r.repo = historyRepo(repo)
			r.at, err = time.Parse(time.RFC3339, r.Time)
			if err != nil || r.PR <= 0 || r.Outcome == "" {
				h.invalid++
				r.at = time.Time{}
				continue
			}
		}
		h.ledgers = append(h.ledgers, ledger)
	}
	return h, nil
}

func (f foregroundItem) outcome() string {
	if f.State == jobFailed && f.Reason == inputError {
		return inputError
	}
	return f.State
}

func (j historyJob) failureCategory() string {
	if j.progress.Phase == inputError {
		return inputError
	}
	return jobFailed
}

func (j historyJob) failedItem(i, active, number int) bool {
	return j.job.State == jobFailed && i == active && j.progress.Phase != loopPhaseBatchDeferred && !slices.Contains(j.progress.DeferredIssues, number)
}
