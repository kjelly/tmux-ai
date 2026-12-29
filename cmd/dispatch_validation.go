package cmd

import (
	"encoding/json"
	"path/filepath"
	"regexp"
)

func validationNotice(deadline string) string {
	return `

Optional agent-reported validation. ` + deadline + ` After each actual local check, atomically replace validation.json beside this prompt.txt (JSON array, up to 6 runs, 4096 bytes max). Preserve earlier run_id values. Use a fresh random 32-digit lowercase hex ID per execution. Omit reused evidence. Skip on failure or missing data. Never include credentials, raw commands or output. Do not run or skip checks for this report.
Python 3 example, call once per new execution with this prompt path, 40-digit lowercase hex HEAD and live base SHAs at execution, clean working tree boolean, exact command, target scope, toolchain/platform configuration (three strings hashed locally with SHA-256), elapsed nonnegative seconds and integer exit code.
` + validationExample
}

const validationExample = `def record(prompt, head, base, clean, command, scope, environment, seconds, exit_code):
    import hashlib, json, pathlib, secrets
    path = pathlib.Path(prompt).with_name("validation.json")
    runs = json.loads(path.read_bytes()) if path.exists() else []
    digest = lambda s: hashlib.sha256(s.encode()).hexdigest()
    runs.append(dict(run_id=secrets.token_hex(16), head_sha=head, base_sha=base, clean=clean,
                     check=digest(command), scope=digest(scope), environment=digest(environment),
                     duration_seconds=seconds, exit_code=exit_code))
    data = json.dumps(runs, separators=(",", ":")).encode()
    if len(runs) <= 6 and len(data) <= 4096:
        tmp = path.with_suffix(".tmp")
        tmp.write_bytes(data)
        tmp.replace(path)
`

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
			// Only receipts show a handoff. A launch alone may be historical.
			switch {
			case e.Source == "review-rounds" || e.Source == "active-draft" && stage == "issue_dispatch":
				e.HandoffStatus = "completed"
			case e.Source == "active-draft":
				e.HandoffStatus = "pending"
			default:
				e.HandoffStatus = "unknown"
			}
			e.ValidationStatus = "unknown"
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
				e.ValidationStatus = "reported"
				e.Validation = append(e.Validation, entry)
			}
		}
	}
}
