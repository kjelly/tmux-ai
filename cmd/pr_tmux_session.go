package cmd

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"
)

const loopRunnerPaneOption = "@tmux-ai-runner-pid"

const loopSessionRepoEnv = "TMUX_AI_REPO_HASH"
const prSessionFormat = "#{session_id}\t#{session_name}\t#{" + loopSessionRepoEnv + "}"

type prSessionTarget struct {
	name, id, hash string
	prefix, slug   string
	legacyName     string
	shared         bool
}

func prSessionIdentity(prURL string, number int) (prSessionTarget, error) {
	repo, err := reviewRepoFromPRURL(prURL, number)
	if err != nil {
		return prSessionTarget{}, err
	}
	target := loopSessionTarget("pr", number, repo)
	// Preserve the old identity calculation so sessions survive an upgrade.
	legacyHash := sha256.Sum256([]byte(strings.ToLower(repo)))
	target.legacyName = fmt.Sprintf("tmux-ai-pr-%d-repo-%x", number, legacyHash[:12])
	target.shared = true
	return target, nil
}

func loopSessionTarget(kind string, number int, repo string) prSessionTarget {
	repo = strings.TrimPrefix(strings.ToLower(repo), "github.com/")
	// The launch directory stays meaningful even with --isolated-checkout.
	dir, _ := os.Getwd()
	slug := prSessionSlug(dir, repo)
	prefix := fmt.Sprintf("ai-%s-%d-", kind, number)
	return prSessionTarget{
		name: prefix + slug, prefix: prefix, slug: slug,
		hash: fmt.Sprintf("%x", sha256.Sum256([]byte(repo))),
	}
}

func prSessionSlug(dir, repo string) string {
	name := filepath.Base(dir)
	if name == "." || name == string(filepath.Separator) {
		name = filepath.Base(repo)
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, name)
}

// Search all numbered alternatives before taking a free name. The original
// name may have become available while another runner still uses a suffix.
func (a *managedPRAgents) findLoopSession(ctx context.Context, base prSessionTarget) (prSessionTarget, error) {
	raw, err := a.executor.ExecContext(ctx, "list-sessions", "-F", prSessionFormat)
	if err != nil {
		if isTmuxServerAbsent(err) {
			return base, nil
		}
		return base, err
	}
	used := make(map[string]bool)
	for _, line := range strings.Split(raw, "\n") {
		id, rest, _ := strings.Cut(line, "\t")
		name, hash, ok := strings.Cut(rest, "\t")
		if !ok || !strings.HasPrefix(id, "$") {
			continue
		}
		used[name] = true
		if base.shared && (name == base.legacyName || strings.HasPrefix(name, base.prefix) && hash == base.hash) {
			base.id, base.name = id, name
			return base, nil
		}
	}
	for i := 2; used[base.name]; i++ {
		base.name = fmt.Sprintf("%s%d-%s", base.prefix, i, base.slug)
	}
	return base, nil
}

const retryPRSessionDiscovery = "retry-pr-session-discovery"

// Recheck PR identity inside the server command queue before publishing a PR
// session. The hash must already be set when the PR name becomes visible, since
// an after-new-session or after-rename-session hook can yield to another client.
func (a *managedPRAgents) publishPRSession(ctx context.Context, target prSessionTarget, commands ...[]string) (string, error) {
	parts := make([]string, len(commands))
	for i, args := range commands {
		for j, arg := range args {
			args[j] = shellQuote(arg)
		}
		parts[i] = strings.Join(args, " ")
	}
	legacy := "#{==:" + target.legacyName + ",#{session_name}}"
	current := "#{&&:#{m:" + target.prefix + "*,#{session_name}},#{==:" +
		target.hash + ",#{" + loopSessionRepoEnv + "}}}"
	condition := "#{S:#{?#{||:" + legacy + "," + current + "},1,}}"
	return a.executor.ExecContext(ctx, "start-server", ";", "if-shell", "-F", condition,
		"display-message -p "+retryPRSessionDiscovery, strings.Join(parts, "; "))
}

