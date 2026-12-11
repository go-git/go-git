package dotgit

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/go-git/go-billy/v6"
	"github.com/go-git/go-billy/v6/memfs"
	"github.com/go-git/go-billy/v6/osfs"
	"github.com/go-git/go-billy/v6/util"
	fixtures "github.com/go-git/go-git-fixtures/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"github.com/go-git/go-git/v6/internal/packhandle"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/format/idxfile"
	"github.com/go-git/go-git/v6/storage"
)

type SuiteDotGit struct {
	suite.Suite
}

func TestSuiteDotGit(t *testing.T) {
	t.Parallel()
	suite.Run(t, new(SuiteDotGit))
}

func (s *SuiteDotGit) EmptyFS() (fs billy.Filesystem) { return memfs.New() }

func (s *SuiteDotGit) TestModuleRejectsEscapingNames() {
	d := New(s.EmptyFS())
	// Only true path-traversal cases — names like "/etc" or
	// "modules/../escape" land inside modules/ once Join cleans
	// them, so the containment check correctly accepts those.
	bad := []string{
		"..",
		"../x",
		"foo/../..",
		"a/b/c/../../../..",
	}
	for _, n := range bad {
		_, err := d.Module(n)
		s.ErrorIs(err, ErrModuleNameEscape, "name %q", n)
	}
}

// TestModuleRejectsDisguisedEscapingNames pins the names path.Clean
// leaves inside modules/ but a filesystem folds back out of it. The
// returned chroot is writable, so a name that resolves to .git hands
// the caller .git/hooks; validSubmoduleName refuses these at the
// config layer, and Module is the gate for a caller that builds a
// Submodule without the parser.
func (s *SuiteDotGit) TestModuleRejectsDisguisedEscapingNames() {
	d := New(s.EmptyFS())
	bad := []string{
		".. ",
		"..  ",
		".. .",
		"..:foo",
		"..::$INDEX_ALLOCATION",
		".\u200c.",
		"\u200c..",
		"..\u200e",
		"foo/.. ",
		"a/.\u200c./b",
		".",
		"a/./b",
		// Shapes the config layer refuses too, through the same check.
		"C:x",
		// Spellings a filesystem folds back to ".", which resolve the
		// chroot to the modules root shared by every submodule rather
		// than to one module below it.
		". ",
		".  ",
		". .",
		".:foo",
		".::$INDEX_ALLOCATION",
		".\u200c",
		"\u200c.",
		"foo/. ",
		"a/.\u200c/b",
	}
	for _, n := range bad {
		_, err := d.Module(n)
		s.ErrorIs(err, ErrModuleNameEscape, "name %q", n)
	}
}

func (s *SuiteDotGit) TestModuleAcceptsBenignNames() {
	d := New(s.EmptyFS())
	names := []string{"foo", "lib/foo", "x.y", "a..b", "..x"}
	if runtime.GOOS != "windows" {
		// Windows refuses a name ending in a period, as Git's mingw mkdir
		// does under core.protectNTFS.
		names = append(names, "x..")
	}
	for _, n := range names {
		_, err := d.Module(n)
		s.Require().NoError(err, "name %q", n)
	}
}

func (s *SuiteDotGit) initModule(d *DotGit, name string) billy.Filesystem {
	s.T().Helper()

	fs, err := d.Module(name)
	s.Require().NoError(err)
	s.Require().NoError(New(fs).Initialize())
	s.Require().NoError(util.WriteFile(fs, "HEAD", []byte("ref: refs/heads/master\n"), 0o644))
	return fs
}

func (s *SuiteDotGit) TestModuleRejectsNameNestedInAnotherGitDir() {
	// These names collide with another module's metadata or nested submodule.
	for _, name := range []string{"lib/refs/heads", "lib/packed-refs", "lib/refs", "lib/modules/x"} {
		s.Run(name, func() {
			d := New(s.EmptyFS())
			s.initModule(d, "lib")

			_, err := d.Module(name)
			s.ErrorIs(err, ErrModuleGitDirNested)
		})
	}
	// "lib/.", "lib/./refs" and "x/../lib/hooks" share modules/lib once
	// cleaned. Their "." and ".." components are refused before the walk,
	// so the walk never sees a name other than the one it was given.
	for _, name := range []string{"lib/.", "lib/./refs", "x/../lib/hooks"} {
		s.Run(name, func() {
			d := New(s.EmptyFS())
			s.initModule(d, "lib")

			_, err := d.Module(name)
			s.ErrorIs(err, ErrModuleNameEscape)
		})
	}
}

// statErrorFS fails Stat of one path with err.
type statErrorFS struct {
	billy.Filesystem
	path string
	err  error
}

func (fs *statErrorFS) Stat(name string) (os.FileInfo, error) {
	if filepath.ToSlash(name) == fs.path {
		return nil, &os.PathError{Op: "stat", Path: name, Err: fs.err}
	}
	return fs.Filesystem.Stat(name)
}

// TestModuleNestingFailsClosedOnUncheckableEntry covers an objects or refs
// entry of a prefix without commondir that cannot be checked for a reason
// other than its absence. Git may still find the prefix a Git directory, so
// the nesting is refused with the error rather than accepted.
func (s *SuiteDotGit) TestModuleNestingFailsClosedOnUncheckableEntry() {
	for _, entry := range []string{"objects", "refs"} {
		s.Run(entry, func() {
			fs := &statErrorFS{Filesystem: s.EmptyFS(), path: "modules/lib/" + entry, err: os.ErrPermission}
			d := New(fs)
			s.initModule(d, "lib")

			_, err := d.Module("lib/hooks")
			s.Require().ErrorIs(err, os.ErrPermission)
			s.NotErrorIs(err, ErrModuleGitDirNested)
			s.Contains(err.Error(), fmt.Sprintf("%q", filepath.Join("modules", "lib", entry)))
		})
	}
}

// A prefix of the name that cannot be examined for a reason other than its
// absence refuses the name, as it may be a Git directory.
func (s *SuiteDotGit) TestModuleNestingFailsClosedOnUncheckablePrefix() {
	fs := &statErrorFS{Filesystem: s.EmptyFS(), path: "modules/lib", err: os.ErrPermission}
	d := New(fs)
	s.initModule(d, "lib")

	_, err := d.Module("lib/hooks")
	s.Require().ErrorIs(err, os.ErrPermission)
	s.NotErrorIs(err, ErrModuleGitDirNested)
	s.Contains(err.Error(), "modules/lib")
}

// statCountingFS counts the Stat and Lstat calls made through it.
type statCountingFS struct {
	billy.Filesystem
	stats int
}

func (fs *statCountingFS) Stat(name string) (os.FileInfo, error) {
	fs.stats++
	return fs.Filesystem.Stat(name)
}

func (fs *statCountingFS) Lstat(name string) (os.FileInfo, error) {
	fs.stats++
	return fs.Filesystem.Lstat(name)
}

func (s *SuiteDotGit) TestModuleNestingStopsAtMissingDirectory() {
	// The walk must stop at the first missing directory rather than check
	// every prefix of the name.
	fs := &statCountingFS{Filesystem: s.EmptyFS()}
	name := strings.Repeat("a/", maxModuleNameDepth-1) + "a"

	_, err := New(fs).Module(name)
	s.Require().NoError(err)
	s.LessOrEqual(fs.stats, 2)
}

// A name deeper than maxModuleNameDepth is refused, so a module whose
// directories all exist cannot make every lookup walk a long name.
func (s *SuiteDotGit) TestModuleRejectsDeepName() {
	d := New(s.EmptyFS())
	deepest := strings.Repeat("a/", maxModuleNameDepth-1) + "a"
	s.initModule(d, deepest)

	_, err := d.Module(deepest)
	s.Require().NoError(err)
	_, err = d.Module(deepest + "/a")
	s.ErrorIs(err, ErrModuleNameTooDeep)
}

// A name whose Git directory path is longer than 4096 bytes is
// refused, so long components cannot make every lookup walk many bytes on a
// filesystem that does not bound path length.
func (s *SuiteDotGit) TestModuleRejectsLongName() {
	d := New(s.EmptyFS())
	longest := "a/" + strings.Repeat("b", 4096-len(modulePath)-1-len("a/"))
	s.Require().Len(modulePath+"/"+longest, 4096)
	s.initModule(d, longest)

	_, err := d.Module(longest)
	s.Require().NoError(err)
	_, err = d.Module(longest + "b")
	s.ErrorIs(err, ErrModuleNameTooLong)
	s.NotErrorIs(err, ErrModuleNameTooDeep)
}

func (s *SuiteDotGit) TestModuleNestingWithSymlinkHead() {
	// A target spelled with a backslash is a reference where that is the path
	// separator, and an ordinary file name everywhere else. Targets written
	// with a slash reach Windows in this form, as billy stores them with the
	// host path separator.
	var backslashSeparated error
	if filepath.Separator == '\\' {
		backslashSeparated = ErrModuleGitDirNested
	}
	tests := []struct {
		name    string
		target  string
		wantErr error
	}{
		{name: "unborn branch", target: "refs/heads/master", wantErr: ErrModuleGitDirNested},
		{name: "outside refs", target: "../HEAD"},
		{name: "host separators", target: `refs\heads\master`, wantErr: backslashSeparated},
	}
	for _, tc := range tests {
		s.Run(tc.name, func() {
			d := New(s.EmptyFS())
			fs := s.initModule(d, "lib")
			s.Require().NoError(fs.Remove("HEAD"))
			s.Require().NoError(fs.Symlink(tc.target, "HEAD"))

			_, err := d.Module("lib/refs/heads")
			s.ErrorIs(err, tc.wantErr)
		})
	}
}

func (s *SuiteDotGit) TestModuleNestingWithCommonDir() {
	tests := []struct {
		name      string
		directory string
		contents  string
	}{
		{name: "relative", directory: "common", contents: "../../common\n"},
		{name: "absolute", directory: "common", contents: "/common\n"},
		{name: "absolute with parent components", directory: "common", contents: "/modules/lib/../../common\n"},
		{name: "CRLF", directory: "common", contents: "../../common\r\n"},
		{name: "trailing space", directory: "common ", contents: "../../common \r\n"},
		{name: "absolute trailing space", directory: "common ", contents: "/common \r\n"},
		{name: "NUL terminated", directory: "modules/lib", contents: ".\x00ignored\n"},
	}
	for _, tc := range tests {
		s.Run(tc.name, func() {
			fs := s.EmptyFS()
			common, err := fs.Chroot(tc.directory)
			s.Require().NoError(err)
			s.Require().NoError(New(common).Initialize())
			s.Require().NoError(util.WriteFile(fs, "modules/lib/HEAD", []byte("ref: refs/heads/master\n"), 0o644))
			s.Require().NoError(util.WriteFile(fs, "modules/lib/commondir", []byte(tc.contents), 0o644))

			_, err = New(fs).Module("lib/refs/heads")
			s.ErrorIs(err, ErrModuleGitDirNested)
		})
	}
}

func (s *SuiteDotGit) TestModuleNestingWithCommonDirOnDisk() {
	tests := []struct {
		name              string
		relativeRoot      bool
		absoluteCommonDir bool
	}{
		{name: "absolute root and relative common directory"},
		{name: "absolute root and absolute common directory", absoluteCommonDir: true},
		{name: "relative root and relative common directory", relativeRoot: true},
		{name: "relative root and absolute common directory", relativeRoot: true, absoluteCommonDir: true},
	}
	for _, tc := range tests {
		s.Run(tc.name, func() {
			root := s.T().TempDir()
			if tc.relativeRoot {
				// The temporary directory may be on another volume than the
				// working directory, leaving no relative path between them.
				// Create the root below the working directory instead.
				dir, err := os.MkdirTemp(".", "dotgit")
				s.Require().NoError(err)
				s.T().Cleanup(func() { s.NoError(os.RemoveAll(dir)) })
				root = dir
			}
			commonPath := "../../common"
			if tc.absoluteCommonDir {
				absRoot, err := filepath.Abs(root)
				s.Require().NoError(err)
				commonPath = filepath.Join(absRoot, "common")
			}
			fs := osfs.New(root)
			common, err := fs.Chroot("common")
			s.Require().NoError(err)
			s.Require().NoError(New(common).Initialize())
			s.Require().NoError(util.WriteFile(fs, "modules/lib/HEAD", []byte("ref: refs/heads/master\n"), 0o644))
			s.Require().NoError(util.WriteFile(fs, "modules/lib/commondir", []byte(commonPath+"\r\n"), 0o644))

			_, err = New(fs).Module("lib/refs/heads")
			s.ErrorIs(err, ErrModuleGitDirNested)
		})
	}
}

func (s *SuiteDotGit) TestModuleNestingWithInvalidCommonDir() {
	tests := []struct {
		name     string
		contents string
	}{
		{name: "empty"},
		{name: "outside filesystem", contents: "../../../outside"},
		{name: "oversized", contents: strings.Repeat("x", (1<<20)+1)},
		// As in Git, only the last component may be missing.
		{name: "missing intermediate component", contents: "missing/deeper"},
		{name: "parent of a missing component", contents: "missing/../nothere"},
		{name: "separator after a missing component", contents: "missing/"},
		{name: "separators after a missing component", contents: "missing//"},
		{name: "dot after a missing component", contents: "missing/."},
		{name: "separator after a missing component past dot-dot", contents: "../lib/missing/"},
		{name: "dot after a missing component past dot-dot", contents: "../lib/missing/."},
		{name: "component under a file", contents: "HEAD/deeper"},
		{name: "component under a file past dot-dot", contents: "../lib/HEAD/deeper"},
	}
	for _, tc := range tests {
		s.Run(tc.name, func() {
			fs := s.EmptyFS()
			s.Require().NoError(util.WriteFile(fs, "modules/lib/HEAD", []byte("ref: refs/heads/master\n"), 0o644))
			s.Require().NoError(util.WriteFile(fs, "modules/lib/commondir", []byte(tc.contents), 0o644))

			_, err := New(fs).Module("lib/refs/heads")
			s.Error(err)
		})
	}
}

// A commondir whose last component is missing names no Git directory, so
// the prefix is not one, as Git finds no objects or refs there.
func (s *SuiteDotGit) TestModuleNestingWithMissingCommonDir() {
	for _, common := range []string{"missing", "../lib/missing"} {
		s.Run(common, func() {
			fs := s.EmptyFS()
			s.Require().NoError(util.WriteFile(fs, "modules/lib/HEAD", []byte("ref: refs/heads/master\n"), 0o644))
			s.Require().NoError(util.WriteFile(fs, "modules/lib/commondir", []byte(common), 0o644))

			_, err := New(fs).Module("lib/refs/heads")
			s.NoError(err)
		})
	}
}

// A commondir through a symlink to nothing is invalid, as in Git, which
// fails with "Invalid path".
func (s *SuiteDotGit) TestModuleNestingWithCommonDirThroughDanglingSymlink() {
	if runtime.GOOS == "windows" {
		s.T().Skip("symlink creation is privileged on windows")
	}

	for _, common := range []string{"dang/deeper", "../lib/dang/deeper"} {
		s.Run(common, func() {
			fs := osfs.New(s.T().TempDir())
			s.Require().NoError(util.WriteFile(fs, "modules/lib/HEAD", []byte("ref: refs/heads/master\n"), 0o644))
			s.Require().NoError(util.WriteFile(fs, "modules/lib/commondir", []byte(common), 0o644))
			s.Require().NoError(fs.Symlink("nowhere", "modules/lib/dang"))

			_, err := New(fs).Module("lib/refs/heads")
			s.ErrorContains(err, "invalid path")
		})
	}
}

func (s *SuiteDotGit) TestModuleNestingWithDanglingCommonDirSymlink() {
	if runtime.GOOS == "windows" {
		s.T().Skip("symlink creation is privileged on windows")
	}

	// Git does not take a directory whose commondir is a symlink to nothing
	// for a Git directory, though it holds objects and refs.
	fs := osfs.New(s.T().TempDir())
	s.Require().NoError(util.WriteFile(fs, "modules/lib/HEAD", []byte("ref: refs/heads/master\n"), 0o644))
	s.Require().NoError(fs.Symlink("missing", "modules/lib/commondir"))

	_, err := New(fs).Module("lib/refs/heads")
	s.Require().Error(err)
	s.NotErrorIs(err, ErrModuleGitDirNested)
}

