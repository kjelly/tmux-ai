package cmd

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/llmore/tmux-ai/internal/tmuxutil"
)

// newResolver creates a tmuxutil.Resolver with loaded aliases.
func newResolver() *tmuxutil.Resolver {
	return tmuxutil.NewResolver()
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

func atomicReplaceFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmux-ai-tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	return syncDirectory(dir)
}

func syncDirectory(dir string) error {
	handle, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer handle.Close()
	return handle.Sync()
}

func lastLines(content string, count int) []string {
	lines := strings.Split(strings.TrimRight(content, "\n"), "\n")
	if count > 0 && len(lines) > count {
		lines = lines[len(lines)-count:]
	}
	return lines
}
