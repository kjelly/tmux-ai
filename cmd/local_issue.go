package cmd

import (
	"context"
	"errors"
)

func (r *localRunner) runIssue(ctx context.Context, n int) error {
	return errors.New("local issue dispatch requires the Issue handoff runner (#175)")
}