// An absolute commondir follows the same rules as a relative one: a
// missing last component names no Git directory, and one written with a
// trailing separator is invalid.
func (s *SuiteDotGit) TestModuleNestingWithAbsoluteCommonDirToMissing() {
	for _, tc := range []struct {
		suffix string
		valid  bool
	}{
		{suffix: "missing", valid: true},
		{suffix: "missing/"},
		{suffix: "missing/."},
	} {
		s.Run(tc.suffix, func() {
			fs := osfs.New(s.T().TempDir())
			s.Require().NoError(util.WriteFile(fs, "modules/lib/HEAD", []byte("ref: refs/heads/master\n"), 0o644))
			common := filepath.Join(fs.Root(), "modules", "lib") + "/" + tc.suffix
			s.Require().NoError(util.WriteFile(fs, "modules/lib/commondir", []byte(common), 0o644))

			_, err := New(fs).Module("lib/refs/heads")
			if tc.valid {
				s.NoError(err)
			} else {
				s.ErrorContains(err, "invalid path")
			}
		})
	}
}

// A last component that is a symbolic link to nothing is resolved through
// its target, as Git resolves it: a link to a missing name names no Git
// directory, and a link to an invalid path is invalid.
func (s *SuiteDotGit) TestModuleNestingWithCommonDirLinkToNothing() {
	if runtime.GOOS == "windows" {
		s.T().Skip("symlink creation is privileged on windows")
	}

	for _, tc := range []struct {
		name, common string
		links        map[string]string
		valid        bool
	}{
		{name: "link to a missing name", common: "dang", links: map[string]string{"dang": "nowhere"}, valid: true},
		{name: "chain to a missing name", common: "chain", links: map[string]string{"chain": "dang", "dang": "nowhere"}, valid: true},
		{name: "link to a missing directory's child", common: "dang", links: map[string]string{"dang": "nothere/deeper"}},
		{name: "link with a trailing separator", common: "dang", links: map[string]string{"dang": "nothere/"}},
		{name: "link with a trailing dot", common: "dang", links: map[string]string{"dang": "nothere/."}},
		{name: "link through a missing directory and dot-dot", common: "dang", links: map[string]string{"dang": "nothere/../x"}},
		{name: "link reached past dot-dot", common: "../lib/dang", links: map[string]string{"dang": "nothere/deeper"}},
	} {
		s.Run(tc.name, func() {
			fs := osfs.New(s.T().TempDir())
			s.Require().NoError(util.WriteFile(fs, "modules/lib/HEAD", []byte("ref: refs/heads/master\n"), 0o644))
			s.Require().NoError(util.WriteFile(fs, "modules/lib/commondir", []byte(tc.common), 0o644))
			for name, target := range tc.links {
				s.Require().NoError(fs.Symlink(target, "modules/lib/"+name))
			}

			_, err := New(fs).Module("lib/refs/heads")
			if tc.valid {
				s.NoError(err)
			} else {
				s.ErrorContains(err, "invalid path")
			}
		})
	}
}

// danglingStatFS reports every symbolic link as missing from Stat, as a
// filesystem that does not follow links would, so a chain of links reaches
// the commondir resolution instead of failing in the filesystem.
type danglingStatFS struct{ billy.Filesystem }

func (f danglingStatFS) Stat(name string) (os.FileInfo, error) {
	if fi, err := f.Lstat(name); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return nil, os.ErrNotExist
	}
	return f.Filesystem.Stat(name)
}

// TestModuleNestingWithCommonDirLinkChainLimit covers a chain of symbolic
// links ending in nothing. Git 2.54.0 resolves a chain of 33 and fails one of
// 34 with "More than 32 nested symlinks".
func (s *SuiteDotGit) TestModuleNestingWithCommonDirLinkChainLimit() {
	for _, tc := range []struct {
		name  string
		links int
		want  string
	}{
		{name: "33 links", links: 33},
		{name: "34 links", links: 34, want: "too many levels of symbolic links"},
	} {
		s.Run(tc.name, func() {
			fs := memfs.New()
			s.Require().NoError(util.WriteFile(fs, "modules/lib/HEAD", []byte("ref: refs/heads/master\n"), 0o644))
			s.Require().NoError(fs.Symlink("nowhere", "modules/lib/link1"))
			for i := 2; i <= tc.links; i++ {
				s.Require().NoError(fs.Symlink(fmt.Sprintf("link%d", i-1), fmt.Sprintf("modules/lib/link%d", i)))
			}
			s.Require().NoError(util.WriteFile(fs, "modules/lib/commondir", []byte(fmt.Sprintf("link%d", tc.links)), 0o644))

			_, err := New(danglingStatFS{fs}).Module("lib/refs/heads")
			if tc.want == "" {
				s.NoError(err)
			} else {
				s.ErrorContains(err, tc.want)
			}
		})
	}
}

// A commondir naming a file has no objects or refs, so the prefix is not a
// Git directory, as Git finds it.
func (s *SuiteDotGit) TestModuleNestingWithCommonDirNamingAFile() {
	fs := osfs.New(s.T().TempDir())
	s.Require().NoError(util.WriteFile(fs, "modules/lib/HEAD", []byte("ref: refs/heads/master\n"), 0o644))
	s.Require().NoError(util.WriteFile(fs, "modules/lib/file", []byte("file"), 0o644))
	s.Require().NoError(util.WriteFile(fs, "modules/lib/commondir", []byte("file"), 0o644))

	_, err := New(fs).Module("lib/refs/heads")
	s.NoError(err)
}

func (s *SuiteDotGit) TestModuleNestingErrorQuotesBoundedPath() {
	if runtime.GOOS == "windows" {
		s.T().Skip("the long component fails differently on windows")
	}

	// A component past the filesystem's name limit fails to stat with an
	// error other than not-exist, which the nesting check reports.
	fs := osfs.New(s.T().TempDir())
	s.Require().NoError(util.WriteFile(fs, "modules/lib/HEAD", []byte("ref: refs/heads/master\n"), 0o644))
	s.Require().NoError(util.WriteFile(fs, "modules/lib/commondir", []byte(strings.Repeat("x", 4000)+"\n"), 0o644))

	_, err := New(fs).Module("lib/refs/heads")
	s.Require().Error(err)
	s.Less(len(err.Error()), 1024, "error quotes the path in full: %d bytes", len(err.Error()))
}

// The commondir file's errors quote its path bounded too, for a prefix of a
// long module name.
func (s *SuiteDotGit) TestModuleNestingCommonDirFileErrorQuotesBoundedPath() {
	component := strings.Repeat("n", 200)
	prefix := strings.Repeat(component+"/", 9) + component
	tests := []struct {
		name  string
		setup func(fs billy.Filesystem, commonFile string)
	}{
		{name: "empty", setup: func(fs billy.Filesystem, commonFile string) {
			s.Require().NoError(util.WriteFile(fs, commonFile, nil, 0o644))
		}},
		{name: "oversized", setup: func(fs billy.Filesystem, commonFile string) {
			s.Require().NoError(util.WriteFile(fs, commonFile, []byte(strings.Repeat("x", maxCommonDirSize+1)), 0o644))
		}},
		{name: "directory", setup: func(fs billy.Filesystem, commonFile string) {
			s.Require().NoError(fs.MkdirAll(commonFile, 0o755))
		}},
	}
	for _, tc := range tests {
		s.Run(tc.name, func() {
			fs := memfs.New()
			gitDir := fs.Join("modules", prefix)
			s.Require().NoError(util.WriteFile(fs, fs.Join(gitDir, "HEAD"), []byte("ref: refs/heads/master\n"), 0o644))
			tc.setup(fs, fs.Join(gitDir, "commondir"))

			_, err := New(fs).Module(prefix + "/sub")
			s.Require().Error(err)
			s.Less(len(err.Error()), 4*maxCommonDirInError, "error quotes the path in full: %d bytes", len(err.Error()))
		})
	}
}

func (s *SuiteDotGit) TestModuleNestingWithCommonDirOutsideFilesystem() {
	fs := osfs.New(s.T().TempDir())
	s.Require().NoError(util.WriteFile(fs, "modules/lib/HEAD", []byte("ref: refs/heads/master\n"), 0o644))
	target := filepath.Join(fs.Root(), "..", "outside")
	s.Require().NoError(util.WriteFile(fs, "modules/lib/commondir", []byte(target), 0o644))

	_, err := New(fs).Module("lib/refs/heads")
	s.Error(err)
}

func (s *SuiteDotGit) TestModuleNestingWithCommonDirThroughSymlink() {
	if runtime.GOOS == "windows" {
		s.T().Skip("symlink creation is privileged on windows")
	}

	// The containment check reads the commondir text, where nothing
	// leaves the filesystem. A symlink puts the escape in the path
	// instead, where only resolving it can find it.
	outside := s.T().TempDir()
	s.Require().NoError(New(osfs.New(outside)).Initialize())

	fs := osfs.New(s.T().TempDir())
	s.Require().NoError(util.WriteFile(fs, "modules/lib/HEAD", []byte("ref: refs/heads/master\n"), 0o644))
	s.Require().NoError(util.WriteFile(fs, "modules/lib/commondir", []byte("link\n"), 0o644))
	s.Require().NoError(fs.Symlink(outside, "modules/lib/link"))

	_, err := New(fs).Module("lib/refs/heads")
	s.Error(err)
}

func (s *SuiteDotGit) TestModuleNestingWithCommonDirThroughSymlinkComponent() {
	if runtime.GOOS == "windows" {
		s.T().Skip("symlink creation is privileged on windows")
	}

	// In Git, ".." names the parent of what the component before it
	// resolves to. Cleaning the text first names "modules/lib/common"
	// instead, so the two read different directories and only one of them
	// may hold the nesting.
	root := s.T().TempDir()
	s.Require().NoError(New(osfs.New(filepath.Join(root, "elsewhere", "common"))).Initialize())
	s.Require().NoError(os.MkdirAll(filepath.Join(root, "elsewhere", "x"), 0o755))

	fs := osfs.New(filepath.Join(root, "repo"))
	s.Require().NoError(util.WriteFile(fs, "modules/lib/HEAD", []byte("ref: refs/heads/master\n"), 0o644))
	s.Require().NoError(util.WriteFile(fs, "modules/lib/commondir", []byte("link/../common\n"), 0o644))
	s.Require().NoError(fs.Symlink(filepath.Join(root, "elsewhere", "x"), "modules/lib/link"))

	_, err := New(fs).Module("lib/refs/heads")
	s.Error(err)
}

func (s *SuiteDotGit) TestModuleNestingWithAbsoluteCommonDirThroughSymlinkComponent() {
	fs := s.EmptyFS()
	s.Require().NoError(fs.MkdirAll("elsewhere/x", 0o755))
	s.Require().NoError(fs.MkdirAll("elsewhere/common/objects", 0o755))
	s.Require().NoError(fs.MkdirAll("elsewhere/common/refs", 0o755))
	s.Require().NoError(util.WriteFile(fs, "modules/lib/HEAD", []byte("ref: refs/heads/master\n"), 0o644))
	s.Require().NoError(fs.Symlink("../../elsewhere/x", "modules/lib/link"))
	s.Require().NoError(util.WriteFile(fs, "modules/lib/commondir", []byte("/modules/lib/link/../common\n"), 0o644))

	_, err := New(fs).Module("lib/refs/heads")
	s.Error(err)
}

func (s *SuiteDotGit) TestModuleNestingWithCommonDirInWorktreeRoot() {
	for _, absolute := range []bool{false, true} {
		s.Run(fmt.Sprintf("absolute %t", absolute), func() {
			root := s.T().TempDir()
			worktree := osfs.New(filepath.Join(root, "worktree"))
			common := osfs.New(filepath.Join(root, "common"))
			s.Require().NoError(worktree.MkdirAll("refs/shared/objects", 0o755))
			s.Require().NoError(worktree.MkdirAll("refs/shared/refs", 0o755))
			contents := "../../refs/shared"
			if absolute {
				contents = filepath.Join(worktree.Root(), "refs", "shared")
			}
			s.Require().NoError(util.WriteFile(worktree, "modules/lib/HEAD", []byte("ref: refs/heads/master\n"), 0o644))
			s.Require().NoError(util.WriteFile(worktree, "modules/lib/commondir", []byte(contents), 0o644))

			_, err := New(NewRepositoryFilesystem(worktree, common)).Module("lib/refs/heads")
			s.ErrorIs(err, ErrModuleGitDirNested)
		})
	}
}

func (s *SuiteDotGit) TestModuleNestingWithCommonDirInRelativeCommonRoot() {
	root, err := os.MkdirTemp(".", "dotgit")
	s.Require().NoError(err)
	s.T().Cleanup(func() { s.NoError(os.RemoveAll(root)) })
	worktree := osfs.New(filepath.Join(root, "worktree"))
	common := osfs.New(filepath.Join(root, "common"))
	s.Require().NoError(New(common).Initialize())
	target, err := filepath.Abs(common.Root())
	s.Require().NoError(err)
	s.Require().NoError(util.WriteFile(worktree, "modules/lib/HEAD", []byte("ref: refs/heads/master\n"), 0o644))
	s.Require().NoError(util.WriteFile(worktree, "modules/lib/commondir", []byte(target), 0o644))

	_, err = New(NewRepositoryFilesystem(worktree, common)).Module("lib/refs/heads")
	s.ErrorIs(err, ErrModuleGitDirNested)
}

func (s *SuiteDotGit) TestModuleNestingWithAbsoluteCommonDirAscendingToCommonRoot() {
	common := osfs.New(s.T().TempDir())
	worktree := osfs.New(filepath.Join(common.Root(), "worktrees", "wt"))
	s.Require().NoError(common.MkdirAll("modules/lib/objects", 0o755))
	s.Require().NoError(common.MkdirAll("modules/lib/refs", 0o755))
	s.Require().NoError(util.WriteFile(worktree, "modules/lib/HEAD", []byte("ref: refs/heads/master\n"), 0o644))
	contents := filepath.ToSlash(worktree.Root()) + "/../../modules/lib"
	s.Require().NoError(util.WriteFile(worktree, "modules/lib/commondir", []byte(contents), 0o644))

	_, err := New(NewRepositoryFilesystem(worktree, common)).Module("lib/refs/heads")
	s.ErrorIs(err, ErrModuleGitDirNested)
}

// TestModuleNestingWithRootedCommonDirOutsideRoot covers a common directory
// named by a path from a filesystem root that the filesystem does not hold.
// On Windows such a path need not name a volume, where filepath.IsAbs reports
// it as relative, so the same text has to reach the same answer from a root of
// either kind.
func (s *SuiteDotGit) TestModuleNestingWithRootedCommonDirOutsideRoot() {
	for _, relativeRoot := range []bool{false, true} {
		s.Run(fmt.Sprintf("relative root %t", relativeRoot), func() {
			root := s.T().TempDir()
			if relativeRoot {
				dir, err := os.MkdirTemp(".", "dotgit")
				s.Require().NoError(err)
				s.T().Cleanup(func() { s.NoError(os.RemoveAll(dir)) })
				root = dir
			}
			fs := osfs.New(root)
			s.Require().NoError(util.WriteFile(fs, "modules/lib/HEAD", []byte("ref: refs/heads/master\n"), 0o644))
			s.Require().NoError(util.WriteFile(fs, "modules/lib/commondir", []byte("/common\n"), 0o644))

			_, err := New(fs).Module("lib/refs/heads")
			s.ErrorContains(err, "is outside the filesystem")
		})
	}
}

func (s *SuiteDotGit) TestModuleNestingWithCommonDirInCommonRoot() {
	tests := []struct {
		name    string
		gitDir  bool
		wantErr error
	}{
		{name: "git directory", gitDir: true, wantErr: ErrModuleGitDirNested},
		{name: "plain directory"},
	}
	for _, tc := range tests {
		s.Run(tc.name, func() {
			root := s.T().TempDir()
			common := osfs.New(filepath.Join(root, ".git"))
			worktree := osfs.New(filepath.Join(root, ".git", "worktrees", "wt"))

			target := filepath.Join(common.Root(), "modules", "lib")
			s.Require().NoError(os.MkdirAll(target, 0o755))
			if tc.gitDir {
				s.Require().NoError(New(osfs.New(target)).Initialize())
			}

			s.Require().NoError(util.WriteFile(worktree, "modules/lib/HEAD", []byte("ref: refs/heads/master\n"), 0o644))
			s.Require().NoError(util.WriteFile(worktree, "modules/lib/commondir", []byte(target+"\n"), 0o644))

			_, err := New(NewRepositoryFilesystem(worktree, common)).Module("lib/refs/heads")
			s.ErrorIs(err, tc.wantErr)
		})
	}
}

