package cmd

import (
	"cmp"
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

	"github.com/llmore/tmux-ai/internal/tmux"
	"github.com/spf13/cobra"
)

var loopSessionName = regexp.MustCompile(`^(?:tmux-ai-(?:pr|issue|review)|ai-issue)-[1-9][0-9]*-([1-9][0-9]*)$`)
var sharedPRSessionName = regexp.MustCompile(`^(?:ai-pr-[1-9][0-9]*-[0-9a-f]{12}|tmux-ai-pr-[1-9][0-9]*-repo-[0-9a-f]{24})$`)

var namedLoopSession = regexp.MustCompile(`^ai-(?:pr|issue)-[1-9][0-9]*-[\p{L}\p{Nd}_-]+$`)
var repoHash = regexp.MustCompile(`^[0-9a-f]{64}$`)

const loopSessionPaneFormat = "#{session_name}\t#{session_attached}\t#{pane_dead}\t#{" + loopRunnerPaneOption + "}\t#{" + loopSessionRepoEnv + "}"

type loopSession struct {
	name         string
	runnerPIDs   map[string]struct{}
	attached     bool
	livePane     bool
	unknownState bool
}

func init() {
	rootCmd.AddCommand(&cobra.Command{
		Use:         "sessions",
		Short:       "Show which loop sessions are candidates for manual cleanup",
		Args:        cobra.NoArgs,
		Annotations: map[string]string{noLLMAnnotation: "true"},
		RunE: func(cmd *cobra.Command, _ []string) error {
			raw, err := tmux.NewExecutor().Exec("list-panes", "-a", "-F", loopSessionPaneFormat)
			if err != nil {
				return fmt.Errorf("list loop sessions: %w", err)
			}
			return printLoopSessions(cmd.OutOrStdout(), raw, probeLoopRunner)
		},
	})
}

func printLoopSessions(out io.Writer, raw string, probeRunner func(int) error) error {
	sessions := make(map[string]*loopSession)
	for _, line := range strings.Split(raw, "\n") {
		fields := strings.Split(line, "\t")
		name := fields[0]
		match := loopSessionName.FindStringSubmatch(name)
		panePID := sharedPRSessionName.MatchString(name) ||
			len(fields) == 5 && namedLoopSession.MatchString(name) && repoHash.MatchString(fields[4])
		if match == nil && !panePID {
			continue
		}
		session := sessions[name]
		if session == nil {
			session = &loopSession{name: name, runnerPIDs: make(map[string]struct{})}
			sessions[name] = session
		}
		if len(fields) < 3 || len(fields) > 5 {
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
	}
	return table.Flush()
}

func (s *loopSession) cleanupStatus(probeRunner func(int) error) (status, reason string) {
	switch {
	case s.attached:
		return "KEEP", "client attached"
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
