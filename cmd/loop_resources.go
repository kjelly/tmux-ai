package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Only classify an accepted agent report. A process exit or query error
// alone says nothing about the machine's available resources. A resource name
// needs an adjacent shortage or a size comparison: paths such as /tmp/test.log
// also appear in unrelated reports.
const (
	resourceName  = `(?:/tmp(?:[^/\w]|$)|\b(?:tmpdir|tmpfs|disk|space|memory|ram)\b|空間|記憶體|内存)`
	resourceSize  = `\d[\d.,]*\s*[kmgt]i?b\b`
	resourceUnder = `(?:below|less than|<|低於|未達|不足|不到|少於)`
)

var resourceShortage = regexp.MustCompile(`(?i)no space left|\b(?:enospc|enomem|oom)\b|out of (?:disk |temporary )?(?:space|memory)\b|cannot allocate memory|` +
	`(?:insufficient|low|not enough) (?:available |free |temporary |temp |disk |tmpfs |/tmp )*(?:space|memory|ram)\b|` +
	resourceName + ` ?(?:(?:is|was) )?(?:too low|insufficient|full\b|嚴重不足|不足|不夠|已滿|耗盡)|` +
	resourceName + `.{0,64}(?:` + resourceUnder + `.{0,24}` + resourceSize + `|` + resourceSize + `.{0,24}` + resourceUnder + `)`)

func resourceBlocker(err error) string {
	var issue *issueAgentBlocker
	var pr *prAgentBlocker
	var reason string
	switch {
	case errors.As(err, &issue):
		reason = issue.reason
	case errors.As(err, &pr):
		reason = pr.reason
	}
	if resourceShortage.MatchString(reason) {
		return reason
	}
	return ""
}

func printResourceRecovery(ctx context.Context, out io.Writer, label, reason string) {
	root, err := filepath.Abs(os.TempDir())
	capacity, available, ram := "unknown", "unknown", "unknown"
	observed := time.Now().UTC().Format(time.RFC3339)
	if err == nil {
		// GNU stat reports the fundamental block size and blocks available to non-root.
		fields := strings.Fields(resourceOutput(ctx, "stat", "-f", "-c", "%S %b %a", "--", root))
		if len(fields) == 3 {
			size, e1 := strconv.ParseUint(fields[0], 10, 64)
			blocks, e2 := strconv.ParseUint(fields[1], 10, 64)
			avail, e3 := strconv.ParseUint(fields[2], 10, 64)
			if e1 == nil && e2 == nil && e3 == nil && size > 0 && avail <= blocks {
				capacity = strconv.FormatUint(size*blocks, 10)
				available = strconv.FormatUint(size*avail, 10)
			}
		}
	} else {
		root = os.TempDir()
	}
	for line := range strings.SplitSeq(resourceOutput(ctx, "free", "-b"), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 7 && fields[0] == "Mem:" {
			if _, err := strconv.ParseUint(fields[6], 10, 64); err == nil {
				ram = fields[6]
			}
		}
	}
	fmt.Fprintf(out, "%s Agent report (including any project limits): %q\nRunner observed %s (bytes): temp root %q, filesystem capacity=%s, available=%s, available RAM=%s.\n", label, reason, observed, root, capacity, available, ram)
	fmt.Fprintln(out, `Check owners and active processes first. From the temp root, inspect usage with 'timeout 10s du -x -h --max-depth=1 . 2>&1 | head -n 30'. Compare current readings with project limits before resuming.`)
}

func resourceOutput(ctx context.Context, name string, args ...string) string {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	cmd.WaitDelay = 100 * time.Millisecond
	data, err := cmd.Output()
	if err != nil {
		return ""
	}
	return string(data)
}
