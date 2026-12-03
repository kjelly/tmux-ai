package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

type prDraftCI struct {
	dir         string
	handoff     *prDraftCIHandoff
	queryErrors int
}

type prDraftCIHandoff struct {
	Head   string   `json:"head_sha"`
	Base   string   `json:"base_sha"`
	Checks []string `json:"checks"`
}

var prCISHA = regexp.MustCompile(`^[a-f0-9]{40}$`)

func (c *prDraftCI) prompt() string {
	return " tmux-ai CI handoff: when all pre-Ready work except waiting for CI is complete, " +
		"atomically write " + strconv.Quote(filepath.Join(c.dir, "handoff.json")) +
		` as {"head_sha":"<verified pushed PR head SHA>","base_sha":"<verified live base SHA>","checks":["<workflow> / <check>"]}.` +
		" Include every check needed before Ready, using exact GitHub names (workflow / check, check name if no workflow, or status context)." +
		" After writing it, return to your input prompt. Let tmux-ai wait for those checks and resume you with the result." +
		" If there is a blocker other than waiting for CI, report it as usual."
}

func (a *managedPRAgents) clearDraftCI() {
	if a.draftCI != nil {
		if err := os.RemoveAll(a.draftCI.dir); err != nil {
			fmt.Fprintf(a.out, "Could not remove CI handoff directory %q: %v\n", a.draftCI.dir, err)
		}
		a.draftCI = nil
	}
}

func readPRDraftCIHandoff(path string) (*prDraftCIHandoff, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	const maxHandoffSize = 16 * 1024
	if !info.Mode().IsRegular() || info.Size() > maxHandoffSize {
		return nil, fmt.Errorf("invalid CI handoff file")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxHandoffSize+1))
	if err != nil {
		return nil, err
	}
	var handoff prDraftCIHandoff
	if len(data) > maxHandoffSize || json.Unmarshal(data, &handoff) != nil ||
		!prCISHA.MatchString(handoff.Head) || !prCISHA.MatchString(handoff.Base) ||
		len(handoff.Checks) == 0 || len(handoff.Checks) > 64 {
		return nil, fmt.Errorf("invalid CI handoff JSON")
	}
	seen := make(map[string]bool, len(handoff.Checks))
	for _, name := range handoff.Checks {
		if strings.TrimSpace(name) == "" || strings.IndexFunc(name, unicode.IsControl) >= 0 || seen[name] {
			return nil, fmt.Errorf("invalid or duplicate CI check name %q in handoff", name)
		}
		seen[name] = true
	}
	return &handoff, nil
}

func (a *managedPRAgents) pollDraftCI(ctx context.Context, number int) (followup string, waiting bool, err error) {
	ci := a.draftCI
	pane := a.panes[prDraft]
	state := readPaneState(a.executor, pane)
	if !state.Known || state.Dead || state.InMode || state.Command == "" || isShellCommand(state.Command) {
		return "", false, nil
	}
	if ci.handoff == nil {
		handoff, err := readPRDraftCIHandoff(filepath.Join(ci.dir, "handoff.json"))
		if err != nil || handoff == nil {
			return "", false, err
		}
		screen, err := a.executor.CaptureScreenClean(pane)
		if err != nil || !managedPRStartupReady(screen) {
			return "", false, nil
		}
		ci.handoff = handoff
		fmt.Fprintf(a.out, "PR #%d: waiting for %d CI checks at HEAD %.12s.\n", number, len(handoff.Checks), handoff.Head)
	}

	args := []string{"pr", "view", strconv.Itoa(number)}
	if a.options.Repo != "" {
		args = append(args, "--repo", a.options.Repo)
	}
	args = append(args, "--json", "number,state,isDraft,labels,headRefOid,baseRefOid,statusCheckRollup")
	data, err := runPRCheckoutCommand(ctx, "", "gh", args...)
	if err != nil {
		if ctx.Err() != nil {
			return "", true, ctx.Err()
		}
		ci.queryErrors++
		if ci.queryErrors >= 3 {
			return "", true, fmt.Errorf("query PR #%d CI failed three times: %w", number, err)
		}
		fmt.Fprintf(a.out, "PR #%d: CI query failed (%d/3): %v\n", number, ci.queryErrors, err)
		return "", true, nil
	}
	ci.queryErrors = 0
	followup, err = draftCIFollowup(data, number, ci.handoff)
	if followup != "" {
		screen, captureErr := a.executor.CaptureScreenClean(pane)
		if captureErr != nil || !managedPRStartupReady(screen) {
			return "", true, nil
		}
		fmt.Fprintf(a.out, "PR #%d: resuming draft agent. %s\n", number, followup)
	}
	return followup, true, err
}

func draftCIFollowup(data []byte, number int, handoff *prDraftCIHandoff) (string, error) {
	phase, err := parsePRPhase(data, number)
	if err != nil || phase != prDraft {
		return "", err
	}
	var view struct {
		Head   string          `json:"headRefOid"`
		Base   string          `json:"baseRefOid"`
		Checks []prCheckRollup `json:"statusCheckRollup"`
	}
	if err := json.Unmarshal(data, &view); err != nil {
		return "", err
	}
	if !prCISHA.MatchString(view.Head) || !prCISHA.MatchString(view.Base) {
		return "", fmt.Errorf("PR #%d CI response is missing valid head or base SHAs", number)
	}
	if view.Head != handoff.Head || view.Base != handoff.Base {
		return "CI handoff expired because the PR head or base changed. Refresh both revisions and revalidate before proceeding.", nil
	}

	status := make(map[string]string, len(view.Checks))
	for _, check := range view.Checks {
		name := check.label()
		if _, duplicate := status[name]; duplicate {
			status[name] = ""
			continue
		}
		status[name] = check.draftCIResult()
	}
	allPassed := true
	var failed []string
	for _, name := range handoff.Checks {
		switch status[name] {
		case "SUCCESS":
		case "":
			allPassed = false
		default:
			failed = append(failed, strconv.Quote(name)+" ("+status[name]+")")
		}
	}
	if len(failed) != 0 {
		return "CI did not pass at HEAD " + view.Head + ": " + strings.Join(failed, ", ") +
			". Investigate and repair the failed checks before attempting Ready. Hand off again only once new CI has started.", nil
	}
	if allPassed {
		return "The handed-off CI checks passed at HEAD " + view.Head + " and base " + view.Base +
			". Recheck the current PR revision and all repository Ready requirements, then mark it Ready if eligible." +
			" Do not hand off the same completed checks again.", nil
	}
	return "", nil
}

func (c prCheckRollup) draftCIResult() string {
	switch c.Typename {
	case "CheckRun":
		switch c.Conclusion {
		case "SUCCESS", "FAILURE", "TIMED_OUT", "STARTUP_FAILURE", "CANCELLED", "SKIPPED", "NEUTRAL", "ACTION_REQUIRED", "STALE":
			return c.Conclusion
		}
	case "StatusContext":
		switch c.State {
		case "SUCCESS", "ERROR", "FAILURE":
			return c.State
		}
	}
	return ""
}
