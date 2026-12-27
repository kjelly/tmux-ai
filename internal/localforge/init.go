package localforge

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/llmore/tmux-ai/internal/procgroup"
)

const storageName = "tmux-ai-forge"

type Repository struct {
	ID      string
	Base    string
	BareDir string
}

func git(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := gitOutput(ctx, dir, args...)
	return strings.TrimSuffix(out, "\n"), err
}

func gitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := gitInput(ctx, dir, "", args...)
	if err != nil {
		return "", err
	}
	return out, nil
}

func gitInput(ctx context.Context, dir, input string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	procgroup.Isolate(cmd)
	cmd.Stdin = strings.NewReader(input)
	cmd.Dir = dir
	// A caller's Git environment must never redirect writes from the private bare repo.
	for _, v := range cmd.Environ() {
		key, _, _ := strings.Cut(v, "=")
		switch key {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_INDEX_FILE", "GIT_SHALLOW_FILE":
			continue
		}
		cmd.Env = append(cmd.Env, v)
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return string(out), fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

// Init atomically publishes a complete store. A crash before rename may leave
// a private staging directory, but cannot expose half-initialized state.
func Init(ctx context.Context, dir, base string) (Repository, error) {
	common, err := git(ctx, dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return Repository{}, err
	}
	root := filepath.Join(common, storageName)
	if _, err := os.Lstat(root); errors.Is(err, os.ErrNotExist) {
		if err := initialize(ctx, dir, common, root, base); err != nil {
			return Repository{}, err
		}
	} else if err != nil {
		return Repository{}, err
	}

	db, err := openDB(ctx, root, false)
	if err != nil {
		return Repository{}, err
	}
	defer db.Close()
	repo := Repository{BareDir: filepath.Join(root, "repo.git")}
	if err := db.QueryRowContext(ctx, "SELECT id, base FROM repository WHERE singleton=1").Scan(&repo.ID, &repo.Base); err != nil {
		return Repository{}, err
	}
	if repo.Base != base {
		return Repository{}, fmt.Errorf("forge already initialized with --base %s", repo.Base)
	}
	if _, err := git(ctx, repo.BareDir, "--git-dir=.", "rev-parse", "--verify", "refs/heads/"+base+"^{commit}"); err != nil {
		return Repository{}, fmt.Errorf("verify forge base: %w", err)
	}
	return repo, nil
}

func initialize(ctx context.Context, dir, common, root, base string) error {
	ref := "refs/heads/" + base
	if _, err := git(ctx, dir, "check-ref-format", ref); err != nil || strings.HasPrefix(base, "-") {
		return fmt.Errorf("invalid --base %q: specify a local branch name", base)
	}
	oid, err := git(ctx, dir, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return fmt.Errorf("choose an existing local branch with --base or commit to %q first: %w", base, err)
	}
	format, err := git(ctx, dir, "rev-parse", "--show-object-format")
	if err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(common, "tmux-ai-forge-init-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	bare := filepath.Join(tmp, "repo.git")
	if _, err := git(ctx, tmp, "init", "--bare", "--initial-branch="+base, "--object-format="+format, bare); err != nil {
		return err
	}
	if _, err := git(ctx, bare, "fetch", "--no-tags", "--no-write-fetch-head", common, oid+":"+ref); err != nil {
		return err
	}
	db, err := openDB(ctx, tmp, true)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, "INSERT INTO repository(singleton,base) VALUES(1,?)", base)
	closeErr := db.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Rename(tmp, root); err != nil {
		// A concurrent initializer may have won. Init validates its result.
		if _, statErr := os.Stat(root); statErr != nil {
			return err
		}
	}
	return nil
}
