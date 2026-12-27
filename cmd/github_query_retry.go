package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"
)

type githubQueryFailure int

const (
	githubOtherFailure githubQueryFailure = iota
	githubNetworkFailure
	githubPermanentFailure
)

// Only classify read-only polls. A failed write may already have taken effect.
func classifyGitHubQuery(err error) (githubQueryFailure, string) {
	var query *prQueryError
	if errors.As(err, &query) {
		err = query.error
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return githubNetworkFailure, err.Error()
	}
	// gh runs out of process. Inspect stderr, never the command arguments
	// (which may include an entire GraphQL query).
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return githubOtherFailure, ""
	}
	msg := strings.TrimSpace(string(exit.Stderr))
	lower := strings.ToLower(msg)
	for _, marker := range []string{
		"http 401", "http 403", "http 404", "bad credentials", "authentication failed",
		"resource not accessible", "permission denied", "gh auth login", "unauthorized", "forbidden",
	} {
		if strings.Contains(lower, marker) {
			return githubPermanentFailure, ""
		}
	}
	if strings.Contains(lower, "error connecting to ") && strings.Contains(lower, "check your internet connection") {
		return githubNetworkFailure, msg
	}
	// Git adds its own summary around the transport error.
	if strings.HasPrefix(lower, "fatal: unable to access ") {
		for _, marker := range []string{"could not resolve host", "failed to connect to ", "connection timed out", "connection reset by peer"} {
			if strings.Contains(lower, marker) {
				return githubNetworkFailure, msg
			}
		}
	}
	if strings.HasPrefix(lower, "ssh: ") {
		lower, _, _ = strings.Cut(lower, "\n")
		lower = strings.TrimSpace(lower)
	}
	for _, suffix := range []string{
		": no route to host", ": network is unreachable", ": connection refused",
		": connection timed out", ": connection reset by peer", ": broken pipe", ": i/o timeout",
		": temporary failure in name resolution", ": no such host", ": server misbehaving",
		": tls handshake timeout", ": context deadline exceeded", ": eof", ": unexpected eof",
	} {
		if strings.HasSuffix(lower, suffix) {
			return githubNetworkFailure, msg
		}
	}
	return githubOtherFailure, ""
}

func nextGitHubRetry(previous, interval time.Duration) time.Duration {
	if previous == 0 {
		return interval
	}
	if previous >= time.Minute {
		return previous
	}
	return min(2*previous, time.Minute)
}

// Only use this for reads. After an ambiguous write, reconcile state separately.
func retryGitHubRead[T any](ctx context.Context, out io.Writer, label string, interval time.Duration, read func() (T, error)) (T, error) {
	var zero T
	var delay time.Duration
	for {
		status, err := read()
		if err == nil {
			return status, nil
		}
		if ctx.Err() != nil {
			return zero, ctx.Err()
		}
		kind, reason := classifyGitHubQuery(err)
		if kind != githubNetworkFailure {
			return zero, err
		}
		delay = nextGitHubRetry(delay, interval)
		fmt.Fprintf(out, "%s: %s; retrying in %s.\n", label, reason, delay)
		if err := waitUntilStop(ctx, delay); err != nil {
			return zero, err
		}
	}
}