// TestModuleNestingWithNonDirectoryObjectsAndRefs covers objects and refs
// entries that are not directories. Git accepts an executable file in place
// of either, so a malformed layout like this can still be a Git directory and
// the nesting under it is still refused.
func (s *SuiteDotGit) TestModuleNestingWithNonDirectoryObjectsAndRefs() {
	for _, mode := range []os.FileMode{0o644, 0o755} {
		s.Run(mode.String(), func() {
			fs := s.EmptyFS()
			s.Require().NoError(util.WriteFile(fs, "modules/lib/HEAD", []byte("ref: refs/heads/master\n"), 0o644))
			s.Require().NoError(util.WriteFile(fs, "modules/lib/objects", []byte("not a directory\n"), mode))
			s.Require().NoError(util.WriteFile(fs, "modules/lib/refs", []byte("not a directory\n"), mode))

			_, err := New(fs).Module("lib/refs/heads")
			s.ErrorIs(err, ErrModuleGitDirNested)
		})
	}
}

func (s *SuiteDotGit) TestModuleNestingWithOversizedCommonDir() {
	// A file at the limit is read, and a path of that length simply names
	// nothing, so the prefix is no Git directory and the name is accepted.
	// Only past the limit is the file itself refused.
	for _, tc := range []struct {
		name    string
		size    int
		wantErr string
	}{
		{name: "at the limit", size: 4096},
		{name: "past the limit", size: 4096 + 1, wantErr: "exceeds"},
	} {
		s.Run(tc.name, func() {
			fs := s.EmptyFS()
			s.Require().NoError(util.WriteFile(fs, "modules/lib/HEAD", []byte("ref: refs/heads/master\n"), 0o644))
			s.Require().NoError(util.WriteFile(fs, "modules/lib/commondir", bytes.Repeat([]byte("x"), tc.size), 0o644))

			_, err := New(fs).Module("lib/refs/heads")
			if tc.wantErr == "" {
				s.NoError(err)
				return
			}
			s.Require().Error(err)
			s.ErrorContains(err, tc.wantErr)
		})
	}
}

func (s *SuiteDotGit) TestModuleNestingBoundsTheQuotedCommonDir() {
	fs := s.EmptyFS()
	s.Require().NoError(util.WriteFile(fs, "modules/lib/HEAD", []byte("ref: refs/heads/master\n"), 0o644))
	escaping := strings.Repeat("../", maxCommonDirSize/8)
	s.Require().NoError(util.WriteFile(fs, "modules/lib/commondir", []byte(escaping), 0o644))

	_, err := New(fs).Module("lib/refs/heads")
	s.Require().Error(err)
	s.ErrorContains(err, "is outside the filesystem")
	s.Less(len(err.Error()), 4*maxCommonDirInError)
}

func (s *SuiteDotGit) TestModuleNestingWithCommonDirReadError() {
	fs := s.EmptyFS()
	s.Require().NoError(util.WriteFile(fs, "modules/lib/HEAD", []byte("ref: refs/heads/master\n"), 0o644))
	s.Require().NoError(fs.MkdirAll("modules/lib/commondir", 0o755))

	_, err := New(fs).Module("lib/refs/heads")
	s.Error(err)
}

func (s *SuiteDotGit) TestModuleRejectsNestingOnceOuterModuleExists() {
	d := New(s.EmptyFS())
	s.initModule(d, "lib/refs/heads")
	s.initModule(d, "lib")

	_, err := d.Module("lib/refs/heads")
	s.ErrorIs(err, ErrModuleGitDirNested)
}

func (s *SuiteDotGit) TestModuleAcceptsSlashNamesOnRepeatAccess() {
	d := New(s.EmptyFS())
	s.initModule(d, "lib/foo")

	for _, name := range []string{"lib/foo", "lib/bar", "deps/x"} {
		_, err := d.Module(name)
		s.NoError(err, "name %q", name)
	}
}

func (s *SuiteDotGit) TestModuleAcceptsNestingUnderIncompleteGitDir() {
	tests := []struct {
		name     string
		path     string
		contents []byte
	}{
		{name: "no HEAD", path: "HEAD"},
		{name: "invalid HEAD", path: "HEAD", contents: []byte("master\n")},
		{name: "no objects directory", path: "objects"},
		{name: "no refs directory", path: "refs"},
		{name: "missing common directory", path: "commondir", contents: []byte("missing\n")},
	}
	for _, tc := range tests {
		s.Run(tc.name, func() {
			d := New(s.EmptyFS())
			fs := s.initModule(d, "lib")
			s.Require().NoError(util.RemoveAll(fs, tc.path))
			if tc.contents != nil {
				s.Require().NoError(util.WriteFile(fs, tc.path, tc.contents, 0o644))
			}

			_, err := d.Module("lib/refs/heads")
			s.NoError(err)
		})
	}
}

type countingFS struct {
	billy.Filesystem
	probes int
}

func (c *countingFS) Stat(path string) (fs.FileInfo, error) {
	c.probes++
	return c.Filesystem.Stat(path)
}

func (c *countingFS) Lstat(path string) (fs.FileInfo, error) {
	c.probes++
	return c.Filesystem.Lstat(path)
}

func (c *countingFS) Open(path string) (billy.File, error) {
	c.probes++
	return c.Filesystem.Open(path)
}

func (s *SuiteDotGit) TestModuleDoesNotProbeForSeparatorFreeNames() {
	fs := &countingFS{Filesystem: s.EmptyFS()}
	d := New(fs)
	s.initModule(d, "lib")
	fs.probes = 0

	_, err := d.Module("lib")
	s.Require().NoError(err)
	s.Zero(fs.probes)
}

func (s *SuiteDotGit) TestReferenceNameRejectsEscapingNames() {
	d := New(s.EmptyFS())
	s.Require().NoError(d.Initialize())

	// A ".." component (or a control character) lets a reference name climb
	// out of its sub-tree into unrelated .git metadata such as config; a
	// malicious remote can advertise such a name and, after refspec mapping,
	// have it reach the storage layer.
	bad := []plumbing.ReferenceName{
		"refs/heads/../../config",
		"refs/remotes/origin/../../../config",
		"refs/heads/..",
		"refs/heads/foo\x00bar",
	}
	for _, n := range bad {
		ref := plumbing.NewHashReference(n, plumbing.NewHash("e8d3ffab552895c19b9fcf7aa264d277cde33881"))
		s.ErrorIs(d.SetRef(ref, nil), ErrReferenceNameEscape, "SetRef %q", n)

		_, err := d.Ref(n)
		s.ErrorIs(err, ErrReferenceNameEscape, "Ref %q", n)

		s.ErrorIs(d.RemoveRef(n), ErrReferenceNameEscape, "RemoveRef %q", n)

		_, err = d.ReflogWriter(n)
		s.ErrorIs(err, ErrReferenceNameEscape, "ReflogWriter %q", n)
	}

	// The rejected traversals must not have written .git/config.
	_, err := d.fs.Stat(configPath)
	s.Error(err, "traversal must not create .git/config")
}

func (s *SuiteDotGit) TestReferenceNameRejectsWindowsDisguisedTraversal() {
	d := New(s.EmptyFS())
	s.Require().NoError(d.Initialize())

	// On NTFS, ".." followed by trailing periods/spaces or an Alternate Data
	// Stream / $INDEX_ALLOCATION suffix is canonicalised back to "..", so a
	// literal `== ".."` check would miss these while the filesystem still
	// performs the parent-directory hop. These are pure-string checks, so the
	// containment must hold on every host, not only Windows.
	bad := []plumbing.ReferenceName{
		"refs/heads/..::$INDEX_ALLOCATION",
		"refs/heads/..:$DATA",
		"refs/heads/.. /config",
		"refs/heads/.../config",
	}
	for _, n := range bad {
		ref := plumbing.NewHashReference(n, plumbing.NewHash("e8d3ffab552895c19b9fcf7aa264d277cde33881"))
		s.ErrorIs(d.SetRef(ref, nil), ErrReferenceNameEscape, "SetRef %q", n)

		_, err := d.Ref(n)
		s.ErrorIs(err, ErrReferenceNameEscape, "Ref %q", n)
	}

	_, err := d.fs.Stat(configPath)
	s.Error(err, "traversal must not create .git/config")
}

func (s *SuiteDotGit) TestReferenceNameRejectsHFSDisguisedTraversal() {
	d := New(s.EmptyFS())
	s.Require().NoError(d.Initialize())

	// HFS+ strips a set of ignorable Unicode code points during
	// normalisation, so ".<U+200C>." (zero-width non-joiner) collapses to
	// ".." on disk. As above, this is a string-level check that must hold
	// regardless of host OS.
	n := plumbing.ReferenceName("refs/heads/." + "\u200c" + "./config")
	ref := plumbing.NewHashReference(n, plumbing.NewHash("e8d3ffab552895c19b9fcf7aa264d277cde33881"))
	s.ErrorIs(d.SetRef(ref, nil), ErrReferenceNameEscape, "SetRef %q", n)

	_, err := d.Ref(n)
	s.ErrorIs(err, ErrReferenceNameEscape, "Ref %q", n)

	_, err = d.fs.Stat(configPath)
	s.Error(err, "traversal must not create .git/config")
}

func (s *SuiteDotGit) TestReferenceNameRejectsDisguisedSelfReference() {
	d := New(s.EmptyFS())
	s.Require().NoError(d.Initialize())

	// A component that folds to a single "." names the directory it sits in,
	// so each of these resolves to refs/heads/main once joined: HFS+ drops the
	// ignorable code points, and NTFS trims the trailing space or truncates at
	// the Alternate Data Stream colon. HasUnsafeComponent is what stops them:
	// IsSafe compares components literally, and Validate only refuses the
	// spellings whose dot comes first, so rule 1 passes a component that
	// leads with the zero-width non-joiner and carries the dot second.
	for _, n := range []plumbing.ReferenceName{
		"refs/heads/\u200c./main",
		"refs/heads/.\u200c/main",
		"refs/\u200c./heads/main",
		"refs/heads/. /main",
		"refs/heads/.:$DATA/main",
	} {
		ref := plumbing.NewHashReference(n, plumbing.NewHash("e8d3ffab552895c19b9fcf7aa264d277cde33881"))
		s.ErrorIs(d.SetRef(ref, nil), ErrReferenceNameEscape, "SetRef %q", n)

		_, err := d.Ref(n)
		s.ErrorIs(err, ErrReferenceNameEscape, "Ref %q", n)

		s.ErrorIs(d.RemoveRef(n), ErrReferenceNameEscape, "RemoveRef %q", n)
	}

	// The aliasing itself only happens on HFS+ or NTFS, so what this asserts
	// on any host is that the name never became a path: nothing was stored
	// under refs/heads at all.
	entries, err := d.fs.ReadDir(d.fs.Join(refsPath, "heads"))
	s.NoError(err)
	s.Empty(entries)
}

func (s *SuiteDotGit) TestReferenceNameRejectsAbsoluteAndDriveNames() {
	d := New(s.EmptyFS())
	s.Require().NoError(d.Initialize())

	// A leading or trailing separator, or a drive-letter prefix, lets the
	// name collapse onto a top-level .git file (e.g. "/config" -> .git/config)
	// once joined. filepath.VolumeName alone would not catch "C:config" off
	// Windows, so these are rejected host-independently as validSubmoduleName
	// does.
	bad := []plumbing.ReferenceName{
		"/config",
		"\\config",
		"C:config",
		"refs/heads/foo/",
		"",
	}
	for _, n := range bad {
		ref := plumbing.NewHashReference(n, plumbing.NewHash("e8d3ffab552895c19b9fcf7aa264d277cde33881"))
		s.ErrorIs(d.SetRef(ref, nil), ErrReferenceNameEscape, "SetRef %q", n)
	}

	_, err := d.fs.Stat(configPath)
	s.Error(err, "must not create .git/config")
}

func (s *SuiteDotGit) TestReferenceNameRejectsTopLevelMetadata() {
	d := New(s.EmptyFS())
	s.Require().NoError(d.Initialize())

	// A single-level name that is neither under refs/ nor a root ref would
	// land on top-level .git metadata once joined. The lowercase spellings are
	// stopped by IsSafe; the uppercase ones are not (refname_is_safe accepts
	// any [A-Z_] one-level name) and are stopped by the root-ref allowlist —
	// they matter because a case-insensitive filesystem folds "CONFIG" onto
	// .git/config.
	bad := []plumbing.ReferenceName{
		"config", "config.worktree", "index", "packed-refs",
		"shallow", "hooks", "objects", "bar", "HEAD2", "head",
		"CONFIG", "INDEX", "SHALLOW", "DESCRIPTION", "COMMONDIR",
		"GITDIR", "LOGS", "MODULES", "BRANCHES", "REMOTES", "HOOKS",
		"INFO", "OBJECTS", "REFS", "WORKTREES", "PACKED_REFS",
		"COMMIT_EDITMSG", "MERGE_MSG",
		// A '-' satisfies is_root_ref_syntax, so IsRoot alone would let this
		// through; IsSafe running first is what stops it.
		"SOME-THING_HEAD",
	}
	for _, n := range bad {
		ref := plumbing.NewHashReference(n, plumbing.NewHash("e8d3ffab552895c19b9fcf7aa264d277cde33881"))
		s.ErrorIs(d.SetRef(ref, nil), ErrReferenceNameEscape, "SetRef %q", n)
		s.ErrorIs(d.RemoveRef(n), ErrReferenceNameEscape, "RemoveRef %q", n)
		_, err := d.Ref(n)
		s.ErrorIs(err, ErrReferenceNameEscape, "Ref %q", n)
	}

	for _, p := range []string{configPath, indexPath, shallowPath, packedRefsPath} {
		_, err := d.fs.Stat(p)
		s.Error(err, "must not create .git/%s", p)
	}
}

func (s *SuiteDotGit) TestReferenceNameRejectsNamesOnlyValidateCatches() {
	d := New(s.EmptyFS())
	s.Require().NoError(d.Initialize())

	// These are under refs/, escape nothing, and hold no component that folds
	// to a dot, so IsSafe and HasUnsafeComponent both pass them and only
	// Validate refuses them. The storage layer needs it because a fetch
	// reaches here with a name the remote chose, after refspec mapping.
	//
	// A ".lock" suffix is the one that does damage without looking like an
	// escape. Git never reads .git/refs/heads/main.lock as a reference, so the
	// name looks harmless, but that path is the lock file git creates to
	// update refs/heads/main: once one is left behind, every later update of
	// that ref fails with "File exists" and the advice that a lock file may be
	// stale, until someone deletes it by hand.
	bad := []plumbing.ReferenceName{
		"refs/heads/main.lock",
		"refs/remotes/origin/main.lock",
		"refs/heads/sub/main.lock",
		"refs/heads/.hidden",
		"refs/heads/foo bar",
		"refs/heads/foo~1",
		"refs/heads/foo^",
		"refs/heads/foo:bar",
		"refs/heads/foo?",
		"refs/heads/foo*",
		"refs/heads/foo[",
		"refs/heads/foo@{1}",
	}
	for _, n := range bad {
		ref := plumbing.NewHashReference(n, plumbing.NewHash("e8d3ffab552895c19b9fcf7aa264d277cde33881"))

		err := d.SetRef(ref, nil)
		s.ErrorIs(err, ErrReferenceNameEscape, "SetRef %q", n)
		// Assert the wrapped cause too, so the case keeps testing Validate
		// rather than passing on whichever check happens to run first.
		s.ErrorIs(err, plumbing.ErrInvalidReferenceName, "SetRef %q", n)

		_, err = d.ReflogWriter(n)
		s.ErrorIs(err, ErrReferenceNameEscape, "ReflogWriter %q", n)
		s.ErrorIs(err, plumbing.ErrInvalidReferenceName, "ReflogWriter %q", n)
	}

	entries, err := d.fs.ReadDir(d.fs.Join(refsPath, "heads"))
	s.NoError(err)
	s.Empty(entries, "no refused name may have become a path")
}

func (s *SuiteDotGit) TestSetRefRejectsInvalidSymbolicTarget() {
	d := New(s.EmptyFS())
	s.Require().NoError(d.Initialize())

	for _, target := range []plumbing.ReferenceName{
		"../../config",
		"refs/heads/../../config",
		"/etc/passwd",
		"config",
		"CONFIG",
		"refs/heads/con\x01fig",
	} {
		err := d.SetRef(plumbing.NewSymbolicReference("refs/remotes/origin/HEAD", target), nil)
		s.ErrorIs(err, ErrReferenceNameEscape, "target %q", target)
		s.ErrorIs(err, plumbing.ErrInvalidReferenceName, "target %q", target)
	}

	_, err := d.fs.Stat(d.fs.Join(refsPath, "remotes", "origin", "HEAD"))
	s.ErrorIs(err, os.ErrNotExist)

	s.NoError(d.SetRef(plumbing.NewSymbolicReference("refs/remotes/origin/HEAD", "refs/remotes/origin/main"), nil))
	s.NoError(d.SetRef(plumbing.NewSymbolicReference(plumbing.HEAD, plumbing.Invalid), nil),
		"git clone points HEAD at a placeholder that fails the format rules but is safe")
}

