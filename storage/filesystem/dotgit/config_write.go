package dotgit

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/go-git/go-billy/v6"

	"github.com/go-git/go-git/v6/utils/ioutil"
)

// WriteConfig atomically replaces the repository config, following symlinks
// within its filesystem. An existing lock causes an [os.ErrExist] error.
func (d *DotGit) WriteConfig(data []byte) error {
	return d.writeConfig(configPath, data)
}

// WriteConfigWorktree atomically replaces the worktree config using the
// same locking and symlink rules as [DotGit.WriteConfig].
func (d *DotGit) WriteConfigWorktree(data []byte) error {
	return d.writeConfig(configWorktreePath, data)
}

func (d *DotGit) writeConfig(name string, data []byte) error {
	// A symlink target and its lock belong to the config's filesystem,
	// even if their names would route to a different one.
	fs := d.fs
	if repo, ok := fs.(*RepositoryFilesystem); ok {
		fs = repo.mapToRepositoryFsByPath(name)
	}

	// Resolve each component before a following ".." can remove it.
	dir := "."
	pending := []string{name}
	links := 0
	for len(pending) > 0 {
		part := pending[0]
		pending = pending[1:]
		target := filepath.Join(dir, part)
		if !filepath.IsLocal(target) {
			return fmt.Errorf("resolve %s: %w", name, errOutsideRoot)
		}
		if part == "" || part == "." || part == ".." {
			dir = target
			continue
		}

		fi, err := fs.Lstat(target)
		if errors.Is(err, billy.ErrNotSupported) {
			fi, err = fs.Stat(target)
		}
		if errors.Is(err, os.ErrNotExist) && len(pending) == 0 {
			return writeLockedConfig(fs, target, nil, data)
		}
		if err != nil {
			return err
		}

		if fi.Mode()&os.ModeSymlink != 0 {
			if links >= maxCommonDirLinks {
				return fmt.Errorf("resolve %s: too many levels of symbolic links", name)
			}
			links++
			link, err := fs.Readlink(target)
			if err != nil {
				return err
			}
			parts := strings.Split(filepath.ToSlash(link), "/")
			if filepath.IsAbs(link) || parts[0] == "" {
				rel, tail, err := rootRelativePath(fs.Root(), parts)
				if err != nil {
					return fmt.Errorf("resolve %s: %w", name, err)
				}
				dir = "."
				parts = append(strings.Split(filepath.ToSlash(rel), "/"), tail...)
			}
			pending = append(parts, pending...)
			continue
		}

		if fi.IsDir() {
			dir = target
			continue
		}
		if len(pending) == 0 && fi.Mode().IsRegular() {
			return writeLockedConfig(fs, target, fi, data)
		}
		break
	}
	return fmt.Errorf("resolve %s: not a regular file", name)
}

func writeLockedConfig(fs billy.Filesystem, target string, fi os.FileInfo, data []byte) (err error) {
	perm := os.FileMode(0o666)
	if fi != nil {
		perm = fi.Mode().Perm()
	}

	lock := target + refLockSuffix
	f, err := fs.OpenFile(lock, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	defer func() {
		if err == nil {
			return
		}
		if removeErr := fs.Remove(lock); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, removeErr)
		}
	}()

	n, err := f.Write(data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	ioutil.CheckClose(f, &err)
	if err != nil {
		return err
	}

	// The umask may have narrowed the original permissions on creation.
	if chmod, ok := fs.(billy.Chmod); ok && fi != nil {
		info, err := fs.Stat(lock)
		if err != nil {
			return err
		}
		if info.Mode().Perm() != perm {
			if err := chmod.Chmod(lock, perm); err != nil && !errors.Is(err, billy.ErrNotSupported) {
				return err
			}
		}
	}
	return fs.Rename(lock, target)
}
