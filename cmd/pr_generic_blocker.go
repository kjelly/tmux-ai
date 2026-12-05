package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

const genericReadyBlockerQuery = `query($url: URI!) {
  resource(url: $url) {
    ... on PullRequest {
      number state isDraft isInMergeQueue headRefOid
      labels(first: 100) { nodes { name } }
    }
  }
}`

var genericPRSHA = regexp.MustCompile(`^[a-f0-9]{40}$`)

type genericReadyBlocker struct {
	PR     int    `json:"pr"`
	Head   string `json:"head_sha"`
	Reason string `json:"reason"`
}

func (t *genericPRTask) blockerInstructions() string {
	if t.phase != prReady {
		return ""
	}
	return "\n\nIf a concrete review blocker prevents this PR from proceeding, atomically write " +
		strconv.Quote(filepath.Join(t.dir, "blocker.json")) + " as " +
		`{"pr":` + strconv.Itoa(t.number) + `,"head_sha":"<40-character reviewed PR head SHA>","reason":"<concise single-line blocker>"}.` +
		" Use this report only for a blocker that the Draft phase cannot repair." +
		" Report the blocker and return to your input prompt. Continue monitoring checks that are still running.\n"
}

func readGenericReadyBlocker(path string, number int) (*genericReadyBlocker, error) {
	data, err := readGenericPRReport(path)
	if err != nil || data == nil {
		return nil, err
	}
	var result genericReadyBlocker
	if json.Unmarshal(data, &result) != nil || result.PR != number ||
		!genericPRSHA.MatchString(result.Head) || strings.TrimSpace(result.Reason) == "" ||
		strings.IndexFunc(result.Reason, unicode.IsControl) >= 0 {
		return nil, fmt.Errorf("invalid or mismatched generic Ready blocker")
	}
	return &result, nil
}

func (t *genericPRTask) checkReadyBlocker(ctx context.Context, number int, phase prPhase, out io.Writer) error {
	if t == nil || number != t.number || phase != prReady || t.phase != prReady {
		return nil
	}
	// A current repair handoff takes precedence while GitHub catches up.
	if pending, err := t.checkReadyRepair(ctx, out); pending || err != nil {
		return err
	}
	result, err := readGenericReadyBlocker(filepath.Join(t.dir, "blocker.json"), number)
	if err != nil {
		t.warnBlocker(out, fmt.Sprintf("ignoring blocker from pane %s: %v", t.pane, err))
		return nil
	}
	if result == nil || t.staleBlocker != nil && *t.staleBlocker == *result {
		return nil
	}
	current, head, err := queryGenericPRRevision(ctx, t.url, number)
	if err != nil {
		t.warnBlocker(out, fmt.Sprintf("could not verify blocker from pane %s: %v", t.pane, err))
		return nil
	}
	if current != prReady {
		// GitHub changed phase while the agent was reporting the blocker.
		return nil
	}
	if head != result.Head {
		t.staleBlocker = result
		t.warnBlocker(out, fmt.Sprintf("ignoring blocker from pane %s for an older HEAD", t.pane))
		return nil
	}
	return fmt.Errorf("PR #%d Ready agent in pane %s reported a blocker at HEAD %.12s: %s", number, t.pane, head, result.Reason)
}

func (t *genericPRTask) warnBlocker(out io.Writer, message string) {
	if message != t.blockerWarning {
		t.blockerWarning = message
		fmt.Fprintf(out, "PR #%d: %s\n", t.number, message)
	}
}

// queryGenericPRRevision reports the PR's phase and HEAD. The phase is empty
// for a closed PR; the HEAD is set only for an open PR.
func queryGenericPRRevision(ctx context.Context, prURL string, number int) (prPhase, string, error) {
	parsed, err := url.Parse(prURL)
	if err != nil || parsed.Host == "" {
		return "", "", fmt.Errorf("invalid URL for PR #%d", number)
	}
	data, err := runPRCheckoutCommand(ctx, "", "gh", "api", "--hostname", parsed.Host, "graphql",
		"-f", "query="+genericReadyBlockerQuery, "-f", "url="+prURL)
	if err != nil {
		return "", "", err
	}
	return parseGenericPRRevision(data, number)
}

func parseGenericPRRevision(data []byte, number int) (prPhase, string, error) {
	var response struct {
		Data struct {
			Resource struct {
				Number         int
				State          string
				IsDraft        *bool
				IsInMergeQueue *bool
				HeadRefOid     string
				Labels         struct {
					Nodes []struct{ Name string }
				}
			}
		}
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return "", "", fmt.Errorf("decode PR #%d state: %w", number, err)
	}
	pr := response.Data.Resource
	if pr.Number != number {
		return "", "", fmt.Errorf("GitHub returned PR #%d, expected #%d", pr.Number, number)
	}
	switch pr.State {
	case "MERGED":
		return prMerged, "", nil
	case "CLOSED":
		return "", "", nil
	case "OPEN":
		if pr.IsDraft == nil || pr.IsInMergeQueue == nil {
			return "", "", fmt.Errorf("PR #%d state response is missing Draft or merge queue information", number)
		}
		if !genericPRSHA.MatchString(pr.HeadRefOid) {
			return "", "", fmt.Errorf("PR #%d state response is missing a valid HEAD SHA", number)
		}
		if *pr.IsDraft {
			return prDraft, pr.HeadRefOid, nil
		}
		if *pr.IsInMergeQueue {
			return prQueued, pr.HeadRefOid, nil
		}
		for _, label := range pr.Labels.Nodes {
			if strings.EqualFold(label.Name, "merge-queue") {
				return prQueued, pr.HeadRefOid, nil
			}
		}
		return prReady, pr.HeadRefOid, nil
	default:
		return "", "", fmt.Errorf("unknown GitHub PR state %q", pr.State)
	}
}