// Git's files backend updates refs/heads/main by creating refs/heads/main.lock
// beside it, so the longest reference git can move stops that suffix short of
// the longest one a directory entry can hold. go-git writes the file in place
// and would take the longer name, leaving a reference only go-git can move:
// git update-ref and git branch -f fail with ENAMETOOLONG, and nothing says so
// until one of them runs. A name is refused at creation instead.
//
// The two limits differ by where the component sits. Only the last one becomes
// the file git locks; the ones before it are directories, which stop at what
// the filesystem allows.
func (s *SuiteDotGit) TestReferenceNameRejectsNamesTooLongToLock() {
	d := New(s.EmptyFS())
	s.Require().NoError(d.Initialize())

	hash := plumbing.NewHash("e8d3ffab552895c19b9fcf7aa264d277cde33881")
	name := func(parts ...string) plumbing.ReferenceName {
		return plumbing.ReferenceName("refs/heads/" + strings.Join(parts, "/"))
	}
	rep := func(n int) string { return strings.Repeat("a", n) }

	good := []struct {
		description string
		name        plumbing.ReferenceName
	}{{
		description: "leaf at the lock limit",
		name:        name(rep(maxRefLeafLen)),
	}, {
		description: "directory at the component limit",
		name:        name(rep(maxRefComponentLen), "x"),
	}}
	for _, tt := range good {
		ref := plumbing.NewHashReference(tt.name, hash)

		s.NoError(d.SetRef(ref, nil), tt.description)

		got, err := d.Ref(tt.name)
		s.NoError(err, tt.description)
		s.Equal(hash, got.Hash(), tt.description)
	}

	bad := []struct {
		description string
		name        plumbing.ReferenceName
	}{{
		description: "leaf one byte past the lock limit",
		name:        name(rep(maxRefLeafLen + 1)),
	}, {
		description: "leaf at the component limit, which a lock file outgrows",
		name:        name(rep(maxRefComponentLen)),
	}, {
		description: "directory one byte past the component limit",
		name:        name(rep(maxRefComponentLen+1), "x"),
	}}
	for _, tt := range bad {
		ref := plumbing.NewHashReference(tt.name, hash)

		err := d.SetRef(ref, nil)
		s.ErrorIs(err, plumbing.ErrInvalidReferenceName, tt.description)

		_, err = d.ReflogWriter(tt.name)
		s.ErrorIs(err, plumbing.ErrInvalidReferenceName, tt.description)

		// The rejection has to stay the size of a message rather than the
		// size of the name it refuses.
		s.Less(len(err.Error()), 128, tt.description)

		_, err = d.Ref(tt.name)
		s.ErrorIs(err, plumbing.ErrReferenceNotFound, tt.description)
	}
}

// A name too malformed to write stays readable and removable, because that is
// the only way a repository already holding one gets cleaned up. Git splits the
// two the same way: transaction_refname_valid applies check_refname_format when
// the update carries a new object id and refname_is_safe alone when it does
// not, which is why git update-ref -d and git branch -D delete a broken ref.
func (s *SuiteDotGit) TestRefusedNamesStayReadableAndRemovable() {
	d := New(s.EmptyFS())
	s.Require().NoError(d.Initialize())

	hash := plumbing.NewHash("e8d3ffab552895c19b9fcf7aa264d277cde33881")
	for _, n := range []plumbing.ReferenceName{
		"refs/heads/main.lock",
		"refs/heads/.hidden",
		"refs/heads/foo bar",
		"refs/heads/foo~1",
	} {
		// Plant the file the way something other than go-git would have: a
		// pre-fix go-git, another tool, or a crashed git.
		p := d.fs.Join(strings.Split(string(n), "/")...)
		s.Require().NoError(util.WriteFile(d.fs, p, []byte(hash.String()+"\n"), 0o644))

		ref, err := d.Ref(n)
		s.Require().NoError(err, "Ref %q", n)
		s.Equal(hash, ref.Hash(), "Ref %q", n)

		s.NoError(d.RemoveRef(n), "RemoveRef %q", n)

		_, err = d.fs.Stat(p)
		s.True(os.IsNotExist(err), "%q must be gone from disk", n)
	}

	// The path-safety gate still applies to both, so a name that escapes is
	// refused whichever way it arrives.
	for _, n := range []plumbing.ReferenceName{
		"refs/heads/../../config",
		"CONFIG",
	} {
		_, err := d.Ref(n)
		s.ErrorIs(err, ErrReferenceNameEscape, "Ref %q", n)
		s.ErrorIs(d.RemoveRef(n), ErrReferenceNameEscape, "RemoveRef %q", n)
	}
}

func (s *SuiteDotGit) TestReferenceNameAcceptsBenignNames() {
	d := New(s.EmptyFS())
	s.Require().NoError(d.Initialize())
	for _, n := range []plumbing.ReferenceName{
		"HEAD", "ORIG_HEAD", "FETCH_HEAD", "MERGE_HEAD", "CHERRY_PICK_HEAD",
		"AUTO_MERGE", "MERGE_AUTOSTASH", "BISECT_EXPECTED_REV",
		"NOTES_MERGE_REF", "NOTES_MERGE_PARTIAL",
		"refs/heads/main", "refs/heads/release-1.2",
		"refs/tags/v1.0.0", "refs/remotes/origin/HEAD", "refs/stash",
	} {
		ref := plumbing.NewHashReference(n, plumbing.NewHash("e8d3ffab552895c19b9fcf7aa264d277cde33881"))
		s.Require().NoError(d.SetRef(ref, nil), "SetRef %q", n)

		got, err := d.Ref(n)
		s.Require().NoError(err, "Ref %q", n)
		s.Equal(n, got.Name(), "Ref %q", n)

		s.Require().NoError(d.RemoveRef(n), "RemoveRef %q", n)
	}
}

func (s *SuiteDotGit) TestInitialize() {
	fs := s.EmptyFS()

	dir := New(fs)

	err := dir.Initialize()
	s.Require().NoError(err)

	_, err = fs.Stat(fs.Join("objects", "info"))
	s.Require().NoError(err)

	_, err = fs.Stat(fs.Join("objects", "pack"))
	s.Require().NoError(err)

	_, err = fs.Stat(fs.Join("refs", "heads"))
	s.Require().NoError(err)

	_, err = fs.Stat(fs.Join("refs", "tags"))
	s.Require().NoError(err)
}

func (s *SuiteDotGit) TestSetRefs() {
	fs := s.EmptyFS()

	dir := New(fs)

	testSetRefs(s, dir)
}

func (s *SuiteDotGit) TestSetRefsNorwfs() {
	fs := s.EmptyFS()

	dir := New(&norwfs{fs})

	testSetRefs(s, dir)
}

func (s *SuiteDotGit) TestRefsHeadFirst() {
	fs, err := fixtures.Basic().ByTag(".git").One().DotGit()
	s.Require().NoError(err)
	dir := New(fs)
	refs, err := dir.Refs()
	s.Require().NoError(err)
	s.NotEqual(0, len(refs))
	s.Equal("HEAD", refs[0].Name().String())
}

func testSetRefs(s *SuiteDotGit, dir *DotGit) {
	firstFoo := plumbing.NewReferenceFromStrings(
		"refs/heads/foo",
		"e8d3ffab552895c19b9fcf7aa264d277cde33881",
	)
	err := dir.SetRef(firstFoo, nil)

	s.Require().NoError(err)

	err = dir.SetRef(plumbing.NewReferenceFromStrings(
		"refs/heads/symbolic",
		"ref: refs/heads/foo",
	), nil)

	s.Require().NoError(err)

	// A single-level, non-pseudo-ref name is refused: it is not under refs/
	// and its spelling is not the [A-Z_] pseudo-ref form (upstream
	// refname_is_safe rejects it likewise).
	err = dir.SetRef(plumbing.NewReferenceFromStrings(
		"bar",
		"e8d3ffab552895c19b9fcf7aa264d277cde33881",
	), nil)
	s.ErrorIs(err, ErrReferenceNameEscape)

	err = dir.SetRef(plumbing.NewReferenceFromStrings(
		"refs/heads/feature/baz",
		"e8d3ffab552895c19b9fcf7aa264d277cde33881",
	), nil)
	s.Require().NoError(err)

	refs, err := dir.Refs()
	s.Require().NoError(err)
	s.Len(refs, 3)

	ref := findReference(refs, "refs/heads/foo")
	s.NotNil(ref)
	s.Equal("e8d3ffab552895c19b9fcf7aa264d277cde33881", ref.Hash().String())

	ref = findReference(refs, "refs/heads/symbolic")
	s.NotNil(ref)
	s.Equal("refs/heads/foo", ref.Target().String())

	ref = findReference(refs, "bar")
	s.Nil(ref)

	_, err = dir.readReferenceFile(".", "refs/heads/feature/baz")
	s.Require().NoError(err)

	_, err = dir.readReferenceFile(".", "refs/heads/feature")
	s.ErrorIs(err, ErrIsDir)

	ref, err = dir.Ref("refs/heads/foo")
	s.Require().NoError(err)
	s.NotNil(ref)
	s.Equal("e8d3ffab552895c19b9fcf7aa264d277cde33881", ref.Hash().String())

	ref, err = dir.Ref("refs/heads/symbolic")
	s.Require().NoError(err)
	s.NotNil(ref)
	s.Equal("refs/heads/foo", ref.Target().String())

	// "bar" was refused at write time and is refused at read time too.
	_, err = dir.Ref("bar")
	s.ErrorIs(err, ErrReferenceNameEscape)

	// Check that SetRef with a non-nil `old` works.
	err = dir.SetRef(plumbing.NewReferenceFromStrings(
		"refs/heads/foo",
		"6ecf0ef2c2dffb796033e5a02219af86ec6584e5",
	), firstFoo)
	s.Require().NoError(err)

	// `firstFoo` is no longer the right `old` reference, so this
	// should fail.
	err = dir.SetRef(plumbing.NewReferenceFromStrings(
		"refs/heads/foo",
		"6ecf0ef2c2dffb796033e5a02219af86ec6584e5",
	), firstFoo)
	s.NotNil(err)
}

func (s *SuiteDotGit) TestRefsFromPackedRefs() {
	fs, err := fixtures.Basic().ByTag(".git").One().DotGit()
	s.Require().NoError(err)
	dir := New(fs)

	refs, err := dir.Refs()
	s.Require().NoError(err)

	ref := findReference(refs, "refs/remotes/origin/branch")
	s.NotNil(ref)
	s.Equal("e8d3ffab552895c19b9fcf7aa264d277cde33881", ref.Hash().String())
}

func (s *SuiteDotGit) TestRefsFromReferenceFile() {
	fs, err := fixtures.Basic().ByTag(".git").One().DotGit()
	s.Require().NoError(err)
	dir := New(fs)

	refs, err := dir.Refs()
	s.Require().NoError(err)

	ref := findReference(refs, "refs/remotes/origin/HEAD")
	s.NotNil(ref)
	s.Equal(plumbing.SymbolicReference, ref.Type())
	s.Equal("refs/remotes/origin/master", string(ref.Target()))
}

type referenceReadErrorFS struct {
	billy.Filesystem
	phase string
	err   error
}

func (f referenceReadErrorFS) Stat(name string) (os.FileInfo, error) {
	if f.Join(name) == f.Join("refs", "heads", "main") && f.phase == "stat" {
		return nil, f.err
	}
	return f.Filesystem.Stat(name)
}

func (f referenceReadErrorFS) Open(name string) (billy.File, error) {
	if f.Join(name) != f.Join("refs", "heads", "main") {
		return f.Filesystem.Open(name)
	}
	if f.phase == "open" {
		return nil, f.err
	}
	file, err := f.Filesystem.Open(name)
	if err != nil {
		return nil, err
	}
	return referenceReadErrorFile{File: file, phase: f.phase, err: f.err}, nil
}

type referenceReadErrorFile struct {
	billy.File
	phase string
	err   error
}

func (f referenceReadErrorFile) Read(p []byte) (int, error) {
	if f.phase == "read" {
		return 0, f.err
	}
	return f.File.Read(p)
}

func (f referenceReadErrorFile) Close() error {
	if err := f.File.Close(); err != nil {
		return err
	}
	if f.phase == "close" {
		return f.err
	}
	return nil
}

func (s *SuiteDotGit) TestRefPreservesLooseReadErrors() {
	for _, phase := range []string{"stat", "open", "read", "close"} {
		for _, packed := range []bool{false, true} {
			s.Run(fmt.Sprintf("%s/packed=%t", phase, packed), func() {
				fs := s.EmptyFS()
				s.Require().NoError(util.WriteFile(fs, "refs/heads/main", []byte("1111111111111111111111111111111111111111\n"), 0o644))
				if packed {
					s.Require().NoError(util.WriteFile(fs, "packed-refs", []byte("2222222222222222222222222222222222222222 refs/heads/main\n"), 0o644))
				}
				d := New(referenceReadErrorFS{Filesystem: fs, phase: phase, err: fmt.Errorf("reading loose reference: %w", io.ErrUnexpectedEOF)})
				ref, err := d.Ref("refs/heads/main")
				s.Require().ErrorIs(err, io.ErrUnexpectedEOF)
				s.Require().Nil(ref)
			})
		}
	}
}

func (s *SuiteDotGit) TestRefPackedFallback() {
	for _, kind := range []string{"missing", "directory", "empty", "loose"} {
		s.Run(kind, func() {
			fs := s.EmptyFS()
			packedHash := plumbing.NewHash("1111111111111111111111111111111111111111")
			looseHash := plumbing.NewHash("2222222222222222222222222222222222222222")
			s.Require().NoError(util.WriteFile(fs, "packed-refs", []byte(packedHash.String()+" refs/heads/main\n"), 0o644))
			switch kind {
			case "directory":
				s.Require().NoError(fs.MkdirAll("refs/heads/main", 0o755))
			case "empty":
				s.Require().NoError(util.WriteFile(fs, "refs/heads/main", nil, 0o644))
			case "loose":
				s.Require().NoError(util.WriteFile(fs, "refs/heads/main", []byte(looseHash.String()+"\n"), 0o644))
			}
			ref, err := New(fs).Ref("refs/heads/main")
			s.Require().NoError(err)
			expected := packedHash
			if kind == "loose" {
				expected = looseHash
			}
			s.Require().Equal(expected, ref.Hash())
		})
	}
}

func (s *SuiteDotGit) TestRefEmptyWithoutPackedEntry() {
	fs := s.EmptyFS()
	s.Require().NoError(util.WriteFile(fs, "ORIG_HEAD", nil, 0o644))
	ref, err := New(fs).Ref("ORIG_HEAD")
	s.Require().ErrorIs(err, plumbing.ErrReferenceNotFound)
	s.Require().Nil(ref)
}

