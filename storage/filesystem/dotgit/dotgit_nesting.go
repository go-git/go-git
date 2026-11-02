package dotgit

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// gitSpace is the set of bytes skipped between "ref:" and the reference
// name. Unlike unicode.IsSpace, it excludes vertical tab and form feed,
// after which Git does not recognize a HEAD.
const gitSpace = " \t\n\r"

// checkModuleGitDirNesting refuses a Git directory path, slash separated and
// starting with the modules directory, that lies inside another Git
// directory. Each proper prefix of the name is examined from the shortest
// down, and the walk ends at the first one that is not an existing
// directory, as nothing can lie below it.
//
// A prefix that cannot be examined for another reason than being absent
// fails the check with that error, as it may well be a Git directory.
func (d *DotGit) checkModuleGitDirNesting(gitdir string) error {
	parts := strings.Split(gitdir, "/")
	for n := strings.Count(modulePath, "/") + 2; n < len(parts); n++ {
		if parts[n-1] == "" {
			continue
		}

		prefix := strings.Join(parts[:n], "/")
		fi, err := d.fs.Stat(prefix)
		switch {
		case errors.Is(err, os.ErrNotExist), errors.Is(err, syscall.ENOTDIR), errors.Is(err, syscall.ENAMETOOLONG):
			return nil
		case err != nil:
			return fmt.Errorf("check %q: %w", elide(prefix), pathErrCause(err))
		case !fi.IsDir():
			return nil
		}

		nested, err := d.isGitDir(prefix)
		if err != nil {
			return fmt.Errorf("check %q: %w", elide(prefix), err)
		}
		if nested {
			return fmt.Errorf("%w: %q", ErrModuleGitDirNested, elide(prefix))
		}
	}

	return nil
}

// isGitDir reports whether p is a Git directory: it holds a HEAD that names a
// reference or a hash, and objects and refs entries, found in the directory
// its commondir file names when it has one. When the answer cannot be
// told it returns an error, never a Git directory.
//
// Entries of any type count as present, objects and refs included, so a
// malformed layout is refused rather than risked.
func (d *DotGit) isGitDir(p string) (bool, error) {
	if !d.validHeadRef(d.fs.Join(p, "HEAD")) {
		return false, nil
	}

	fsys, root := d.fs, p

	commonFile := d.fs.Join(p, "commondir")
	switch _, err := d.fs.Lstat(commonFile); {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return false, fmt.Errorf("examine commondir %q: %w", elide(commonFile), pathErrCause(err))
	default:
		fi, err := d.fs.Stat(commonFile)
		if err != nil {
			return false, fmt.Errorf("examine commondir %q: %w", elide(commonFile), pathErrCause(err))
		}
		if !fi.Mode().IsRegular() {
			return false, fmt.Errorf("commondir %q is not a regular file", elide(commonFile))
		}

		f, err := d.fs.Open(commonFile)
		if err != nil {
			return false, fmt.Errorf("read commondir %q: %w", elide(commonFile), pathErrCause(err))
		}
		content, err := io.ReadAll(io.LimitReader(f, maxCommonDirSize+1))
		_ = f.Close()
		if err != nil {
			return false, fmt.Errorf("read commondir %q: %w", elide(commonFile), pathErrCause(err))
		}
		if len(content) > maxCommonDirSize {
			return false, fmt.Errorf("commondir %q exceeds %d bytes", elide(commonFile), maxCommonDirSize)
		}

		content = bytes.TrimRight(content, "\r\n")
		if i := bytes.IndexByte(content, 0); i >= 0 {
			content = content[:i]
		}
		if len(content) == 0 {
			return false, fmt.Errorf("commondir %q is empty", elide(commonFile))
		}

		if fsys, root, err = d.resolveCommonDir(p, string(content)); err != nil {
			return false, err
		}
		switch fi, err := fsys.Stat(root); {
		case errors.Is(err, os.ErrNotExist):
			return false, nil
		case err != nil:
			return false, fmt.Errorf("examine %q: %w", elide(root), pathErrCause(err))
		case !fi.IsDir():
			return false, nil
		}
	}

	for _, entry := range []string{"objects", "refs"} {
		name := fsys.Join(root, entry)
		_, err := fsys.Stat(name)
		switch {
		case errors.Is(err, os.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
			return false, nil
		case err != nil:
			return false, fmt.Errorf("examine %q: %w", elide(name), pathErrCause(err))
		}
	}

	return true, nil
}

// validHeadRef reports whether p, the path of a HEAD file, is one a Git
// directory can have: a symbolic link to a name below refs/, or a regular
// file whose first maxHeadRefSize bytes are "ref:", any gitSpace and a name
// below refs/, or begin with 40 hexadecimal digits. Nothing else is
// opened, as it could block the reader.
func (d *DotGit) validHeadRef(p string) bool {
	fi, err := d.fs.Lstat(p)
	if err != nil {
		return false
	}

	if fi.Mode()&os.ModeSymlink != 0 {
		target, err := d.fs.Readlink(p)
		return err == nil && strings.HasPrefix(filepath.ToSlash(target), "refs/")
	}
	if !fi.Mode().IsRegular() {
		return false
	}

	f, err := d.fs.Open(p)
	if err != nil {
		return false
	}
	head, err := io.ReadAll(io.LimitReader(f, maxHeadRefSize))
	_ = f.Close()
	if err != nil {
		return false
	}

	if target, ok := bytes.CutPrefix(head, []byte("ref:")); ok {
		return bytes.HasPrefix(bytes.TrimLeft(target, gitSpace), []byte("refs/"))
	}

	// A HEAD that starts with 40 hexadecimal digits is accepted, whatever
	// follows them.
	const hashLen = 40
	if len(head) < hashLen {
		return false
	}
	_, err = hex.DecodeString(string(head[:hashLen]))
	return err == nil
}
