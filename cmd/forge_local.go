package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/llmore/tmux-ai/internal/localforge"
	"github.com/spf13/cobra"
)

func resolveBackend(cmd *cobra.Command) (string, error) {
	name, err := cmd.Flags().GetString("forge")
	if err != nil {
		return "", err
	}
	if !cmd.Flags().Changed("forge") {
		name, err = localforge.Backend(cmd.Context(), ".")
		if err != nil {
			return "", err
		}
		if name == "" {
			return "github", nil
		}
	}
	if name != "github" && name != "local" {
		return "", fmt.Errorf("invalid forge %q: choose github or local", name)
	}
	return name, nil
}

// Only expose read capabilities until the local dispatch and merge paths
// exist. In particular, no unsupported method can fall through to gh.
type localPreview struct{ store *localforge.Store }

var _ repositoryForge = localPreview{}

func (localPreview) name() string { return "local" }

func (localPreview) validateSelector(selector string) error {
	if selector != "" {
		return errors.New("remove --repo for --forge local; run in the target worktree")
	}
	return nil
}

func (p localPreview) repository(_ context.Context, selector string) (issueLoopRepository, error) {
	r := issueLoopRepository{ID: p.store.Repo.ID, backend: p.name(), path: "local:" + p.store.Repo.ID}
	r.Default.Name = p.store.Repo.Base
	return r, p.validateSelector(selector)
}

func (p localPreview) list(ctx context.Context, kind, repo string) ([]loopItem, error) {
	if err := p.validateSelector(repo); err != nil {
		return nil, err
	}
	rows, err := p.store.List(ctx, strings.ToLower(kind), "open")
	if err != nil {
		return nil, err
	}
	rows = rows[:min(100, len(rows))]
	items := make([]loopItem, 0, len(rows))
	for _, r := range rows {
		items = append(items, loopItem{Number: r.Number, Title: r.Title})
	}
	return items, nil
}

func localLoopCommand(cmd *cobra.Command, o prLoopOptions, kind string, numbers []int, background bool) error {
	for _, flag := range []string{"repo", "wait-draft-ci", "ready-to-merge-label", "recommend-close-label", "needs-human-label"} {
		if cmd.Flags().Changed(flag) {
			return fmt.Errorf("--%s is GitHub-only; remove it for --forge local", flag)
		}
	}
	if !o.DryRun {
		return errLocalDispatch
	}
	ctx := cmd.Context()
	s, err := localforge.OpenPreview(ctx, ".")
	if err != nil {
		return err
	}
	defer s.Close()
	p := localPreview{s}
	repo, err := p.repository(ctx, o.Repo)
	if err != nil {
		return err
	}
	if len(numbers) == 0 {
		numbers, err = selectForgeNumbers(ctx, p, kind, "", cmd.ErrOrStderr(), pickLoopItems)
		if err != nil || len(numbers) == 0 {
			return err
		}
	}
	o.Forge, o.ForgeRepoID, o.Repo = p.name(), repo.ID, repo.selector()
	if background {
		return submitLoopJob(ctx, cmd.OutOrStdout(), cmd.Name(), o, numbers, "")
	}
	return p.run(ctx, cmd.OutOrStdout(), o, numbers, kind == "Issue")
}

var errLocalDispatch = errors.New("local agent dispatch is not available yet; use --forge local --dry-run")

func (p localPreview) run(ctx context.Context, out io.Writer, o prLoopOptions, numbers []int, issues bool) error {
	if !o.DryRun {
		return errLocalDispatch
	}
	if o.ForgeRepoID != p.store.Repo.ID {
		return errors.New("saved local repository identity changed")
	}
	kind := "pr"
	if issues {
		kind = "issue"
	}
	for i, n := range numbers {
		r, err := p.store.Apply(ctx, localforge.Request{Kind: kind, Action: "view", Number: n}, "")
		if err != nil {
			return err
		}
		target := fmt.Sprintf("%s #%d (%s)", kind, n, r.State)
		if issues && r.State == "open" {
			linked, err := p.store.ResolvePR(ctx, n)
			switch {
			case err == nil:
				r = linked
				target += fmt.Sprintf(" -> pr #%d (%s)", r.Number, r.State)
			case !errors.Is(err, localforge.ErrMissing):
				return err
			case i == 0 && o.Observe:
				return fmt.Errorf("--observe requires an existing open PR for issue #%d", n)
			}
		}
		next := "no action"
		pr := 0
		if r.Kind == "pr" {
			pr = r.Number
			target += fmt.Sprintf(" head=%s", r.HeadOID)
			if r.State == "draft" || r.State == "ready" {
				if err := p.store.VerifyHead(ctx, r); err != nil {
					return err
				}
			}
		}
		switch r.State {
		case "open":
			next = "implement and create Draft PR"
		case "draft":
			next = "review Draft"
		case "ready":
			next = "review Ready PR for merge"
		}
		if i == 0 && o.Observe && pr != 0 && (r.State == "draft" || r.State == "ready") {
			next = "observe existing PR"
		}
		if _, err := fmt.Fprintf(out, "[local %s] %s: %s\n", p.store.Repo.ID, target, next); err != nil {
			return err
		}
		if progress := o.jobProgress; progress != nil {
			progress.Index, progress.Item, progress.PR, progress.Phase = o.jobStartIndex+i, n, pr, "preview complete"
			if err := o.saveJobProgress(); err != nil {
				return err
			}
		}
	}
	return nil
}
