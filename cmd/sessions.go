package cmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/llmore/tmux-ai/internal/agentsession"
	"github.com/llmore/tmux-ai/internal/tmux"
	"github.com/spf13/cobra"
)

var loopSessionName = regexp.MustCompile(`^(?:tmux-ai-(?:pr|issue|review)|ai-issue)-[1-9][0-9]*-([1-9][0-9]*)$`)
var sharedPRSessionName = regexp.MustCompile(`^(?:ai-pr-[1-9][0-9]*-[0-9a-f]{12}|tmux-ai-pr-[1-9][0-9]*-repo-[0-9a-f]{24})$`)

var namedLoopSession = regexp.MustCompile(`^ai-(?:pr|issue)-[1-9][0-9]*-[\p{L}\p{Nd}_-]+$`)
var repoHash = regexp.MustCompile(`^[0-9a-f]{64}$`)

const loopSessionPaneFormat = "#{session_name}\t#{session_attached}\t#{pane_dead}\t#{" + loopRunnerPaneOption + "}\t#{" + loopSessionRepoEnv + "}" +
	"\t#{session_group_list}\t#{session_group_attached}\t" + launchPanesFormat

type loopSession struct {
	name          string
	runnerPIDs    map[string]struct{}
	attached      bool
	livePane      bool
	unknownState  bool
	group         string
	details       []string
	archiveFailed bool
}

func init() {
	rootCmd.AddCommand(&cobra.Command{
		Use:         "sessions",
		Short:       "Show which loop sessions are candidates for manual cleanup",
		Args:        cobra.NoArgs,
		Annotations: map[string]string{noLLMAnnotation: "true"},
		RunE: func(cmd *cobra.Command, _ []string) error {
			ex := tmux.NewExecutor()
			raw, err := ex.ExecContext(cmd.Context(), "list-panes", "-a", "-F", loopSessionPaneFormat)
			if err != nil {
				return fmt.Errorf("list loop sessions: %w", err)
			}
			return printLoopSessions(cmd.Context(), ex, cmd.OutOrStdout(), raw, probeLoopRunner)
		},
	})
}

func printLoopSessions(ctx context.Context, ex tmux.Executor, out io.Writer, raw string, probeRunner func(int) error) error {
	sessions := make(map[string]*loopSession)
	for _, line := range strings.Split(raw, "\n") {
		fields := strings.Split(line, "\t")
		name := fields[0]
		match := loopSessionName.FindStringSubmatch(name)
		panePID := sharedPRSessionName.MatchString(name) ||
			len(fields) >= 5 && namedLoopSession.MatchString(name) && repoHash.MatchString(fields[4])
		if match == nil && !panePID {
			continue
		}
		session := sessions[name]
		if session == nil {
			session = &loopSession{name: name, runnerPIDs: make(map[string]struct{})}
			sessions[name] = session
		}
		if len(fields) == 11 {
			session.group = fields[5]
			if session.group != "" {
				clients, err := strconv.Atoi(fields[6])
				session.attached = session.attached || clients > 0
				session.unknownState = session.unknownState || err != nil || clients < 0
			}
			pid := fields[3]
			if !panePID {
				pid = match[1]
			}
			session.describePane(ctx, ex, tmuxServer{socket: fields[7], started: fields[8]}, fields[9], fields[10], fields[2], pid, probeRunner)
		} else if len(fields) < 3 || len(fields) > 5 {
			session.unknownState = true
			continue
		}
		attached, err := strconv.Atoi(fields[1])
		session.attached = session.attached || attached > 0
		session.livePane = session.livePane || fields[2] == "0"
		session.unknownState = session.unknownState || err != nil || attached < 0 ||
			(fields[2] != "0" && fields[2] != "1")
		if panePID {
			pid := ""
			if len(fields) >= 4 {
				pid = fields[3]
			}
			session.runnerPIDs[pid] = struct{}{}
		} else {
			session.runnerPIDs[match[1]] = struct{}{}
		}
	}

	if len(sessions) == 0 {
		_, err := fmt.Fprintln(out, "No loop sessions found.")
		return err
	}

	type row struct {
		name, status, reason string
	}
	rows := make([]row, 0, len(sessions))
	for _, session := range sessions {
		status, reason := session.cleanupStatus(probeRunner)
		rows = append(rows, row{session.name, status, reason})
	}
	slices.SortFunc(rows, func(a, b row) int {
		if order := cmp.Compare(a.status, b.status); order != 0 {
			return order
		}
		return cmp.Compare(a.name, b.name)
	})

	table := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "STATUS\tSESSION\tREASON")
	for _, row := range rows {
		fmt.Fprintf(table, "%s\t%s\t%s\n", row.status, row.name, row.reason)
		session := sessions[row.name]
		if session.group != "" {
			fmt.Fprintf(table, "\t\tgroup: %s\n", session.group)
		}
		for _, detail := range session.details {
			fmt.Fprintf(table, "\t\t%s\n", detail)
		}
	}
	return table.Flush()
}

