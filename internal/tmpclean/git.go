package tmpclean

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// checkItemGits verifies every .git file or directory under itemPath.
// Returns an empty string when safe to remove, or the reason the first failing repo blocks removal.
func checkItemGits(ctx context.Context, itemPath string, gits []string) string {
	for _, rel := range topLevelGits(gits) {
		if reason := checkOneGit(ctx, itemPath, rel); reason != "" {
			return reason
		}
	}
	return ""
}

// topLevelGits filters out any .git entries nested inside another .git directory.
func topLevelGits(gits []string) []string {
	var out []string
	for _, rel := range gits {
		clean := filepath.Clean(rel)
		parent := filepath.Dir(clean)
		if parent != "." {
			parts := strings.Split(parent, string(filepath.Separator))
			if slices.Contains(parts, ".git") {
				continue
			}
		}
		out = append(out, clean)
	}
	return out
}

func checkOneGit(ctx context.Context, itemPath, rel string) string {
	dotGit := filepath.Join(itemPath, rel)
	repoDir := filepath.Dir(dotGit)

	info, err := os.Lstat(dotGit)
	if err != nil {
		return fmt.Sprintf("git (%s): cannot inspect: %v", rel, err)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return fmt.Sprintf("git (%s): symlink .git", rel)
	}
	isFile := info.Mode().IsRegular()
	isDir := info.IsDir()
	if !isFile && !isDir {
		return fmt.Sprintf("git (%s): unexpected file type", rel)
	}

	if isFile {
		// Detect dangling .git pointers before invoking git.
		if _, err := resolveGitFileDir(dotGit); err != nil {
			return fmt.Sprintf("git (%s): %v", rel, err)
		}
	}

	statusOut, err := runGit(ctx, repoDir, "status", "--porcelain=v1", "--untracked-files=normal")
	if err != nil {
		return fmt.Sprintf("git (%s): status failed: %v", rel, err)
	}
	if len(bytes.TrimSpace(statusOut)) > 0 {
		return fmt.Sprintf("git (%s): uncommitted or untracked changes", rel)
	}

	remotesOut, err := runGit(ctx, repoDir, "for-each-ref", "--format=%(refname)", "refs/remotes")
	if err != nil {
		return fmt.Sprintf("git (%s): cannot list remotes: %v", rel, err)
	}
	if len(bytes.TrimSpace(remotesOut)) == 0 {
		return fmt.Sprintf("git (%s): no remote tracking branches", rel)
	}

	if isFile {
		// Linked worktree (or submodule): HEAD must be reachable from refs/remotes/*.
		countOut, err := runGit(ctx, repoDir, "rev-list", "--count", "HEAD", "--not", "--remotes")
		if err != nil {
			return fmt.Sprintf("git (%s): cannot verify HEAD against remotes", rel)
		}
		if strings.TrimSpace(string(countOut)) != "0" {
			return fmt.Sprintf("git (%s): HEAD has unpublished commits", rel)
		}
		return ""
	}

	// Standalone repository: HEAD and every local branch must be reachable from refs/remotes/*,
	// and there must be no stashed work.
	countOut, err := runGit(ctx, repoDir, "rev-list", "--count", "HEAD", "--branches", "--not", "--remotes")
	if err != nil {
		return fmt.Sprintf("git (%s): cannot verify local branches against remotes", rel)
	}
	if strings.TrimSpace(string(countOut)) != "0" {
		return fmt.Sprintf("git (%s): local branches have unpublished commits", rel)
	}
	if _, err := runGit(ctx, repoDir, "rev-parse", "--verify", "--quiet", "refs/stash"); err == nil {
		return fmt.Sprintf("git (%s): has stashed changes", rel)
	}
	return ""
}

func resolveGitFileDir(dotGit string) (string, error) {
	data, err := os.ReadFile(dotGit)
	if err != nil {
		return "", fmt.Errorf("cannot read .git file")
	}
	line := strings.TrimSpace(string(data))
	target, ok := strings.CutPrefix(line, "gitdir:")
	if !ok {
		return "", fmt.Errorf("invalid .git file")
	}
	target = strings.TrimSpace(target)
	if target == "" {
		return "", fmt.Errorf("empty gitdir in .git file")
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(dotGit), target)
	}
	if _, err := os.Stat(target); err != nil {
		return "", fmt.Errorf("dangling worktree (gitdir missing)")
	}
	return filepath.Clean(target), nil
}

// collectLinkedWorktrees returns the external main git common dir for a root worktree
// (if itemPath itself is a linked worktree) and unique external main common dirs for any
// nested linked worktrees inside itemPath.
func collectLinkedWorktrees(ctx context.Context, itemPath string, gits []string) (rootMain string, nestedMains []string) {
	itemClean := filepath.Clean(itemPath)
	itemPrefix := strings.TrimSuffix(itemClean, string(filepath.Separator)) + string(filepath.Separator)

	for _, rel := range topLevelGits(gits) {
		dotGit := filepath.Join(itemClean, rel)
		info, err := os.Lstat(dotGit)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		repoDir := filepath.Dir(dotGit)
		commonDir, ok := linkedWorktreeMainDir(ctx, repoDir)
		if !ok {
			continue
		}
		// Skip pruning if the main repository itself is being deleted with this item.
		if commonDir == itemClean || strings.HasPrefix(commonDir, itemPrefix) {
			continue
		}
		if rel == ".git" {
			rootMain = commonDir
		} else if !slices.Contains(nestedMains, commonDir) {
			nestedMains = append(nestedMains, commonDir)
		}
	}
	return rootMain, nestedMains
}

func linkedWorktreeMainDir(ctx context.Context, repoDir string) (string, bool) {
	out, err := runGit(ctx, repoDir, "rev-parse", "--path-format=absolute", "--git-dir", "--git-common-dir")
	if err != nil {
		return "", false
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != 2 {
		return "", false
	}
	gitDir := filepath.Clean(strings.TrimSpace(lines[0]))
	commonDir := filepath.Clean(strings.TrimSpace(lines[1]))
	if gitDir == "" || commonDir == "" || gitDir == commonDir {
		return "", false
	}
	if _, err := os.Stat(commonDir); err != nil {
		return "", false
	}
	return commonDir, true
}

func gitWorktreeRemove(ctx context.Context, mainCommonDir, worktreePath string, force bool) error {
	args := []string{"--no-optional-locks", "--git-dir", mainCommonDir, "worktree", "remove"}
	if force {
		args = append(args, "--force")
	}
	args = append(args, worktreePath)
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	return cmd.Run()
}

func gitWorktreePrune(ctx context.Context, mainCommonDir string) error {
	cmd := exec.CommandContext(ctx, "git", "--no-optional-locks", "--git-dir", mainCommonDir, "worktree", "prune")
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	return cmd.Run()
}

func runGit(ctx context.Context, dir string, args ...string) ([]byte, error) {
	full := append([]string{"--no-optional-locks", "-C", dir}, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errBuf.String())
		if msg != "" {
			return nil, fmt.Errorf("%s", msg)
		}
		return nil, err
	}
	return out.Bytes(), nil
}