// A concurrent creator retries discovery and joins only a verified session ID.
func (a *managedPRAgents) startSessionWindow(ctx context.Context, target *prSessionTarget, window, dir, issueSession string, command ...string) (string, error) {
	const format = "#{session_id} #{pane_id}"
	base := *target
	for attempt := 0; attempt < 3; attempt++ {
		if base.hash != "" {
			found, err := a.findLoopSession(ctx, base)
			if err != nil {
				return "", err
			}
			*target = found
		}
		// Preserve attached clients when the Issue session can take the PR name.
		if target.id == "" && issueSession != "" {
			output, err := a.publishPRSession(ctx, *target,
				[]string{"set-environment", "-t", issueSession, loopSessionRepoEnv, target.hash},
				[]string{"rename-session", "-t", issueSession, target.name})
			if err == nil && strings.TrimSpace(output) == retryPRSessionDiscovery {
				continue
			}
			if err != nil {
				if ctx.Err() == nil && strings.Contains(err.Error(), "duplicate session: "+target.name) {
					continue
				}
				return "", err
			}
			target.id = issueSession
		}
		if target.id != "" {
			join := append([]string{"new-window", "-d", "-P", "-F", format, "-t", target.id + ":", "-n", window, "-c", dir, "--"}, command...)
			output, err := a.executor.ExecContext(ctx, join...)
			if err != nil && ctx.Err() == nil && (strings.Contains(err.Error(), "can't find session") || isTmuxServerAbsent(err)) {
				continue
			}
			return output, err
		}
		create := []string{"new-session", "-d", "-P", "-F", format, "-s", target.name, "-n", window, "-c", dir}
		if base.hash != "" {
			create = append(create, "-e", loopSessionRepoEnv+"="+base.hash)
		}
		create = append(append(create, "--"), command...)
		var output string
		var err error
		if target.shared {
			output, err = a.publishPRSession(ctx, *target, create)
			if err == nil && strings.TrimSpace(output) == retryPRSessionDiscovery {
				continue
			}
		} else {
			output, err = a.executor.ExecContext(ctx, create...)
		}
		if err == nil || base.hash == "" || ctx.Err() != nil || !strings.Contains(err.Error(), "duplicate session: "+target.name) {
			return output, err
		}
	}
	return "", fmt.Errorf("tmux session %s kept changing during launch", target.name)
}

func tmuxSessionPaneIDs(output string) (session, pane string, err error) {
	ids := strings.Fields(output)
	if len(ids) != 2 || !strings.HasPrefix(ids[0], "$") || !strings.HasPrefix(ids[1], "%") {
		return "", "", fmt.Errorf("unexpected tmux session and pane IDs: %q", output)
	}
	return ids[0], ids[1], nil
}

func (a *managedPRAgents) markLoopRunner(ctx context.Context, pane string) error {
	_, err := a.executor.ExecContext(ctx, "set-option", "-p", "-t", pane, loopRunnerPaneOption, strconv.Itoa(os.Getpid()))
	return err
}

// Keep new-window detached unless the selected window belongs to a finished
// runner. A print helper can outlive its runner, even while a child is busy.
func (a *managedPRAgents) focusReplacement(ctx context.Context, pane string) {
	const identity = "#{pane_id} #{pane_pid} #{" + loopRunnerPaneOption + "} #{window_panes} #{pane_in_mode}"
	target := a.session + ":"
	out, err := a.executor.ExecContext(ctx, "display-message", "-p", "-t", target, identity+"\t"+paneStateFormat)
	if err != nil {
		return
	}
	prev, raw, ok := strings.Cut(out, "\t")
	fields := strings.Fields(prev)
	if !ok || len(fields) != 5 || fields[0] == pane || fields[3] != "1" || fields[4] != "0" {
		return
	}
	pid, err := strconv.Atoi(fields[2])
	if err != nil || pid <= 0 || !errors.Is(probeLoopRunner(pid), os.ErrProcessDone) {
		return
	}
	state := parsePaneState(raw)
	if !state.Known {
		return
	}
	if !state.Dead {
		if state.runSocket == "" {
			return
		}
		if busy, err := state.runRequest(ctx, loopRunRequest{}); err != nil || busy {
			return
		}
	}
	window, err := a.executor.ExecContext(ctx, "display-message", "-p", "-t", pane, "#{window_id}")
	if err != nil {
		return
	}
	// Recheck selection and ownership in tmux after the socket query. Focus
	// is optional and a concurrent window change must not fail the launch.
	_, _ = a.executor.ExecContext(ctx, "if-shell", "-F", "-t", target,
		"#{==:"+identity+","+prev+"}", "select-window -t "+shellQuote(target+strings.TrimSpace(window)))
}

// holdPRSession keeps a session open across a handoff where the outgoing
// agent can close before the first PR agent starts. An Issue session can take
// the canonical name if another runner has not already claimed it.
func (a *managedPRAgents) holdPRSession(ctx context.Context, prURL string, number int, issueSession string) error {
	if a.session != "" {
		return nil
	}
	if a.options.verifyJobTargets != nil {
		if err := a.options.verifyJobTargets(ctx); err != nil {
			return err
		}
	}
	target, err := a.options.sessionTarget("pr", prURL, number)
	if err != nil {
		return err
	}
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	// A private, uniquely named window also gives cancellation cleanup a
	// precise target if tmux creates it before returning its pane ID.
	window, err := prLaunchWindowName()
	if err != nil {
		return err
	}
	command := fmt.Sprintf("while kill -0 %d 2>/dev/null; do sleep 1; done", os.Getpid())
	output, err := a.startSessionWindow(ctx, &target, window, dir, issueSession, "/bin/sh", "-c", command)
	if err != nil {
		if ctx.Err() != nil {
			a.removeInterruptedLaunch(ctx, target.name, window)
		}
		return fmt.Errorf("hold PR #%d tmux session: %w", number, err)
	}
	session, pane, err := tmuxSessionPaneIDs(output)
	if err != nil {
		a.removeInterruptedLaunch(ctx, target.name, window)
		return err
	}
	a.prURL, a.session, a.sessionAnchor = prURL, session, pane
	a.sessionName = target.name
	if err := a.markLoopRunner(ctx, pane); err != nil {
		return errors.Join(err, a.releasePRSessionHold(ctx))
	}
	if _, err := a.executor.ExecContext(ctx, "rename-window", "-t", pane, "handoff"); err != nil {
		return errors.Join(err, a.releasePRSessionHold(ctx))
	}
	fmt.Fprintf(a.out, "PR #%d tmux session: %s\n", number, target.name)
	return nil
}

