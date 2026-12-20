package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

type deferredTrackingIssue struct{ reason string }

func (e deferredTrackingIssue) Error() string { return e.reason }

type deferredIssueBatch []int

func (e deferredIssueBatch) Error() string {
	refs := make([]string, 0, len(e))
	for _, number := range e {
		refs = append(refs, fmt.Sprintf("#%d", number))
	}
	return "tracking issues deferred: " + strings.Join(refs, ", ") + "; run them again after checking their acceptance criteria"
}

func (l *issueLoop) deferTrackingIssue(ctx context.Context, number int, hasChildren bool) error {
	var open []string
	for _, relation := range []struct{ endpoint, description string }{
		{"sub_issues", "open sub-issues"},
		{"dependencies/blocked_by", "open blocking issues"},
	} {
		if relation.endpoint == "sub_issues" && !hasChildren {
			continue
		}
		urls, err := l.openTrackingRelations(ctx, number, relation.endpoint)
		if err != nil {
			return err
		}
		if len(urls) > 0 {
			open = append(open, relation.description+": "+strings.Join(urls, ", "))
		}
	}
	if len(open) == 0 {
		return deferredTrackingIssue{reason: "review the tracking issue's acceptance criteria before closing it"}
	}
	return deferredTrackingIssue{reason: strings.Join(open, "; ")}
}

func (l *issueLoop) openTrackingRelations(ctx context.Context, number int, relation string) ([]string, error) {
	return forgeFor(ctx).relations(ctx, l.repo, number, relation)
}

func (githubForge) relations(ctx context.Context, repo issueLoopRepository, number int, relation string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, issueLoopQueryTimeout)
	defer cancel()
	endpoint := fmt.Sprintf("repos/%s/issues/%d/%s?per_page=100", repo.path, number, relation)
	data, err := runPRCheckoutCommand(ctx, "", "gh", "api", "--hostname", repo.host, "--paginate", endpoint)
	if err != nil {
		return nil, fmt.Errorf("read %s for tracking issue #%d: %w", relation, number, err)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	var urls []string
	for pageNumber := 1; ; pageNumber++ {
		var page []struct {
			State string
			URL   string `json:"html_url"`
		}
		err := decoder.Decode(&page)
		if errors.Is(err, io.EOF) && pageNumber > 1 {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("decode %s for tracking issue #%d: %w", relation, number, err)
		}
		if page == nil {
			return nil, fmt.Errorf("missing %s list for tracking issue #%d", relation, number)
		}
		for _, issue := range page {
			switch {
			case issue.State == "closed":
			case issue.State == "open" && issue.URL != "":
				urls = append(urls, issue.URL)
			default:
				return nil, fmt.Errorf("incomplete %s entry for tracking issue #%d", relation, number)
			}
		}
	}
	return urls, nil
}
