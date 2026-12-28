package cmd

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"regexp"
	"slices"
)

const skillReportNotice = "\n\nOptional agent self-report before publishing the task result: publish skills.json by atomic rename beside this prompt.txt as a JSON array of up to 12 project Skill names used in this task (1-64 ASCII letters, digits, dots, underscores or hyphens, starting with a letter or digit). Use [] for none. Omit paths, descriptions and private data. Skip on failure."

var skillName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
var dispatchIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// The runner owns the identity. A resumed task retains its directory, even
// when the pane or the PR version alone would be ambiguous.
type dispatchSkills struct {
	ID    string   `json:"dispatch_id"`
	Names []string `json:"agent_reported_skills"`
}

func validatedSkills(names []string) []string {
	if len(names) > 12 {
		return nil
	}
	unique := names[:0]
	for _, name := range names {
		if !skillName.MatchString(name) {
			return nil
		}
		if !slices.Contains(unique, name) {
			unique = append(unique, name)
		}
	}
	return unique
}

// Damaged optional metadata must not invalidate a receipt or review ledger.
func (s *dispatchSkills) UnmarshalJSON(data []byte) error {
	type wire dispatchSkills
	var v wire
	*s = dispatchSkills{}
	if json.Unmarshal(data, &v) == nil && dispatchIDPattern.MatchString(v.ID) {
		s.ID, s.Names = v.ID, validatedSkills(v.Names)
	}
	return nil
}

func readDispatchSkills(dir string) *dispatchSkills {
	if dir == "" {
		return nil
	}
	sum := sha256.Sum256([]byte(dir))
	s := &dispatchSkills{ID: hex.EncodeToString(sum[:16])}
	data, err := readGenericPRReport(filepath.Join(dir, "skills.json"))
	var names []string
	if err == nil && json.Unmarshal(data, &names) == nil {
		s.Names = validatedSkills(names)
	}
	return s
}

func (d *draftDispatch) withoutSkills() *draftDispatch {
	if d == nil {
		return nil
	}
	stripped := *d
	stripped.Skills = nil
	if d.Issue != nil {
		issue := *d.Issue
		issue.Skills = nil
		stripped.Issue = &issue
	}
	return &stripped
}
