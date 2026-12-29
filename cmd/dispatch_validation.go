package cmd

import (
	"encoding/json"
	"path/filepath"
	"regexp"
)

const validationNotice = `

Optional local validation telemetry only. Before handing off, atomically rename validation.json beside prompt.txt (4096 bytes maximum, JSON array of up to 6 executions made in this task). For each actual run supply run_id (fresh random 32 lowercase hex digits), head_sha and base_sha (full HEAD and live base at execution), clean (boolean), check, scope and environment (each a lowercase SHA-256 hex digest of the exact command, target scope and relevant toolchain/platform configuration respectively), duration_seconds (number) and exit_code (integer). Never include credentials, command text or output. Omit reused evidence and skip if unavailable. Do not run or skip checks for this report.`

type validationKey struct {
	Head        string `json:"head_sha"`
	Base        string `json:"base_sha"`
	Check       string `json:"check"`
	Scope       string `json:"scope"`
	Environment string `json:"environment"`
}

type validationRun struct {
	validationKey
	ID      string   `json:"run_id"`
	Clean   *bool    `json:"clean"`
	Seconds *float64 `json:"duration_seconds"`
	Exit    *int     `json:"exit_code"`
}

type validationReport []validationRun

var validationSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)
var validationDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Apply the same allowlist to task files and saved history. Optional telemetry
// must never make a receipt unreadable or import an agent's trust label.
func (v *validationReport) UnmarshalJSON(data []byte) error {
	*v = nil
	var runs []validationRun
	if json.Unmarshal(data, &runs) != nil || len(runs) > 6 {
		return nil
	}
	for _, run := range runs {
		if !dispatchIDPattern.MatchString(run.ID) || run.Seconds == nil || *run.Seconds < 0 || run.Exit == nil || run.Clean == nil ||
			!validationSHA.MatchString(run.Head) || !validationSHA.MatchString(run.Base) ||
			!validationDigest.MatchString(run.Check) || !validationDigest.MatchString(run.Scope) || !validationDigest.MatchString(run.Environment) {
			continue
		}
		*v = append(*v, run)
	}
	return nil
}

func readValidation(dir string) validationReport {
	if dir == "" {
		return nil
	}
	data, err := readGenericPRReport(filepath.Join(dir, "validation.json"))
	var report validationReport
	if err != nil || json.Unmarshal(data, &report) != nil {
		return nil
	}
	return report
}

func (d *draftDispatch) withoutValidation() *draftDispatch {
	if d == nil {
		return nil
	}
	stripped := *d
	stripped.Validation = nil
	if d.Issue != nil {
		issue := *d.Issue
		issue.Validation = nil
		stripped.Issue = &issue
	}
	return &stripped
}

type timelineValidation struct {
	validationRun
	Source    string `json:"source"`
	Duplicate string `json:"possible_duplicate_of,omitempty"`
}

// The timeline has already selected one repository and PR. Prefer the
// original Issue receipt even when its timestamp is missing.
func (r *timelineReport) linkValidation() {
	seen := map[string]bool{}
	first := map[validationKey]string{}
	for _, stage := range []string{"issue_dispatch", "draft_dispatch"} {
		for i := range r.Events {
			e := &r.Events[i]
			if e.Event != stage {
				continue
			}
			for _, run := range e.runs {
				if seen[run.ID] {
					continue
				}
				seen[run.ID] = true
				entry := timelineValidation{validationRun: run, Source: "agent_reported"}
				if *run.Clean {
					entry.Duplicate = first[run.validationKey]
					if entry.Duplicate == "" {
						first[run.validationKey] = run.ID
					}
				}
				e.Validation = append(e.Validation, entry)
			}
		}
	}
}
