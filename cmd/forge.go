package cmd

import (
	"fmt"

	"github.com/llmore/tmux-ai/internal/localforge"
	"github.com/spf13/cobra"
)

func init() {
	forge := &cobra.Command{Use: "forge", Short: "Manage local repository storage"}
	var base string
	initialize := &cobra.Command{
		Use: "init", Short: "Initialize local forge storage from a committed branch", Args: cobra.NoArgs,
		Annotations: map[string]string{noLLMAnnotation: "true"},
		RunE: func(cmd *cobra.Command, _ []string) error {
			repo, err := localforge.Init(cmd.Context(), ".", base)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Local forge %s\nBase: %s\nBare repository: %s\n", repo.ID, repo.Base, repo.BareDir)
			return err
		},
	}
	initialize.Flags().StringVar(&base, "base", "main", "Local branch to use as the initial base")
	forge.AddCommand(initialize)
	rootCmd.AddCommand(forge)
}