func (s *SuiteDotGit) TestRefFetchHead() {
	const (
		first       = "1111111111111111111111111111111111111111"
		second      = "2222222222222222222222222222222222222222"
		firstSHA256 = "1111111111111111111111111111111111111111111111111111111111111111"
	)
	for _, tc := range []struct {
		name    string
		content string
		want    string
	}{
		{name: "one line", content: first + "\t\tbranch 'main' of example.com:repo\n", want: first},
		{name: "first of two lines", content: first + "\t\tbranch 'main' of .\n" + second + "\tnot-for-merge\tbranch 'dev' of .\n", want: first},
		{name: "not-for-merge first", content: second + "\tnot-for-merge\tbranch 'dev' of .\n" + first + "\t\tbranch 'main' of .\n", want: second},
		{name: "CRLF", content: first + "\t\tbranch 'main' of .\r\n", want: first},
		{name: "space separator", content: first + " branch 'main' of .\n", want: first},
		{name: "object id only", content: first + "\n", want: first},
		{name: "no trailing newline", content: first, want: first},
		{name: "uppercase", content: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" + "\t\tbranch 'main' of .\n", want: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		{name: "SHA-256", content: firstSHA256 + "\t\tbranch 'main' of .\n", want: firstSHA256},
		{name: "empty"},
		{name: "blank first line", content: "\n" + first + "\t\tbranch 'main' of .\n"},
		{name: "garbage first line", content: "garbage\n" + first + "\t\tbranch 'main' of .\n"},
		{name: "leading space", content: " " + first + "\t\tbranch 'main' of .\n"},
		{name: "short object id", content: first[:10] + "\t\tbranch 'main' of .\n"},
		{name: "object id runs into text", content: first + "branch\n"},
		{name: "symbolic", content: "ref: refs/heads/main\n"},
	} {
		s.Run(tc.name, func() {
			fs := s.EmptyFS()
			s.Require().NoError(util.WriteFile(fs, "refs/heads/main", []byte(second+"\n"), 0o644))
			s.Require().NoError(util.WriteFile(fs, "FETCH_HEAD", []byte(tc.content), 0o644))

			ref, err := New(fs).Ref("FETCH_HEAD")
			if tc.want == "" {
				s.Require().ErrorIs(err, plumbing.ErrReferenceNotFound)
				s.Require().Nil(ref)
				return
			}
			s.Require().NoError(err)
			s.Equal(plumbing.HashReference, ref.Type())
			s.Equal(plumbing.ReferenceName("FETCH_HEAD"), ref.Name())
			s.Equal(tc.want, ref.Hash().String())
		})
	}
}

func BenchmarkRefMultipleTimes(b *testing.B) {
	fs, err := fixtures.Basic().ByTag(".git").One().DotGit()
	if err != nil {
		b.Fatal(err)
	}
	refname := plumbing.ReferenceName("refs/remotes/origin/branch")

	dir := New(fs)
	_, err = dir.Ref(refname)
	if err != nil {
		b.Fatalf("unexpected error: %s", err)
	}

	for b.Loop() {
		_, err := dir.Ref(refname)
		if err != nil {
			b.Fatalf("unexpected error: %s", err)
		}
	}
}

func (s *SuiteDotGit) TestRemoveRefFromReferenceFile() {
	fs, err := fixtures.Basic().ByTag(".git").One().DotGit()
	s.Require().NoError(err)
	dir := New(fs)

	name := plumbing.ReferenceName("refs/remotes/origin/HEAD")
	err = dir.RemoveRef(name)
	s.Require().NoError(err)

	refs, err := dir.Refs()
	s.Require().NoError(err)

	ref := findReference(refs, string(name))
	s.Nil(ref)
}

func (s *SuiteDotGit) TestRemoveRefFromPackedRefs() {
	fs, err := fixtures.Basic().ByTag(".git").One().DotGit()
	s.Require().NoError(err)
	dir := New(fs)

	name := plumbing.ReferenceName("refs/remotes/origin/master")
	err = dir.RemoveRef(name)
	s.Require().NoError(err)

	b, err := util.ReadFile(fs, packedRefsPath)
	s.Require().NoError(err)

	s.Equal(""+
		"# pack-refs with: peeled fully-peeled \n"+
		"6ecf0ef2c2dffb796033e5a02219af86ec6584e5 refs/heads/master\n"+
		"e8d3ffab552895c19b9fcf7aa264d277cde33881 refs/remotes/origin/branch\n",
		string(b))
}

func (s *SuiteDotGit) TestRemoveAnnotatedTagFromPackedRefs() {
	const head = "1111111111111111111111111111111111111111"
	const firstTag = "2222222222222222222222222222222222222222"
	const secondTag = "3333333333333333333333333333333333333333"
	const secondPeeled = "4444444444444444444444444444444444444444"
	packedRefs := "# pack-refs with: peeled fully-peeled sorted\n" +
		head + " refs/heads/main\n" +
		firstTag + " refs/tags/first\n" +
		"^" + head + "\n" +
		secondTag + " refs/tags/second\n" +
		"^" + secondPeeled + "\n"

	for _, tc := range []struct {
		scenario string
		name     plumbing.ReferenceName
		input    string
		expected string
	}{
		{
			scenario: "first tag after branch",
			name:     "refs/tags/first",
			expected: "# pack-refs with: peeled fully-peeled sorted\n" +
				head + " refs/heads/main\n" +
				secondTag + " refs/tags/second\n" +
				"^" + secondPeeled + "\n",
		},
		{
			scenario: "last tag",
			name:     "refs/tags/second",
			expected: "# pack-refs with: peeled fully-peeled sorted\n" +
				head + " refs/heads/main\n" +
				firstTag + " refs/tags/first\n" +
				"^" + head + "\n",
		},
		{
			scenario: "first packed entry",
			name:     "refs/tags/first",
			input: "# pack-refs with: peeled fully-peeled sorted\n" +
				firstTag + " refs/tags/first\n" +
				"^" + head + "\n" +
				secondTag + " refs/tags/second\n" +
				"^" + secondPeeled + "\n",
			expected: "# pack-refs with: peeled fully-peeled sorted\n" +
				secondTag + " refs/tags/second\n" +
				"^" + secondPeeled + "\n",
		},
	} {
		s.Run(tc.scenario, func() {
			fs := s.EmptyFS()
			input := packedRefs
			if tc.input != "" {
				input = tc.input
			}
			s.Require().NoError(util.WriteFile(fs, packedRefsPath, []byte(input), 0o644))
			s.Require().NoError(New(fs).RemoveRef(tc.name))

			actual, err := util.ReadFile(fs, packedRefsPath)
			s.Require().NoError(err)
			s.Equal(tc.expected, string(actual))
		})
	}
}

func (s *SuiteDotGit) TestRemoveRefFromReferenceFileAndPackedRefs() {
	fs, err := fixtures.Basic().ByTag(".git").One().DotGit()
	s.Require().NoError(err)
	dir := New(fs)

	// Make a ref file for a ref that's already in `packed-refs`.
	err = dir.SetRef(plumbing.NewReferenceFromStrings(
		"refs/remotes/origin/branch",
		"e8d3ffab552895c19b9fcf7aa264d277cde33881",
	), nil)
	s.Require().NoError(err)

	// Make sure it only appears once in the refs list.
	refs, err := dir.Refs()
	s.Require().NoError(err)
	found := false
	for _, ref := range refs {
		if ref.Name() == "refs/remotes/origin/branch" {
			s.False(found)
			found = true
		}
	}

	name := plumbing.ReferenceName("refs/remotes/origin/branch")
	err = dir.RemoveRef(name)
	s.Require().NoError(err)

	b, err := util.ReadFile(fs, packedRefsPath)
	s.Require().NoError(err)

	s.Equal(""+
		"# pack-refs with: peeled fully-peeled \n"+
		"6ecf0ef2c2dffb796033e5a02219af86ec6584e5 refs/heads/master\n"+
		"6ecf0ef2c2dffb796033e5a02219af86ec6584e5 refs/remotes/origin/master\n",
		string(b))

	refs, err = dir.Refs()
	s.Require().NoError(err)

	ref := findReference(refs, string(name))
	s.Nil(ref)
}

func (s *SuiteDotGit) TestRemoveRefNonExistent() {
	fs, err := fixtures.Basic().ByTag(".git").One().DotGit()
	s.Require().NoError(err)
	dir := New(fs)

	before, err := util.ReadFile(fs, packedRefsPath)
	s.Require().NoError(err)

	name := plumbing.ReferenceName("refs/heads/nonexistent")
	err = dir.RemoveRef(name)
	s.Require().NoError(err)

	after, err := util.ReadFile(fs, packedRefsPath)
	s.Require().NoError(err)

	s.Equal(string(after), string(before))
}

func (s *SuiteDotGit) TestRemoveRefCleansEmptyParentDirs() {
	fs := s.EmptyFS()
	dir := New(fs)

	ref := plumbing.NewReferenceFromStrings("refs/heads/feature/branch-1", "e8d3ffab552895c19b9fcf7aa264d277cde33881")
	s.Require().NoError(dir.SetRef(ref, nil))

	_, err := fs.Stat("refs/heads/feature/branch-1")
	s.Require().NoError(err)
	_, err = fs.Stat("refs/heads/feature")
	s.Require().NoError(err)
	_, err = fs.Stat("refs/heads")
	s.Require().NoError(err)

	s.Require().NoError(dir.RemoveRef(ref.Name()))

	_, err = fs.Stat("refs/heads/feature/branch-1")
	s.Require().ErrorIs(err, os.ErrNotExist)
	_, err = fs.Stat("refs/heads/feature")
	s.Require().ErrorIs(err, os.ErrNotExist)

	// Spares refs/heads and refs/ matching upstream Git
	_, err = fs.Stat("refs/heads")
	s.Require().NoError(err, "refs/heads must not be removed")
	_, err = fs.Stat("refs")
	s.Require().NoError(err, "refs must not be removed")
}

func (s *SuiteDotGit) TestRemoveRefPreservesRefsHeadsWhenOnlyRef() {
	fs := s.EmptyFS()
	dir := New(fs)

	ref := plumbing.NewReferenceFromStrings("refs/heads/main", "e8d3ffab552895c19b9fcf7aa264d277cde33881")
	s.Require().NoError(dir.SetRef(ref, nil))

	s.Require().NoError(dir.RemoveRef(ref.Name()))

	_, err := fs.Stat("refs/heads")
	s.Require().NoError(err, "refs/heads must not be removed even when it becomes empty")
}

func (s *SuiteDotGit) TestRemoveRefPreservesNonEmptyParentDirs() {
	fs := s.EmptyFS()
	dir := New(fs)

	ref1 := plumbing.NewReferenceFromStrings("refs/heads/feature/branch-1", "e8d3ffab552895c19b9fcf7aa264d277cde33881")
	ref2 := plumbing.NewReferenceFromStrings("refs/heads/feature/branch-2", "a8d3ffab552895c19b9fcf7aa264d277cde33881")
	s.Require().NoError(dir.SetRef(ref1, nil))
	s.Require().NoError(dir.SetRef(ref2, nil))

	s.Require().NoError(dir.RemoveRef(ref1.Name()))

	_, err := fs.Stat("refs/heads/feature")
	s.Require().NoError(err, "feature directory must not be removed while sibling exists")
	_, err = fs.Stat("refs/heads/feature/branch-2")
	s.Require().NoError(err)
}

func (s *SuiteDotGit) TestRemoveRefAllowsCreatingConflictingRef() {
	// Reproduce and verify fix for issue #1822:
	// After deleting refs/heads/bugfix/1, creating refs/heads/bugfix must succeed.
	fs := s.EmptyFS()
	dir := New(fs)

	nestedRef := plumbing.NewReferenceFromStrings("refs/heads/bugfix/1", "e8d3ffab552895c19b9fcf7aa264d277cde33881")
	s.Require().NoError(dir.SetRef(nestedRef, nil))

	s.Require().NoError(dir.RemoveRef(nestedRef.Name()))

	conflictingRef := plumbing.NewReferenceFromStrings("refs/heads/bugfix", "a8d3ffab552895c19b9fcf7aa264d277cde33881")
	s.Require().NoError(dir.SetRef(conflictingRef, nil))

	got, err := dir.Ref("refs/heads/bugfix")
	s.Require().NoError(err)
	s.Require().Equal(conflictingRef.Hash(), got.Hash())
}

func (s *SuiteDotGit) TestRemoveRefInvalidPackedRefs() {
	fs, err := fixtures.Basic().ByTag(".git").One().DotGit()
	s.Require().NoError(err)
	dir := New(fs)

	brokenContent := "BROKEN STUFF REALLY BROKEN"

	err = util.WriteFile(fs, packedRefsPath, []byte(brokenContent), os.FileMode(0o755))
	s.Require().NoError(err)

	name := plumbing.ReferenceName("refs/heads/nonexistent")
	err = dir.RemoveRef(name)
	s.NotNil(err)

	after, err := util.ReadFile(fs, packedRefsPath)
	s.Require().NoError(err)

	s.Equal(string(after), brokenContent)
}

func (s *SuiteDotGit) TestRemoveRefInvalidPackedRefs2() {
	fs, err := fixtures.Basic().ByTag(".git").One().DotGit()
	s.Require().NoError(err)
	dir := New(fs)

	brokenContent := strings.Repeat("a", bufio.MaxScanTokenSize*2)

	err = util.WriteFile(fs, packedRefsPath, []byte(brokenContent), os.FileMode(0o755))
	s.Require().NoError(err)

	name := plumbing.ReferenceName("refs/heads/nonexistent")
	err = dir.RemoveRef(name)
	s.NotNil(err)

	after, err := util.ReadFile(fs, packedRefsPath)
	s.Require().NoError(err)

	s.Equal(string(after), brokenContent)
}

func (s *SuiteDotGit) TestRefsFromHEADFile() {
	fs, err := fixtures.Basic().ByTag(".git").One().DotGit()
	s.Require().NoError(err)
	dir := New(fs)

	refs, err := dir.Refs()
	s.Require().NoError(err)

	ref := findReference(refs, "HEAD")
	s.NotNil(ref)
	s.Equal(plumbing.SymbolicReference, ref.Type())
	s.Equal("refs/heads/master", string(ref.Target()))
}

func (s *SuiteDotGit) TestConfig() {
	fs, err := fixtures.Basic().ByTag(".git").One().DotGit()
	s.Require().NoError(err)
	dir := New(fs)

	file, err := dir.Config()
	s.Require().NoError(err)
	s.Equal("config", filepath.Base(file.Name()))
}

func (s *SuiteDotGit) TestConfigWriteAndConfig() {
	fs := s.EmptyFS()

	dir := New(fs)

	f, err := dir.ConfigWriter()
	s.Require().NoError(err)

	_, err = f.Write([]byte("foo"))
	s.Require().NoError(err)

	f, err = dir.Config()
	s.Require().NoError(err)

	cnt, err := io.ReadAll(f)
	s.Require().NoError(err)

	s.Equal("foo", string(cnt))
}

func (s *SuiteDotGit) TestIndex() {
	fs, err := fixtures.Basic().ByTag(".git").One().DotGit()
	s.Require().NoError(err)
	dir := New(fs)

	idx, err := dir.Index()
	s.Require().NoError(err)
	s.NotNil(idx)
}

func (s *SuiteDotGit) TestIndexWriteAndIndex() {
	fs := s.EmptyFS()

	dir := New(fs)

	f, err := dir.IndexWriter()
	s.Require().NoError(err)

	_, err = f.Write([]byte("foo"))
	s.Require().NoError(err)

	f, err = dir.Index()
	s.Require().NoError(err)

	cnt, err := io.ReadAll(f)
	s.Require().NoError(err)

	s.Equal("foo", string(cnt))
}

func (s *SuiteDotGit) TestShallow() {
	fs, err := fixtures.Basic().ByTag(".git").One().DotGit()
	s.Require().NoError(err)
	dir := New(fs)

	file, err := dir.Shallow()
	s.Require().NoError(err)
	s.Nil(file)
}

func (s *SuiteDotGit) TestShallowWriteAndShallow() {
	fs := s.EmptyFS()

	dir := New(fs)

	f, err := dir.ShallowWriter()
	s.Require().NoError(err)

	_, err = f.Write([]byte("foo"))
	s.Require().NoError(err)

	f, err = dir.Shallow()
	s.Require().NoError(err)

	cnt, err := io.ReadAll(f)
	s.Require().NoError(err)

	s.Equal("foo", string(cnt))
}

func findReference(refs []*plumbing.Reference, name string) *plumbing.Reference {
	n := plumbing.ReferenceName(name)
	for _, ref := range refs {
		if ref.Name() == n {
			return ref
		}
	}

	return nil
}

func (s *SuiteDotGit) TestObjectPacks() {
	f := fixtures.Basic().ByTag(".git").One()
	fs, err := f.DotGit()
	s.Require().NoError(err)
	dir := New(fs)

	testObjectPacks(s, fs, dir, f)
}

func (s *SuiteDotGit) TestObjectPacksExclusive() {
	f := fixtures.Basic().ByTag(".git").One()
	fs, err := f.DotGit()
	s.Require().NoError(err)
	dir := NewWithOptions(fs, Options{ExclusiveAccess: true})

	testObjectPacks(s, fs, dir, f)
}

func testObjectPacks(s *SuiteDotGit, fs billy.Filesystem, dir *DotGit, f *fixtures.Fixture) {
	// A well-named pack without a matching index is not readable and must not
	// be enumerated.
	orphan, err := fs.Create("objects/pack/pack-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.pack")
	s.Require().NoError(err)
	s.Require().NoError(orphan.Close())

	indexWithoutPack, err := fs.Create("objects/pack/pack-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb.idx")
	s.Require().NoError(err)
	s.Require().NoError(indexWithoutPack.Close())

	for _, base := range []string{
		"pack-cccc",
		"pack-DDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDD",
		"pack-eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee",
	} {
		for _, ext := range []string{packExt, idxExt} {
			file, err := fs.Create("objects/pack/" + base + ext)
			s.Require().NoError(err)
			s.Require().NoError(file.Close())
		}
	}

	hashes, err := dir.ObjectPacks()
	s.Require().NoError(err)
	s.Len(hashes, 1)
	s.Equal(plumbing.NewHash(f.PackfileHash), hashes[0])

	// Make sure that a random file in the pack directory doesn't
	// break everything.
	badFile, err := fs.Create("objects/pack/OOPS_THIS_IS_NOT_RIGHT.pack")
	s.Require().NoError(err)
	err = badFile.Close()
	s.Require().NoError(err)
	// temporary file generated by git gc
	tmpFile, err := fs.Create("objects/pack/.tmp-11111-pack-58rf8y4wm1b1k52bpe0kdlx6lpreg6ahso8n3ylc.pack")
	s.Require().NoError(err)
	err = tmpFile.Close()
	s.Require().NoError(err)

	hashes2, err := dir.ObjectPacks()
	s.Require().NoError(err)
	s.Len(hashes2, 1)
	s.Equal(hashes2[0], hashes[0])
}

func (s *SuiteDotGit) TestObjectPack() {
	f := fixtures.Basic().ByTag(".git").One()
	fs, err := f.DotGit()
	s.Require().NoError(err)
	dir := New(fs)

	pack, err := dir.ObjectPack(plumbing.NewHash(f.PackfileHash))
	s.Require().NoError(err)
	s.Equal(".pack", filepath.Ext(pack.Name()))
}

func (s *SuiteDotGit) TestObjectPackIdx() {
	f := fixtures.Basic().ByTag(".git").One()
	fs, err := f.DotGit()
	s.Require().NoError(err)
	dir := New(fs)

	idx, err := dir.ObjectPackIdx(plumbing.NewHash(f.PackfileHash))
	s.Require().NoError(err)
	s.Equal(".idx", filepath.Ext(idx.Name()))
	s.Nil(idx.Close())
}

func TestOpenPackRevReadFromDisk(t *testing.T) {
	t.Parallel()

	dot, h, _ := createPackWithRev(t, Options{
		ReadReverseIndex:  true,
		WriteReverseIndex: true,
	})

	rev, err := dot.OpenPackRev(h)
	require.NoError(t, err)

	var hdr [4]byte
	_, err = rev.ReadAt(hdr[:], 0)
	require.NoError(t, err)
	assert.Equal(t, [4]byte{'R', 'I', 'D', 'X'}, hdr)

	require.NoError(t, rev.Close())
}

func TestOpenPackRevIgnoreReverseIndex(t *testing.T) {
	t.Parallel()

	dot, h, fs := createPackWithRev(t, Options{
		ReadReverseIndex:  true,
		WriteReverseIndex: true,
	})

	// Overwrite the .rev with garbage.
	revPath := fmt.Sprintf("objects/pack/pack-%s.rev", h)
	corruptRevFile(t, fs, revPath, []byte("corrupt rev data"))

	rev, err := dot.OpenPackRev(h)
	require.NoError(t, err)

	var hdr [4]byte
	_, err = rev.ReadAt(hdr[:], 0)
	require.NoError(t, err)
	assert.NotEqual(t, [4]byte{'R', 'I', 'D', 'X'}, hdr)
	require.NoError(t, rev.Close())

	// Re-open DotGit with ReadReverseIndex=false so the corrupt disk
	// file is ignored and a fresh rev is generated instead.
	dot = NewWithOptions(fs, Options{
		ReadReverseIndex:  false,
		WriteReverseIndex: true,
	})

	rev, err = dot.OpenPackRev(h)
	require.NoError(t, err)

	_, err = rev.ReadAt(hdr[:], 0)
	require.NoError(t, err)
	assert.Equal(t, [4]byte{'R', 'I', 'D', 'X'}, hdr, "generated rev should have valid RIDX header")
	require.NoError(t, rev.Close())
}

func TestOpenPackRevNoRevFileOnDisk(t *testing.T) {
	t.Parallel()

	_, h, fs := createPackWithRev(t, Options{
		ReadReverseIndex:  false,
		WriteReverseIndex: false,
	})

	revPath := fmt.Sprintf("objects/pack/pack-%s.rev", h)
	_, err := fs.Stat(revPath)
	require.True(t, os.IsNotExist(err), ".rev file should not exist on disk")

	dot := NewWithOptions(fs, Options{ReadReverseIndex: false})
	rev, err := dot.OpenPackRev(h)
	require.NoError(t, err)

	var hdr [4]byte
	_, err = rev.ReadAt(hdr[:], 0)
	require.NoError(t, err)
	assert.Equal(t, [4]byte{'R', 'I', 'D', 'X'}, hdr)
	require.NoError(t, rev.Close())
}

func TestOpenRevFileDoesNotExist(t *testing.T) {
	t.Parallel()

	_, h, fs := createPackWithRev(t, Options{
		ReadReverseIndex:  false,
		WriteReverseIndex: false,
	})

	// ReadReverseIndex=true tries to open the .rev from disk — which
	// does not exist. Generate one on demand.
	dot := NewWithOptions(fs, Options{ReadReverseIndex: true})
	_, err := dot.OpenPackRev(h)
	require.NoError(t, err)
}

func TestOpenPackRevGeneratedMatchesDisk(t *testing.T) {
	t.Parallel()

	dot, h, fs := createPackWithRev(t, Options{
		ReadReverseIndex:  true,
		WriteReverseIndex: true,
	})

	diskRev, err := dot.OpenPackRev(h)
	require.NoError(t, err)

	diskData, err := io.ReadAll(diskRev)
	require.NoError(t, err)
	require.NoError(t, diskRev.Close())

	genDot := NewWithOptions(fs, Options{ReadReverseIndex: false})
	genRev, err := genDot.OpenPackRev(h)
	require.NoError(t, err)

	genData, err := io.ReadAll(genRev)
	require.NoError(t, err)
	require.NoError(t, genRev.Close())

	assert.Equal(t, diskData, genData, "generated rev should be byte-identical to on-disk rev")
}

func TestOpenPackRevUsableByLazyIndex(t *testing.T) {
	t.Parallel()

	dot, h, _ := createPackWithRev(t, Options{
		ReadReverseIndex:  false,
		WriteReverseIndex: false,
	})

	openIdx := func() (idxfile.ReadAtCloser, error) {
		return dot.ObjectPackIdx(h)
	}
	openRev := func() (idxfile.ReadAtCloser, error) {
		return dot.OpenPackRev(h)
	}

	idx, err := idxfile.NewLazyIndex(openIdx, openRev, h)
	require.NoError(t, err)
	defer idx.Close()

	// Verify we can look up a known object by offset → hash (uses the rev).
	// First get an entry via the forward index to obtain a known offset.
	entries, err := idx.Entries()
	require.NoError(t, err)

	entry, err := entries.Next()
	require.NoError(t, err)
	require.NoError(t, entries.Close())

	// Use FindHash (reverse lookup) which relies on the rev data.
	got, err := idx.FindHash(int64(entry.Offset))
	require.NoError(t, err)
	assert.Equal(t, entry.Hash, got, "FindHash via generated rev should return the correct hash")
}

// createPackWithRev creates a packfile from the basic fixture and returns
// the DotGit, the pack hash, and the filesystem. The DotGit is created
// with the given options.
func createPackWithRev(t *testing.T, opts Options) (*DotGit, plumbing.Hash, billy.Filesystem) {
	t.Helper()

	f := fixtures.Basic().One()
	fs := osfs.New(t.TempDir())
	dot := NewWithOptions(fs, opts)
	require.NoError(t, dot.Initialize())

	w, err := dot.NewObjectPack()
	require.NoError(t, err)

	pf, pfErr := f.Packfile()
	require.NoError(t, pfErr)
	_, err = io.Copy(w, pf)
	require.NoError(t, err)
	require.NoError(t, w.Close())

	h := plumbing.NewHash(f.PackfileHash)
	return dot, h, fs
}

// corruptRevFile overwrites the file at path with the given data,
// handling the read-only permissions set by fixPermissions.
func corruptRevFile(t *testing.T, fs billy.Filesystem, path string, data []byte) {
	t.Helper()
	if chmodFS, ok := fs.(billy.Chmod); ok {
		require.NoError(t, chmodFS.Chmod(path, 0o644))
	}
	f, err := fs.Create(path)
	require.NoError(t, err)
	_, err = f.Write(data)
	require.NoError(t, err)
	require.NoError(t, f.Close())
}

func (s *SuiteDotGit) TestObjectPackNotFound() {
	fs, err := fixtures.Basic().ByTag(".git").One().DotGit()
	s.Require().NoError(err)
	dir := New(fs)

	pack, err := dir.ObjectPack(plumbing.ZeroHash)
	s.ErrorIs(err, ErrPackfileNotFound)
	s.Nil(pack)

	idx, err := dir.ObjectPackIdx(plumbing.ZeroHash)
	s.ErrorIs(err, ErrPackfileNotFound)
	s.Nil(idx)
}

func (s *SuiteDotGit) TestNewObject() {
	fs := s.EmptyFS()

	dir := New(fs)
	w, err := dir.NewObject()
	s.Require().NoError(err)

	err = w.WriteHeader(plumbing.BlobObject, 14)
	s.Require().NoError(err)
	n, err := w.Write([]byte("this is a test"))
	s.Require().NoError(err)
	s.Equal(14, n)

	s.Equal("a8a940627d132695a9769df883f85992f0ff4a43", w.Hash().String())

	err = w.Close()
	s.Require().NoError(err)

	i, err := fs.Stat("objects/a8/a940627d132695a9769df883f85992f0ff4a43")
	s.Require().NoError(err)
	s.Positive(i.Size())
}

func (s *SuiteDotGit) TestObjects() {
	fs, err := fixtures.ByTag(".git").ByTag("unpacked").One().DotGit()
	s.Require().NoError(err)
	dir := New(fs)

	testObjects(s, fs, dir)
	testObjectsWithPrefix(s, fs, dir)
}

func (s *SuiteDotGit) TestObjectsExclusive() {
	fs, err := fixtures.ByTag(".git").ByTag("unpacked").One().DotGit()
	s.Require().NoError(err)
	dir := NewWithOptions(fs, Options{ExclusiveAccess: true})

	testObjects(s, fs, dir)
	testObjectsWithPrefix(s, fs, dir)
}

func testObjects(s *SuiteDotGit, _ billy.Filesystem, dir *DotGit) {
	hashes, err := dir.Objects()
	s.Require().NoError(err)
	s.Len(hashes, 187)
	s.Equal("0097821d427a3c3385898eb13b50dcbc8702b8a3", hashes[0].String())
	s.Equal("01d5fa556c33743006de7e76e67a2dfcd994ca04", hashes[1].String())
	s.Equal("03db8e1fbe133a480f2867aac478fd866686d69e", hashes[2].String())
}

func testObjectsWithPrefix(s *SuiteDotGit, _ billy.Filesystem, dir *DotGit) {
	prefix, _ := hex.DecodeString("01d5")
	hashes, err := dir.ObjectsWithPrefix(prefix)
	s.Require().NoError(err)
	s.Len(hashes, 1)
	s.Equal("01d5fa556c33743006de7e76e67a2dfcd994ca04", hashes[0].String())

	// Empty prefix should yield all objects.
	// (subset of testObjects)
	hashes, err = dir.ObjectsWithPrefix(nil)
	s.Require().NoError(err)
	s.Len(hashes, 187)
}

func (s *SuiteDotGit) TestObjectsNoFolder() {
	fs := s.EmptyFS()

	dir := New(fs)
	hash, err := dir.Objects()
	s.Require().NoError(err)
	s.Len(hash, 0)
}

func (s *SuiteDotGit) testObjectWithIncomingDir(incomingDirName string) {
	fs, err := fixtures.ByTag(".git").ByTag("unpacked").One().DotGit()
	s.Require().NoError(err)
	dir := New(fs)

	hash := plumbing.NewHash("03db8e1fbe133a480f2867aac478fd866686d69e")
	file, err := dir.Object(hash)
	s.Require().NoError(err)
	s.True(strings.HasSuffix(
		file.Name(), fs.Join("objects", "03", "db8e1fbe133a480f2867aac478fd866686d69e"),
	),
	)
	incomingHash := "9d25e0f9bde9f82882b49fe29117b9411cb157b7" // made up hash
	incomingDirPath := fs.Join("objects", incomingDirName)
	incomingFilePath := fs.Join(incomingDirPath, incomingHash[0:2], incomingHash[2:40])
	fs.MkdirAll(incomingDirPath, os.FileMode(0o755))
	fs.Create(incomingFilePath)

	_, err = dir.Object(plumbing.NewHash(incomingHash))
	s.Require().NoError(err)
}

func (s *SuiteDotGit) TestObject() {
	s.testObjectWithIncomingDir("tmp_objdir-incoming-123456")
}

func (s *SuiteDotGit) TestPreGit235Object() {
	s.testObjectWithIncomingDir("incoming-123456")
}

func (s *SuiteDotGit) TestObjectStat() {
	fs, err := fixtures.ByTag(".git").ByTag("unpacked").One().DotGit()
	s.Require().NoError(err)
	dir := New(fs)

	hash := plumbing.NewHash("03db8e1fbe133a480f2867aac478fd866686d69e")
	_, err = dir.ObjectStat(hash)
	s.Require().NoError(err)
	incomingHash := "9d25e0f9bde9f82882b49fe29117b9411cb157b7" // made up hash
	incomingDirPath := fs.Join("objects", "tmp_objdir-incoming-123456")
	incomingFilePath := fs.Join(incomingDirPath, incomingHash[0:2], incomingHash[2:40])
	fs.MkdirAll(incomingDirPath, os.FileMode(0o755))
	fs.Create(incomingFilePath)

	_, err = dir.ObjectStat(plumbing.NewHash(incomingHash))
	s.Require().NoError(err)
}

func (s *SuiteDotGit) TestObjectDelete() {
	fs, err := fixtures.ByTag(".git").ByTag("unpacked").One().DotGit()
	s.Require().NoError(err)
	dir := New(fs)

	hash := plumbing.NewHash("03db8e1fbe133a480f2867aac478fd866686d69e")
	err = dir.ObjectDelete(hash)
	s.Require().NoError(err)

	incomingHash := "9d25e0f9bde9f82882b49fe29117b9411cb157b7" // made up hash
	incomingDirPath := fs.Join("objects", "tmp_objdir-incoming-123456")
	incomingSubDirPath := fs.Join(incomingDirPath, incomingHash[0:2])
	incomingFilePath := fs.Join(incomingSubDirPath, incomingHash[2:40])

	err = fs.MkdirAll(incomingSubDirPath, os.FileMode(0o755))
	s.Require().NoError(err)

	f, err := fs.Create(incomingFilePath)
	s.Require().NoError(err)

	err = f.Close()
	s.Require().NoError(err)

	err = dir.ObjectDelete(plumbing.NewHash(incomingHash))
	s.Require().NoError(err)
}

func (s *SuiteDotGit) TestObjectNotFound() {
	fs, err := fixtures.ByTag(".git").ByTag("unpacked").One().DotGit()
	s.Require().NoError(err)
	dir := New(fs)

	hash := plumbing.NewHash("not-found-object")
	file, err := dir.Object(hash)
	s.NotNil(err)
	s.Nil(file)
}

func (s *SuiteDotGit) TestSubmodules() {
	fs, err := fixtures.ByTag("submodule").One().DotGit()
	s.Require().NoError(err)
	dir := New(fs)

	m, err := dir.Module("basic")
	s.Require().NoError(err)
	s.True(strings.HasSuffix(m.Root(), m.Join(".git", "modules", "basic")))
}

func (s *SuiteDotGit) TestPackRefs() {
	fs := s.EmptyFS()

	dir := New(fs)

	err := dir.SetRef(plumbing.NewReferenceFromStrings(
		"refs/heads/foo",
		"e8d3ffab552895c19b9fcf7aa264d277cde33881",
	), nil)
	s.Require().NoError(err)
	err = dir.SetRef(plumbing.NewReferenceFromStrings(
		"refs/heads/bar",
		"a8d3ffab552895c19b9fcf7aa264d277cde33881",
	), nil)
	s.Require().NoError(err)

	refs, err := dir.Refs()
	s.Require().NoError(err)
	s.Len(refs, 2)
	looseCount, err := dir.CountLooseRefs()
	s.Require().NoError(err)
	s.Equal(2, looseCount)

	err = dir.PackRefs()
	s.Require().NoError(err)

	// Make sure the refs are still there, but no longer loose.
	refs, err = dir.Refs()
	s.Require().NoError(err)
	s.Len(refs, 2)
	looseCount, err = dir.CountLooseRefs()
	s.Require().NoError(err)
	s.Equal(0, looseCount)

	ref, err := dir.Ref("refs/heads/foo")
	s.Require().NoError(err)
	s.NotNil(ref)
	s.Equal("e8d3ffab552895c19b9fcf7aa264d277cde33881", ref.Hash().String())
	ref, err = dir.Ref("refs/heads/bar")
	s.Require().NoError(err)
	s.NotNil(ref)
	s.Equal("a8d3ffab552895c19b9fcf7aa264d277cde33881", ref.Hash().String())

	// Now update one of them, re-pack, and check again.
	err = dir.SetRef(plumbing.NewReferenceFromStrings(
		"refs/heads/foo",
		"b8d3ffab552895c19b9fcf7aa264d277cde33881",
	), nil)
	s.Require().NoError(err)
	looseCount, err = dir.CountLooseRefs()
	s.Require().NoError(err)
	s.Equal(1, looseCount)
	err = dir.PackRefs()
	s.Require().NoError(err)

	// Make sure the refs are still there, but no longer loose.
	refs, err = dir.Refs()
	s.Require().NoError(err)
	s.Len(refs, 2)
	looseCount, err = dir.CountLooseRefs()
	s.Require().NoError(err)
	s.Equal(0, looseCount)

	ref, err = dir.Ref("refs/heads/foo")
	s.Require().NoError(err)
	s.NotNil(ref)
	s.Equal("b8d3ffab552895c19b9fcf7aa264d277cde33881", ref.Hash().String())
}

// Loose and already packed refs are written merged, in name order, under a
// header claiming only the sorted trait, since no peeled values are written.
func (s *SuiteDotGit) TestPackRefsWritesSortedFile() {
	fs := s.EmptyFS()
	dir := New(fs)
	s.Require().NoError(util.WriteFile(fs, "packed-refs", []byte(
		"# pack-refs with: peeled fully-peeled sorted \n"+
			"e8d3ffab552895c19b9fcf7aa264d277cde33881 refs/heads/a/b\n"+
			"e8d3ffab552895c19b9fcf7aa264d277cde33881 refs/tags/v1\n"+
			"^6ecf0ef2c2dffb796033e5a02219af86ec6584e5\n",
	), 0o644))
	for _, name := range []string{"refs/heads/z", "refs/heads/a0", "refs/heads/a-c", "refs/tags/v1"} {
		s.Require().NoError(dir.SetRef(plumbing.NewReferenceFromStrings(
			name, "a8d3ffab552895c19b9fcf7aa264d277cde33881",
		), nil))
	}

	s.Require().NoError(dir.PackRefs())

	content, err := util.ReadFile(fs, "packed-refs")
	s.Require().NoError(err)
	s.Equal("# pack-refs with: sorted \n"+
		"a8d3ffab552895c19b9fcf7aa264d277cde33881 refs/heads/a-c\n"+
		"e8d3ffab552895c19b9fcf7aa264d277cde33881 refs/heads/a/b\n"+
		"a8d3ffab552895c19b9fcf7aa264d277cde33881 refs/heads/a0\n"+
		"a8d3ffab552895c19b9fcf7aa264d277cde33881 refs/heads/z\n"+
		"a8d3ffab552895c19b9fcf7aa264d277cde33881 refs/tags/v1\n", string(content))

	looseCount, err := dir.CountLooseRefs()
	s.Require().NoError(err)
	s.Zero(looseCount)
}

// With nothing loose to pack, a packed-refs file lacking the sorted trait,
// such as older go-git wrote, is still rewritten sorted, while one git marked
// sorted is left alone, keeping its peeled lines.
func (s *SuiteDotGit) TestPackRefsSortsFileWithoutLooseRefs() {
	for _, tc := range []struct {
		name, before, after string
	}{{
		name: "unsorted",
		before: "e8d3ffab552895c19b9fcf7aa264d277cde33881 refs/tags/v1\n" +
			"a8d3ffab552895c19b9fcf7aa264d277cde33881 refs/heads/main\n",
		after: "# pack-refs with: sorted \n" +
			"a8d3ffab552895c19b9fcf7aa264d277cde33881 refs/heads/main\n" +
			"e8d3ffab552895c19b9fcf7aa264d277cde33881 refs/tags/v1\n",
	}, {
		name: "sorted",
		before: "# pack-refs with: peeled fully-peeled sorted \n" +
			"a8d3ffab552895c19b9fcf7aa264d277cde33881 refs/heads/main\n" +
			"e8d3ffab552895c19b9fcf7aa264d277cde33881 refs/tags/v1\n" +
			"^6ecf0ef2c2dffb796033e5a02219af86ec6584e5\n",
	}} {
		s.Run(tc.name, func() {
			fs := s.EmptyFS()
			s.Require().NoError(util.WriteFile(fs, packedRefsPath, []byte(tc.before), 0o644))

			s.Require().NoError(New(fs).PackRefs())

			content, err := util.ReadFile(fs, packedRefsPath)
			s.Require().NoError(err)
			want := tc.after
			if want == "" {
				want = tc.before
			}
			s.Equal(want, string(content))
		})
	}
}

// Existing packed records are kept verbatim: a peeled line stays with its
// tag, and an ID PackRefs cannot parse is not rewritten as the zero ID, with
// or without loose references to pack.
func (s *SuiteDotGit) TestPackRefsKeepsPackedRecordsVerbatim() {
	const (
		tag   = "e8d3ffab552895c19b9fcf7aa264d277cde33881 refs/tags/v1\n^6ecf0ef2c2dffb796033e5a02219af86ec6584e5\n"
		bad   = "not-a-hex-id refs/heads/bad\n"
		other = "a8d3ffab552895c19b9fcf7aa264d277cde33881 refs/heads/other\n"
		loose = "b8d3ffab552895c19b9fcf7aa264d277cde33881"
	)
	for _, withLoose := range []bool{false, true} {
		s.Run(fmt.Sprintf("loose=%v", withLoose), func() {
			fs := s.EmptyFS()
			dir := New(fs)
			s.Require().NoError(util.WriteFile(fs, packedRefsPath, []byte(tag+bad+other), 0o644))
			want := "# pack-refs with: sorted \n" + bad + other + tag
			if withLoose {
				s.Require().NoError(util.WriteFile(fs, "refs/heads/main", []byte(loose+"\n"), 0o644))
				want = "# pack-refs with: sorted \n" + bad + loose + " refs/heads/main\n" + other + tag
			}

			s.Require().NoError(dir.PackRefs())

			content, err := util.ReadFile(fs, packedRefsPath)
			s.Require().NoError(err)
			s.Equal(want, string(content))
		})
	}
}

// git accepts a peeled line only directly after a reference line, and only
// one, rejecting the file otherwise ("unexpected line in .git/packed-refs").
// So does PackRefs, which also keeps a run of peeled lines from growing a
// record without bound.
func (s *SuiteDotGit) TestPackRefsRejectsMisplacedPeeledLines() {
	const (
		ref  = "e8d3ffab552895c19b9fcf7aa264d277cde33881 refs/tags/v1\n"
		peel = "^6ecf0ef2c2dffb796033e5a02219af86ec6584e5\n"
	)
	for name, content := range map[string]string{
		"before any ref": peel + ref,
		"twice":          ref + peel + peel,
	} {
		s.Run(name, func() {
			fs := s.EmptyFS()
			s.Require().NoError(util.WriteFile(fs, packedRefsPath, []byte(content), 0o644))

			s.ErrorIs(New(fs).PackRefs(), ErrPackedRefsBadFormat)
		})
	}
}

func (s *SuiteDotGit) TestPackRefsPreservesUnpackableLooseRefs() {
	fs := s.EmptyFS()
	dir := New(fs)
	oldHash := "a8d3ffab552895c19b9fcf7aa264d277cde33881"
	newHash := "b8d3ffab552895c19b9fcf7aa264d277cde33881"
	unpackable := map[string]string{
		"refs/heads/alias":         "ref: refs/heads/main\n",
		"refs/heads/bad\ninjected": newHash + "\n",
		"refs/heads/main.lock":     newHash + "\n",
		"refs/heads/bad~name":      newHash + "\n",
		"refs/heads/zero":          plumbing.ZeroHash.String() + "\n",
		"refs/heads/gibberish":     "not an object id\n",
	}
	for name, content := range unpackable {
		s.Require().NoError(util.WriteFile(fs, name, []byte(content), 0o644))
	}
	packable := []string{"refs/heads/main", "refs/heads/@", "refs/heads/-foo", "refs/heads/\u200c./main"}
	for _, name := range packable {
		s.Require().NoError(util.WriteFile(fs, name, []byte(newHash+"\n"), 0o644))
	}
	packed := oldHash + " refs/heads/alias\n" + oldHash + " refs/heads/main.lock\n" + oldHash + " refs/heads/main\n" +
		oldHash + " refs/heads/zero\n" + oldHash + " refs/heads/gibberish\n"
	s.Require().NoError(util.WriteFile(fs, packedRefsPath, []byte(packed), 0o644))
	before, err := dir.Refs()
	s.Require().NoError(err)
	s.Require().NoError(dir.PackRefs())
	after, err := dir.Refs()
	s.Require().NoError(err)
	s.Require().ElementsMatch(before, after)
	for name, content := range unpackable {
		data, err := util.ReadFile(fs, name)
		s.Require().NoError(err, "loose ref %q must survive", name)
		s.Require().Equal(content, string(data))
	}
	for _, name := range packable {
		_, err := fs.Stat(name)
		s.Require().ErrorIs(err, os.ErrNotExist)
	}
	data, err := util.ReadFile(fs, packedRefsPath)
	s.Require().NoError(err)
	s.Require().Contains(string(data), oldHash+" refs/heads/alias\n")
	s.Require().Contains(string(data), oldHash+" refs/heads/main.lock\n")
	s.Require().Contains(string(data), newHash+" refs/heads/main\n")
	s.Require().Contains(string(data), oldHash+" refs/heads/zero\n")
	s.Require().Contains(string(data), oldHash+" refs/heads/gibberish\n")
	s.Require().NotContains(string(data), "ref:")
	s.Require().NotContains(string(data), "injected")
	s.Require().NotContains(string(data), "bad~name")
	s.Require().NoError(dir.PackRefs())
	rerun, err := util.ReadFile(fs, packedRefsPath)
	s.Require().NoError(err)
	s.Require().Equal(data, rerun)
	looseCount, err := dir.CountLooseRefs()
	s.Require().NoError(err)
	s.Require().Equal(len(unpackable), looseCount)
}

func TestAlternatesDefault(t *testing.T) {
	t.Parallel()
	// Create a new dotgit object.
	dotFS := osfs.New(t.TempDir())

	testAlternates(t, dotFS, dotFS)
}

func TestAlternatesWithFS(t *testing.T) {
	t.Parallel()
	// Create a new dotgit object with a specific FS for alternates.
	altFS := osfs.New(t.TempDir())
	dotFS, _ := altFS.Chroot("repo2")

	testAlternates(t, dotFS, altFS)
}

func TestAlternatesWithBoundOS(t *testing.T) {
	t.Parallel()
	// Create a new dotgit object with a specific FS for alternates.
	altFS := osfs.New(t.TempDir(), osfs.WithBoundOS())
	dotFS, _ := altFS.Chroot("repo2")

	testAlternates(t, dotFS, altFS)
}

func testAlternates(t *testing.T, dotFS, altFS billy.Filesystem) {
	tests := []struct {
		name      string
		in        []string
		inWindows []string
		setup     func()
		wantErr   bool
		wantRoots []string
	}{
		{
			name: "no alternates",
		},
		{
			name:      "abs path",
			in:        []string{filepath.Join(altFS.Root(), "./repo1/.git/objects")},
			inWindows: []string{filepath.Join(altFS.Root(), ".\\repo1\\.git\\objects")},
			setup: func() {
				err := altFS.MkdirAll(filepath.Join("repo1", ".git", "objects"), 0o700)
				assert.NoError(t, err)
			},
			wantRoots: []string{filepath.Join("repo1", ".git")},
		},
		{
			name:      "rel path",
			in:        []string{"../../../repo3//.git/objects"},
			inWindows: []string{"..\\..\\..\\repo3\\.git\\objects"},
			setup: func() {
				err := altFS.MkdirAll(filepath.Join("repo3", ".git", "objects"), 0o700)
				assert.NoError(t, err)
			},
			wantRoots: []string{filepath.Join("repo3", ".git")},
		},
		{
			name:      "invalid abs path",
			in:        []string{"/alt/target2"},
			inWindows: []string{"\\alt\\target2"},
			wantErr:   true,
		},
		{
			name:      "invalid rel path",
			in:        []string{"../../../alt/target3"},
			inWindows: []string{"..\\..\\..\\alt\\target3"},
			wantErr:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := NewWithOptions(dotFS, Options{AlternatesFS: altFS})
			err := dir.Initialize()
			assert.NoError(t, err)

			content := strings.Join(tc.in, "\n")
			if runtime.GOOS == "windows" {
				content = strings.Join(tc.inWindows, "\r\n")
			}

			// Create alternates file.
			altpath := dotFS.Join("objects", "info", "alternates")
			f, err := dotFS.Create(altpath)
			assert.NoError(t, err)
			f.Write([]byte(content))
			f.Close()

			if tc.setup != nil {
				tc.setup()
			}

			dotgits, err := dir.Alternates()
			if tc.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}

			for i, d := range dotgits {
				assert.Regexp(t, "^"+regexp.QuoteMeta(altFS.Root()), d.fs.Root())
				assert.Regexp(t, regexp.QuoteMeta(tc.wantRoots[i])+"$", d.fs.Root())
			}
		})
	}
}