func (s *loopSession) cleanupStatus(probeRunner func(int) error) (status, reason string) {
	switch {
	case s.attached:
		return "KEEP", "client attached"
	case s.archiveFailed:
		return "KEEP", "archive failed; inspect before cleanup"
	case s.livePane:
		return "KEEP", "pane process still running"
	case s.unknownState:
		return "KEEP", "pane or client state could not be verified"
	}
	unknownRunner := false
	for runnerPID := range s.runnerPIDs {
		pid, err := strconv.ParseInt(runnerPID, 10, 32)
		if err != nil || pid <= 0 {
			unknownRunner = true
			continue
		}
		err = probeRunner(int(pid))
		if err == nil {
			return "KEEP", "runner PID still exists"
		}
		unknownRunner = unknownRunner || !errors.Is(err, os.ErrProcessDone)
	}
	if unknownRunner || len(s.runnerPIDs) == 0 {
		return "KEEP", "runner PID could not be verified"
	}
	return "CANDIDATE", "all panes exited, no clients attached, runner PID gone"
}

func probeLoopRunner(pid int) error {
	process, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	defer process.Release()
	// Signal zero checks process existence without delivering a signal.
	return process.Signal(syscall.Signal(0))
}

// describePane supplements the cleanup decision. A prompt or an idle
// wrapper is never sufficient evidence to discard a live pane.
func (s *loopSession) describePane(ctx context.Context, ex tmux.Executor, server tmuxServer, pane, launch, dead, pid string, probe func(int) error) {
	detail := pane + " "
	switch dead {
	case "1":
		detail += "exited"
	case "0":
		detail += loopPaneActivity(ctx, ex, pane)
	default:
		detail += "unknown"
	}
	if n, err := strconv.ParseInt(pid, 10, 32); err == nil && n > 0 {
		switch err := probe(int(n)); {
		case err == nil:
			detail += ", runner present"
		case errors.Is(err, os.ErrProcessDone):
			detail += ", runner gone"
		default:
			detail += ", runner unknown"
		}
	}
	if launch != "" {
		rec, err := agentsession.Load(launch)
		if err != nil || server.socket == "" || server.started == "" || recordServer(rec) != server || rec.Pane != pane {
			s.unknownState = true
			detail += ", unverified launch"
		} else {
			detail += ", launch " + launch
			if rec.Status == agentsession.StatusFailed {
				s.archiveFailed = true
				detail += fmt.Sprintf("\n\t\t  archive failed: %q", rec.Error)
			}
		}
	}
	s.details = append(s.details, detail)
}

func loopPaneActivity(ctx context.Context, ex tmux.Executor, pane string) string {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	state := readPaneStateContext(ctx, ex, pane)
	if !state.Known || state.Dead {
		return "state changed or unknown"
	}
	if state.runSocket != "" {
		busy, err := state.runRequest(ctx, loopRunRequest{})
		switch {
		case err != nil:
			return "wrapper failed or unreachable"
		case busy:
			return "busy wrapper"
		default:
			return "idle wrapper"
		}
	}
	if isShellCommand(state.Command) {
		return "shell"
	}
	if !state.InMode {
		if screen, err := ex.CaptureScreenCleanContext(ctx, pane); err == nil {
			activity, _ := inspectPRPaneScreen(screen)
			switch activity {
			case prPaneWorking:
				return "agent working"
			case prPaneNeedsInput:
				return "agent needs input"
			case prPanePrompt:
				return "agent at prompt"
			}
		}
	}
	return "live, activity unknown"
}
