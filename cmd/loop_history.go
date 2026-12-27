package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"
)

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
		Resumed       bool   `json:"resumed"`
	} `json:"timing"`
	repo string
	at   time.Time
}

type loopHistory struct {
	jobs    []historyJob
	ledgers [][]historyRound
	invalid int
}

func readLoopHistory() (loopHistory, error) {
	var h loopHistory
	server, err := loopStateDir()
	if err != nil {
		return h, err
	}
	root, err := draftReadyRoot()
	if err != nil {
		return h, err
	}
	entries, err := os.ReadDir(server)
	if err != nil && !os.IsNotExist(err) {
		h.invalid++
	}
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
			r.at, err = time.Parse(time.RFC3339, r.Time)
			if err != nil || r.PR <= 0 || r.Outcome == "" {
				h.invalid++
				r.at = time.Time{}
				continue
			}
			repo, _ := reviewRepoFromPRURL(r.PRURL, r.PR)
			r.repo = historyRepo(repo)
		}
		h.ledgers = append(h.ledgers, ledger)
	}
	return h, nil
}