func TestAlternatesDupes(t *testing.T) {
	t.Parallel()
	dotFS := osfs.New(t.TempDir())
	dir := New(dotFS)
	err := dir.Initialize()
	assert.NoError(t, err)

	path := filepath.Join(dotFS.Root(), "target3")
	dupes := []string{path, path, path, path, path}

	content := strings.Join(dupes, "\n")
	if runtime.GOOS == "windows" {
		content = strings.Join(dupes, "\r\n")
	}

	err = dotFS.MkdirAll("target3", 0o700)
	assert.NoError(t, err)

	// Create alternates file.
	altpath := dotFS.Join("objects", "info", "alternates")
	f, err := dotFS.Create(altpath)
	assert.NoError(t, err)
	f.Write([]byte(content))
	f.Close()

	dotgits, err := dir.Alternates()
	assert.NoError(t, err)
	assert.Len(t, dotgits, 1)
}

func TestAlternatesAbsolutePathOutsideAlternatesFSRoot(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	altRoot := filepath.Join(base, "alt-root")
	outsideObjects := filepath.Join(base, "outside", ".git", "objects")

	require.NoError(t, os.MkdirAll(altRoot, 0o700))
	require.NoError(t, os.MkdirAll(outsideObjects, 0o700))

	altFS := osfs.New(altRoot)
	dotFS, err := altFS.Chroot("repo")
	require.NoError(t, err)

	dir := NewWithOptions(dotFS, Options{AlternatesFS: altFS})
	require.NoError(t, dir.Initialize())

	require.NoError(t, altFS.MkdirAll(filepath.Join("outside", ".git", "objects"), 0o700))

	altpath := dotFS.Join("objects", "info", "alternates")
	f, err := dotFS.Create(altpath)
	require.NoError(t, err)
	_, err = f.Write([]byte(outsideObjects + "\n"))
	require.NoError(t, err)
	require.NoError(t, f.Close())

	dotgits, err := dir.Alternates()
	require.Error(t, err)
	assert.Nil(t, dotgits)
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestAlternatesDefaultAbsolutePathOutsideDotGitRoot(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	dotRoot := filepath.Join(base, "repo", ".git")
	alternateRoot := filepath.Join(base, "alternate", ".git")
	alternateObjects := filepath.Join(alternateRoot, "objects")

	require.NoError(t, os.MkdirAll(dotRoot, 0o700))
	require.NoError(t, os.MkdirAll(alternateObjects, 0o700))

	dotFS := osfs.New(dotRoot)
	dir := NewWithOptions(dotFS, Options{AlternatesFS: osfs.New(alternateRoot)})
	require.NoError(t, dir.Initialize())

	altpath := dotFS.Join("objects", "info", "alternates")
	f, err := dotFS.Create(altpath)
	require.NoError(t, err)
	_, err = f.Write([]byte(alternateObjects + "\n"))
	require.NoError(t, err)
	require.NoError(t, f.Close())

	dotgits, err := dir.Alternates()
	require.NoError(t, err)
	require.Len(t, dotgits, 1)
	assert.Equal(t, alternateRoot, dotgits[0].fs.Root())
}

type norwfs struct {
	billy.Filesystem
}

func (f *norwfs) Capabilities() billy.Capability {
	return billy.Capabilities(f.Filesystem) &^ billy.ReadAndWriteCapability
}

func (s *SuiteDotGit) TestIncBytes() {
	tests := []struct {
		in       []byte
		out      []byte
		overflow bool
	}{
		{[]byte{0}, []byte{1}, false},
		{[]byte{0xff}, []byte{0}, true},
		{[]byte{7, 0xff}, []byte{8, 0}, false},
		{[]byte{0xff, 0xff}, []byte{0, 0}, true},
	}
	for _, test := range tests {
		out, overflow := incBytes(test.in)
		s.Equal(test.out, out)
		s.Equal(test.overflow, overflow)
	}
}

// this filesystem wrapper returns os.ErrNotExist if the file matches
// the provided paths list
type notExistsFS struct {
	billy.Filesystem

	paths []string
}

func (f *notExistsFS) matches(path string) bool {
	p := filepath.ToSlash(path)
	return slices.Contains(f.paths, p)
}

func (f *notExistsFS) Open(filename string) (billy.File, error) {
	if f.matches(filename) {
		return nil, os.ErrNotExist
	}

	return f.Filesystem.Open(filename)
}

func (f *notExistsFS) ReadDir(path string) ([]fs.DirEntry, error) {
	if f.matches(path) {
		return nil, os.ErrNotExist
	}

	return f.Filesystem.ReadDir(path)
}

func (s *SuiteDotGit) TestDeletedRefs() {
	fs := s.EmptyFS()

	dir := New(&notExistsFS{
		Filesystem: fs,
		paths: []string{
			"refs/heads/bar",
			"refs/heads/baz",
		},
	})

	err := dir.SetRef(plumbing.NewReferenceFromStrings(
		"refs/heads/foo",
		"e8d3ffab552895c19b9fcf7aa264d277cde33881",
	), nil)
	s.Require().NoError(err)
	err = dir.SetRef(plumbing.NewReferenceFromStrings(
		"refs/heads/bar",
		"a8d3ffab552895c19b9fcf7aa264d277cde33881",
	), nil)
	s.Require().NoError(err)
	err = dir.SetRef(plumbing.NewReferenceFromStrings(
		"refs/heads/baz/baz",
		"a8d3ffab552895c19b9fcf7aa264d277cde33881",
	), nil)
	s.Require().NoError(err)

	refs, err := dir.Refs()
	s.Require().NoError(err)
	s.Len(refs, 1)
	s.Equal(plumbing.ReferenceName("refs/heads/foo"), refs[0].Name())
}

// Checks that setting a reference that has been packed and checking its old value is successful
func (s *SuiteDotGit) TestSetPackedRef() {
	fs := s.EmptyFS()

	dir := New(fs)

	err := dir.SetRef(plumbing.NewReferenceFromStrings(
		"refs/heads/foo",
		"e8d3ffab552895c19b9fcf7aa264d277cde33881",
	), nil)
	s.Require().NoError(err)

	refs, err := dir.Refs()
	s.Require().NoError(err)
	s.Len(refs, 1)
	looseCount, err := dir.CountLooseRefs()
	s.Require().NoError(err)
	s.Equal(1, looseCount)

	err = dir.PackRefs()
	s.Require().NoError(err)

	// Make sure the refs are still there, but no longer loose.
	refs, err = dir.Refs()
	s.Require().NoError(err)
	s.Len(refs, 1)
	looseCount, err = dir.CountLooseRefs()
	s.Require().NoError(err)
	s.Equal(0, looseCount)

	ref, err := dir.Ref("refs/heads/foo")
	s.Require().NoError(err)
	s.NotNil(ref)
	s.Equal("e8d3ffab552895c19b9fcf7aa264d277cde33881", ref.Hash().String())

	// Attempt to update the reference using an invalid old reference value
	err = dir.SetRef(plumbing.NewReferenceFromStrings(
		"refs/heads/foo",
		"b8d3ffab552895c19b9fcf7aa264d277cde33881",
	), plumbing.NewReferenceFromStrings(
		"refs/heads/foo",
		"e8d3ffab552895c19b9fcf7aa264d277cde33882",
	))
	s.ErrorIs(err, storage.ErrReferenceHasChanged)

	// Now update the reference and it should pass
	err = dir.SetRef(plumbing.NewReferenceFromStrings(
		"refs/heads/foo",
		"b8d3ffab552895c19b9fcf7aa264d277cde33881",
	), plumbing.NewReferenceFromStrings(
		"refs/heads/foo",
		"e8d3ffab552895c19b9fcf7aa264d277cde33881",
	))
	s.Require().NoError(err)
	looseCount, err = dir.CountLooseRefs()
	s.Require().NoError(err)
	s.Equal(1, looseCount)
}

func TestIssue55(t *testing.T) {
	t.Parallel()

	writeObject := func(fs billy.Filesystem) {
		t.Helper()

		dir := New(fs)
		err := dir.Initialize()
		require.NoError(t, err)

		w, err := dir.NewObject()
		require.NoError(t, err)

		err = w.WriteHeader(plumbing.BlobObject, 14)
		require.NoError(t, err)
		n, err := w.Write([]byte("this is a test"))
		require.NoError(t, err)
		assert.Equal(t, 14, n)

		assert.Equal(t, "a8a940627d132695a9769df883f85992f0ff4a43", w.Hash().String())

		err = w.Close()
		require.NoError(t, err)
	}

	for _, tc := range []struct {
		name string
		fs   billy.Filesystem
	}{
		{"BoundOS", osfs.New(t.TempDir(), osfs.WithBoundOS())},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join("objects", "a8", "a940627d132695a9769df883f85992f0ff4a43")

			writeObject(tc.fs)
			i, err := tc.fs.Stat(path)
			require.NoError(t, err)
			size := i.Size()
			assert.Positive(t, size)

			ro, err := isReadOnly(tc.fs, path)
			require.NoError(t, err)
			assert.True(t, ro, "file %q is not read-only", path)

			// Recreate the same object.
			writeObject(tc.fs)
			i, err = tc.fs.Stat(path)
			require.NoError(t, err)
			assert.Equal(t, size, i.Size())

			ro, err = isReadOnly(tc.fs, path)
			require.NoError(t, err)
			assert.True(t, ro, "file %q is not read-only", path)
		})
	}
}