func (a *managedPRAgents) releasePRSessionHold(ctx context.Context) error {
	if a.sessionAnchor == "" {
		return nil
	}
	pane := a.sessionAnchor
	if err := killPRPane(ctx, a.executor, pane); err != nil && !strings.Contains(err.Error(), "can't find pane") && !isTmuxServerAbsent(err) {
		return fmt.Errorf("close PR handoff pane %s: %w", pane, err)
	}
	a.sessionAnchor = ""
	return nil
}

func (a *managedPRAgents) handoffIssueAgentToPRSession(ctx context.Context, pr *managedPRAgents, prURL string, number int) error {
	if err := pr.holdPRSession(ctx, prURL, number, a.session); err != nil {
		return err
	}
	pane := a.activePane
	var err error
	if a.session == pr.session {
		err = pr.markLoopRunner(ctx, pane)
	} else {
		err = pr.moveManagedAgentWindow(ctx, pane)
	}
	if err != nil {
		return fmt.Errorf("hand off issue agent pane %s to PR #%d session: %w", pane, number, err)
	}
	a.session, a.sessionName = pr.session, pr.sessionName
	if rec := a.launches[pane]; rec != nil {
		rec.TmuxSession = pr.sessionName
		if err := rec.Save(); err != nil {
			return fmt.Errorf("save moved issue agent pane %s: %w", pane, err)
		}
	}
	return nil
}

func (a *managedPRAgents) moveManagedAgentWindow(ctx context.Context, pane string) error {
	output, err := a.executor.ExecContext(ctx, "display-message", "-p", "-t", pane, "#{window_id} #{window_panes}")
	if err != nil {
		return err
	}
	fields := strings.Fields(output)
	if len(fields) != 2 || !strings.HasPrefix(fields[0], "@") {
		return fmt.Errorf("unexpected window for agent pane %s: %q", pane, output)
	}
	if err := a.markLoopRunner(ctx, pane); err != nil {
		return err
	}
	if fields[1] == "1" {
		_, err = a.executor.ExecContext(ctx, "move-window", "-d", "-s", fields[0], "-t", a.session+":")
	} else {
		// A user may have split the window since the agent started.
		_, err = a.executor.ExecContext(ctx, "break-pane", "-d", "-s", pane, "-t", a.session+":")
	}
	return err
}

func (a *managedPRAgents) adoptPRSession(ctx context.Context, prURL string, number int, pane string) error {
	target, err := a.options.sessionTarget("pr", prURL, number)
	if err != nil {
		return err
	}
	a.prURL = prURL
	target, err = a.findLoopSession(ctx, target)
	if err != nil {
		return err
	}
	if target.id != "" {
		// Membership is checked in the canonical session: with grouped sessions a
		// pane's own session lookup can name a sibling while the pane is already here.
		if output, err := a.executor.ExecContext(ctx, "list-panes", "-s", "-t", target.id, "-F", "#{session_id} #{pane_id}"); err == nil {
			for _, line := range strings.Split(output, "\n") {
				if id, p, ok := strings.Cut(strings.TrimSpace(line), " "); ok && p == pane && strings.HasPrefix(id, "$") {
					a.session, a.sessionName = id, target.name
					return a.markLoopRunner(ctx, pane)
				}
			}
		}
	}
	if err := a.holdPRSession(ctx, prURL, number, ""); err != nil {
		return err
	}
	return a.moveManagedAgentWindow(ctx, pane)
}

// Legacy GitHub sessions are keyed by canonical URL. Other backends use
// opaque IDs, which must not be lowercased or parsed as remote URLs.
func (o prLoopOptions) sessionTarget(kind, ref string, number int) (prSessionTarget, error) {
	if o.Forge == "" || o.Forge == "github" {
		if kind == "pr" {
			return prSessionIdentity(ref, number)
		}
		return loopSessionTarget(kind, number, o.Repo), nil
	}
	if o.ForgeRepoID == "" {
		return prSessionTarget{}, errors.New("missing forge repository identity")
	}
	target := loopSessionTarget(kind, number, o.Repo)
	target.hash = fmt.Sprintf("%x", sha256.Sum256([]byte(o.workKey(kind, number))))
	target.shared = kind == "pr"
	return target, nil
}

func (o prLoopOptions) workKey(kind string, number int) string {
	return fmt.Sprintf("%s\x00%s\x00%s\x00%d", o.Forge, o.ForgeRepoID, kind, number)
}
