package worktree

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

const structureBudget = 5 * time.Second

var (
	errMount     = errors.New("contains or is a mount point")
	errNested    = errors.New("contains nested git repository or submodule")
	errStructure = errors.New("incomplete structural inspection")
)

func inspectStructure(ctx context.Context, item *Item, links map[string]bool, mounts map[string]bool, size bool) error {
	ctx, cancel := context.WithTimeout(ctx, structureBudget)
	defer cancel()
	if hasMount(item.Path, mounts) {
		return errMount
	}
	var bytes uint64
	var count int
	seen := map[uint64]bool{}
	if err := walkStructure(ctx, item, item.Path, 0, links, mounts, size, seen, &bytes, &count); err != nil {
		return err
	}
	if size {
		item.Bytes, item.Sized = bytes, true
	}
	return nil
}

func hasMount(path string, mounts map[string]bool) bool {
	for mount := range mounts {
		if within(path, mount) {
			return true
		}
	}
	return false
}

func walkStructure(ctx context.Context, item *Item, path string, depth int, links, mounts map[string]bool, size bool, seen map[uint64]bool, bytes *uint64, count *int) error {
	*count = *count + 1
	if ctx.Err() != nil || depth > 256 || *count > 1_000_000 {
		return errStructure
	}
	info, err := os.Lstat(path)
	if err != nil {
		return errStructure
	}
	st := info.Sys().(*syscall.Stat_t)
	if uint64(st.Dev) != item.Dev || mounts[path] {
		return errMount
	}
	if depth == 0 && (!info.IsDir() || uint64(st.Ino) != item.Ino || !owned(info)) {
		return errStructure
	}
	if size {
		inode := uint64(st.Ino)
		if st.Nlink < 2 || info.IsDir() || !seen[inode] {
			*bytes += uint64(st.Blocks) * 512
		}
		if st.Nlink > 1 && !info.IsDir() {
			seen[inode] = true
		}
	}
	if !info.IsDir() {
		return nil
	}
	dir, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if err != nil {
		return errStructure
	}
	defer dir.Close()
	actual, err := dir.Stat()
	if err != nil || !os.SameFile(info, actual) {
		return errStructure
	}

	for {
		names, err := dir.Readdirnames(128)
		if err != nil && !errors.Is(err, io.EOF) {
			return errStructure
		}
		if len(names) != 0 && links[path] {
			return errNested
		}
		for _, name := range names {
			child := filepath.Join(path, name)
			if name == ".git" && depth != 0 {
				return errNested
			}
			if name == "HEAD" && depth != 0 {
				bare, err := nestedBare(path, child)
				if err != nil {
					return errStructure
				}
				if bare {
					return errNested
				}
			}
			if err := walkStructure(ctx, item, child, depth+1, links, mounts, size, seen, bytes, count); err != nil {
				return err
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
	}
}

func nestedBare(dir, head string) (bool, error) {
	symlink := false
	for _, name := range []string{"objects", "refs"} {
		info, err := os.Lstat(filepath.Join(dir, name))
		switch {
		case errors.Is(err, os.ErrNotExist):
			return false, nil
		case err != nil:
			return false, err
		case info.Mode()&os.ModeSymlink != 0:
			symlink = true
		case !info.IsDir():
			return false, nil
		}
	}
	info, err := os.Lstat(head)
	if err != nil {
		return false, err
	}
	if symlink || info.Mode()&os.ModeSymlink != 0 {
		return false, errStructure
	}
	if !info.Mode().IsRegular() {
		return false, nil
	}
	content, err := readSmall(head)
	if err != nil {
		return false, err
	}
	return validBareHead(content), nil
}