// TestDotGit_HasIncomingObjects_NoRace exercises the lazy
// initialisation in hasIncomingObjects under concurrent callers.
// Before the sync.Once fix, two goroutines racing through Object()
// would write the cache fields without synchronisation; the race
// detector flagged this reliably under -race -count=10.
func TestDotGit_HasIncomingObjects_NoRace(t *testing.T) {
	t.Parallel()
	fs := osfs.New(t.TempDir())
	require.NoError(t, fs.MkdirAll("objects", 0o755))
	d := New(fs)

	hash := plumbing.NewHash("0000000000000000000000000000000000000000")
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			_, _ = d.Object(hash)
		})
	}
	wg.Wait()
}

// fakePackHandleSource returns a Source whose Open and Size always
// fail. walkPackHandles never calls these (it only invokes fn on
// each cached *PackHandle), so the fakes satisfy New without
// requiring on-disk pack files.
func fakePackHandleSource() packhandle.Source {
	return packhandle.Source{
		Open: func() (packhandle.ReadAtCloser, error) {
			return nil, errors.New("fake source: not used")
		},
		Size: func() (int64, error) {
			return 0, errors.New("fake source: not used")
		},
	}
}

// newFakePackHandle returns a new *packhandle.PackHandle whose
// sources all fail when opened. Suitable for tests that only
// exercise catalog-walk behaviour.
func newFakePackHandle(t *testing.T, i int) *packhandle.PackHandle {
	t.Helper()
	var h plumbing.Hash
	h.ResetBySize(20) // SHA-1 size
	_, _ = h.Write(bytes.Repeat([]byte{byte(i + 1)}, 20))
	src := fakePackHandleSource()
	ph, err := packhandle.New(packhandle.Sources{Pack: src, Idx: src, Rev: src}, h)
	require.NoError(t, err)
	return ph
}

