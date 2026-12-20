package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	"github.com/llmore/tmux-ai/internal/localforge"
	"github.com/spf13/cobra"
)

func localMergeCommand(asJSON *bool) *cobra.Command {
	return &cobra.Command{Use: "merge NUMBER", Short: "Merge a reviewed local PR or resume an interrupted merge", Args: cobra.ExactArgs(1), Annotations: map[string]string{noLLMAnnotation: "true"}, RunE: func(cmd *cobra.Command, args []string) error {
		backend, err := resolveBackend(cmd)
		if err != nil {
			return err
		}
		n, err := strconv.Atoi(args[0])
		if backend != "local" || err != nil || n < 1 {
			return fmt.Errorf("%w: expected --forge local and a positive PR number", localforge.ErrInput)
		}
		s, err := localforge.Open(cmd.Context(), ".")
		if err != nil {
			return err
		}
		defer s.Close()
		result, err := s.Merge(cmd.Context(), n, localMergeGate(s))
		if err != nil {
			return err
		}
		if *asJSON {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "Merged PR #%d at %s (%s)\n", n, result.Target, result.OperationID)
		return err
	}}
}

func localMergeGate(s *localforge.Store) localforge.MergeGate {
	return func(rev localforge.Revision) ([]localforge.CheckSpec, error) {
		o := prLoopOptions{Forge: "local", ForgeRepoID: s.Repo.ID}
		gate, err := o.reviewGate("", rev.PR)
		if err != nil {
			return nil, err
		}
		rounds, err := gate.reviewRounds()
		if err != nil {
			return nil, err
		}
		var latest reviewRound
		for _, r := range rounds {
			if r.PR != rev.PR || r.Round <= latest.Round {
				return nil, fmt.Errorf("invalid review history for PR #%d", rev.PR)
			}
			latest = r
		}
		if latest.Head != rev.Head || latest.Base != rev.Base || latest.Outcome != reviewPassed {
			return nil, fmt.Errorf("PR #%d needs a passing review for head %s and base %s", rev.PR, rev.Head, rev.Base)
		}
		return localCheckSpecs(s)
	}
}

func localCheckSpecs(s *localforge.Store) ([]localforge.CheckSpec, error) {
	data, err := os.ReadFile(filepath.Join(filepath.Dir(s.Repo.BareDir), "checks.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var specs []localforge.CheckSpec
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&specs); err != nil {
		return nil, err
	}
	if specs == nil || !json.Valid(data) {
		return nil, fmt.Errorf("invalid checks.json: expected an array")
	}
	return specs, nil
}
