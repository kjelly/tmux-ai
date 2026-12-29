package cmd

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
)

// Dispatch metadata is observational. The candidate and review verdict still
// come from the verified handoff, never from these model labels.
type issueDispatch struct {
	Validation    validationReport `json:"validation,omitempty"`
	Skills        *dispatchSkills  `json:"skills,omitempty"`
	Number        int              `json:"number"`
	Model         string           `json:"model,omitempty"`
	Started       string           `json:"started"`
	Head          string           `json:"head_sha"`
	SubmittedHead string           `json:"submitted_head_sha,omitempty"`
}

type draftDispatch struct {
	Validation validationReport `json:"validation,omitempty"`
	Skills     *dispatchSkills  `json:"skills,omitempty"`
	Model      string           `json:"model,omitempty"`
	Started    string           `json:"started"`
	Head       string           `json:"head_sha"`
	Base       string           `json:"base_sha"`
	Issue      *issueDispatch   `json:"issue,omitempty"`
}

type modelStats struct {
	Issue       string `json:"issue_model"`
	Draft       string `json:"draft_model"`
	Reviewer    string `json:"reviewer_model"`
	PRs         int    `json:"prs"`
	First       int    `json:"first_reviews"`
	FirstPassed int    `json:"first_passed"`
	Passed      int    `json:"passed"`
	Rejected    int    `json:"rejected"`
	Blockers    int    `json:"blockers"`
	Escalated   int    `json:"escalated"`
}

func init() { rootCmd.AddCommand(newStatsCommand()) }

func newStatsCommand() *cobra.Command {
	var since string
	var asJSON bool
	c := &cobra.Command{
		Use: "stats", Short: "Summarize local Draft reviews by configured Issue, Draft and reviewer model",
		Args: cobra.NoArgs, Annotations: map[string]string{noLLMAnnotation: "true"},
		RunE: func(cmd *cobra.Command, _ []string) error {
			cutoff, err := statsCutoff(since, time.Now())
			if err != nil {
				return err
			}
			root, err := draftReadyRoot()
			if err != nil {
				return err
			}
			rows, err := readModelStats(root, cutoff, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if asJSON {
				return json.NewEncoder(out).Encode(rows)
			}
			if len(rows) == 0 {
				_, err = fmt.Fprintln(out, "No eligible Draft reviews in local history.")
				return err
			}
			w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "ISSUE\tDRAFT\tREVIEWER\tPRS\tFIRST PASS\tPASSED\tREJECTED\tBLOCKERS\tESCALATED")
			for _, r := range rows {
				first := "-"
				if r.First > 0 {
					first = fmt.Sprintf("%d/%d (%.1f%%)", r.FirstPassed, r.First, 100*float64(r.FirstPassed)/float64(r.First))
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s\t%d\t%d\t%d\t%d\n", r.Issue, r.Draft, r.Reviewer, r.PRs, first, r.Passed, r.Rejected, r.Blockers, r.Escalated)
			}
			return w.Flush()
		},
	}
	c.Flags().StringVar(&since, "since", "", "Only include reviews within this duration (e.g. 30d or 48h)")
	c.Flags().BoolVar(&asJSON, "json", false, "Print counts as JSON")
	return c
}

func readModelStats(root string, cutoff time.Time, warnings io.Writer) ([]modelStats, error) {
	dirs, err := os.ReadDir(root)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	groups := map[[3]string]*modelStats{}
	for _, dir := range dirs {
		if !dir.IsDir() {
			continue
		}
		gate := draftReadyGate{dir: filepath.Join(root, dir.Name())}
		rounds, err := gate.reviewRounds()
		if err != nil {
			fmt.Fprintf(warnings, "Skipping %q: %v\n", gate.dir, err)
			continue
		}
		if len(rounds) == 0 {
			continue
		}
		// A truncated ledger or a date filter must not promote a repair to
		// the PR's first review. Older verdicts count for ordering only.
		first := rounds[0].Round == 1
		seen := map[[3]string]bool{}
		for _, r := range rounds {
			if r.Outcome != reviewPassed && r.Outcome != reviewNeedsFix {
				continue
			}
			isFirst := first
			first = false
			if r.Dispatch == nil || (r.Outcome == reviewNeedsFix && !r.ReviewerRejected) {
				continue
			}
			when, err := time.Parse(time.RFC3339, r.Time)
			if err != nil || when.Before(cutoff) {
				continue
			}
			key := [3]string{"", r.Dispatch.Model, r.ReviewerModel}
			if r.Dispatch.Issue != nil {
				key[0] = r.Dispatch.Issue.Model
			}
			for i, v := range key {
				if v == "" {
					key[i] = "unknown"
				}
			}
			if groups[key] == nil {
				groups[key] = &modelStats{Issue: key[0], Draft: key[1], Reviewer: key[2]}
			}
			row := groups[key]
			if !seen[key] {
				row.PRs++
				seen[key] = true
			}
			if isFirst {
				row.First++
				if r.Outcome == reviewPassed {
					row.FirstPassed++
				}
			}
			if r.Outcome == reviewPassed {
				row.Passed++
			} else {
				row.Rejected++
				if r.Severity == reviewBlocker {
					row.Blockers++
				}
				if r.Escalated {
					row.Escalated++
				}
			}
		}
	}
	rows := make([]modelStats, 0, len(groups))
	for _, row := range groups {
		rows = append(rows, *row)
	}
	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if a.Draft != b.Draft {
			return a.Draft < b.Draft
		}
		if a.Reviewer != b.Reviewer {
			return a.Reviewer < b.Reviewer
		}
		return a.Issue < b.Issue
	})
	return rows, nil
}

func statsCutoff(since string, now time.Time) (time.Time, error) {
	var cutoff time.Time
	if since != "" {
		d, err := time.ParseDuration(since)
		if days, ok := strings.CutSuffix(since, "d"); ok {
			var n uint64
			n, err = strconv.ParseUint(days, 10, 32)
			if n > uint64(math.MaxInt64/(24*time.Hour)) {
				return time.Time{}, fmt.Errorf("invalid --since %q", since)
			}
			d = time.Duration(n) * 24 * time.Hour
		}
		if err != nil || d <= 0 {
			return time.Time{}, fmt.Errorf("invalid --since %q", since)
		}
		cutoff = now.Add(-d)
	}
	return cutoff, nil
}