// seedPackHandles installs n fake PackHandles into d.packHandles
// under the catalog lock, returning the hashes used as keys.
func seedPackHandles(t *testing.T, d *DotGit, n int) []plumbing.Hash {
	t.Helper()
	d.packHandlesMu.Lock()
	defer d.packHandlesMu.Unlock()
	if d.packHandles == nil {
		d.packHandles = make(map[plumbing.Hash]*packhandle.PackHandle)
	}
	hashes := make([]plumbing.Hash, n)
	for i := range n {
		var h plumbing.Hash
		h.ResetBySize(20) // SHA-1 size
		_, _ = h.Write(bytes.Repeat([]byte{byte(i + 1)}, 20))
		hashes[i] = h
		d.packHandles[h] = newFakePackHandle(t, i)
	}
	return hashes
}

// TestWalkPackHandles_SnapshotsCatalog verifies that walkPackHandles
// iterates a snapshot taken under the lock, so a concurrent mutation
// of the catalog (e.g. eviction) does not panic or skip entries the
// snapshot already captured.
func TestWalkPackHandles_SnapshotsCatalog(t *testing.T) {
	t.Parallel()
	fs, err := fixtures.Basic().One().DotGit()
	require.NoError(t, err)
	d := New(fs)
	t.Cleanup(func() { _ = d.Close() })

	const seedN = 3
	hashes := seedPackHandles(t, d, seedN)

	d.packHandlesMu.Lock()
	expectedCount := len(d.packHandles)
	d.packHandlesMu.Unlock()
	require.GreaterOrEqual(t, expectedCount, seedN,
		"catalog must hold at least the seeded entries")

	var seen atomic.Int32
	var evictDone atomic.Bool
	victim := hashes[0]
	err = d.walkPackHandles(func(_ *packhandle.PackHandle) error {
		seen.Add(1)
		if evictDone.CompareAndSwap(false, true) {
			d.packHandlesMu.Lock()
			delete(d.packHandles, victim)
			d.packHandlesMu.Unlock()
		}
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, int32(expectedCount), seen.Load(),
		"walk should visit every snapshot entry, even after mid-walk catalog mutation")
}

// TestDotGitCloseIdleDescriptors groups the DotGit-layer cases for
// the catalog walk that releases FDs without evicting the
// PackHandle entries.
func TestDotGitCloseIdleDescriptors(t *testing.T) {
	t.Parallel()

	t.Run("WalksCatalog", func(t *testing.T) {
		t.Parallel()
		fs, err := fixtures.Basic().One().DotGit()
		require.NoError(t, err)
		d := New(fs)
		t.Cleanup(func() { _ = d.Close() })

		packs, err := d.ObjectPacks()
		require.NoError(t, err)
		require.NotEmpty(t, packs)

		// Populate catalog and capture each PackHandle pointer.
		before := make(map[plumbing.Hash]*packhandle.PackHandle, len(packs))
		for _, h := range packs {
			ph, err := d.packHandle(h)
			require.NoError(t, err)
			before[h] = ph
			// Touch the pack so an FD is actually opened.
			pr, err := ph.OpenPackReader()
			require.NoError(t, err)
			require.NoError(t, pr.Close())
		}

		require.NoError(t, d.CloseIdleDescriptors())

		// Catalog map is intact and PackHandle pointers are the same.
		for _, h := range packs {
			ph, err := d.packHandle(h)
			require.NoError(t, err)
			assert.Same(t, before[h], ph,
				"PackHandle pointer should survive CloseIdleDescriptors")
		}
	})

	t.Run("EmptyCatalog", func(t *testing.T) {
		t.Parallel()
		fs, err := fixtures.Basic().One().DotGit()
		require.NoError(t, err)
		d := New(fs)
		t.Cleanup(func() { _ = d.Close() })
		// No packHandle() calls; catalog stays nil.
		require.NoError(t, d.CloseIdleDescriptors())
	})

	t.Run("AfterClose_NoOp", func(t *testing.T) {
		t.Parallel()
		fs, err := fixtures.Basic().One().DotGit()
		require.NoError(t, err)
		d := New(fs)
		require.NoError(t, d.Close())
		require.NoError(t, d.CloseIdleDescriptors())
	})
}

// TestWalkPackHandles_JoinsErrors verifies that fn errors are
// joined and returned, but do not stop the walk.
func TestWalkPackHandles_JoinsErrors(t *testing.T) {
	t.Parallel()
	fs, err := fixtures.Basic().One().DotGit()
	require.NoError(t, err)
	d := New(fs)
	t.Cleanup(func() { _ = d.Close() })

	const seedN = 3
	_ = seedPackHandles(t, d, seedN)

	d.packHandlesMu.Lock()
	totalEntries := len(d.packHandles)
	d.packHandlesMu.Unlock()
	require.GreaterOrEqual(t, totalEntries, seedN)

	sentinel := errors.New("walk-fn-error")
	var visits atomic.Int32
	err = d.walkPackHandles(func(_ *packhandle.PackHandle) error {
		visits.Add(1)
		return sentinel
	})
	require.Error(t, err)
	// Every visited entry returns sentinel; errors.Is unwraps the
	// joined chain and finds it.
	assert.ErrorIs(t, err, sentinel)
	// Crucially: the walk did not stop on the first error.
	assert.Equal(t, int32(totalEntries), visits.Load(),
		"walk should not stop on first error")
}

// Periods-only components are rejected for reads as well as writes.
// Reads do not apply ReferenceName.Validate, so this also exercises
// the storage path checks independently of Git's refname format rules.
func (s *SuiteDotGit) TestReferenceNameRejectsDotsOnlyComponent() {
	d := New(s.EmptyFS())
	s.Require().NoError(d.Initialize())

	bad := []plumbing.ReferenceName{
		"refs/heads/...",
		"refs/heads/....",
		"refs/heads/.../config",
		"refs/heads/x/.../y",
	}
	for _, n := range bad {
		s.Require().True(n.IsSafe(), "IsSafe must not be what rejects %q", n)

		ref := plumbing.NewHashReference(n, plumbing.NewHash("e8d3ffab552895c19b9fcf7aa264d277cde33881"))
		s.ErrorIs(d.SetRef(ref, nil), ErrReferenceNameEscape, "SetRef %q", n)

		_, err := d.Ref(n)
		s.ErrorIs(err, ErrReferenceNameEscape, "Ref %q", n)
	}

	_, err := d.fs.Stat(configPath)
	s.Error(err, "traversal must not create .git/config")
}

// TestModuleRejectsRootShapedNames pins the names whose own shape
// resolves to the modules root rather than to a module below it.
// FieldsFunc yields no components for them, so the per-component
// policy never sees them, and the joined path cleans back to
// modules/ — a chroot over every submodule's storage at once.
func (s *SuiteDotGit) TestModuleRejectsRootShapedNames() {
	d := New(s.EmptyFS())
	for _, n := range []string{
		"",
		"/",
		"//",
		`\`,
		`\\`,
		`/\`,
		"/foo",
		`\foo`,
	} {
		_, err := d.Module(n)
		s.ErrorIs(err, ErrModuleNameEscape, "name %q", n)
	}
}

func (s *SuiteDotGit) TestModuleNestingBoundsTheErrorOfACommonDirThroughSymlink() {
	if runtime.GOOS == "windows" {
		s.T().Skip("symlink creation is privileged on windows")
	}

	outside := s.T().TempDir()
	fs := osfs.New(s.T().TempDir())
	s.Require().NoError(util.WriteFile(fs, "modules/lib/HEAD", []byte("ref: refs/heads/master\n"), 0o644))
	s.Require().NoError(util.WriteFile(fs, "modules/lib/commondir", []byte("link/"+strings.Repeat("x", 3000)+"\n"), 0o644))
	s.Require().NoError(fs.Symlink(outside, "modules/lib/link"))

	_, err := New(fs).Module("lib/refs/heads")
	s.Require().Error(err)
	s.Less(len(err.Error()), 4*maxCommonDirInError)
}

// An error from deciding whether a prefix is a Git directory names the
// prefix that was being checked, as the error of an unexaminable prefix
// does.
func (s *SuiteDotGit) TestModuleNestingGitDirErrorNamesPrefix() {
	fs := memfs.New()
	s.initModule(New(fs), "lib")
	s.Require().NoError(util.WriteFile(fs, "modules/lib/commondir", nil, 0o644))

	_, err := New(fs).Module("lib/sub")
	s.Require().Error(err)
	s.NotErrorIs(err, ErrModuleGitDirNested)
	s.Contains(err.Error(), `check "modules/lib": `)
}
