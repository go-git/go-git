package git

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-billy/v6"
	"github.com/go-git/go-billy/v6/memfs"
	"github.com/go-git/go-billy/v6/osfs"
	"github.com/go-git/go-billy/v6/util"
	fixtures "github.com/go-git/go-git-fixtures/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v6/internal/test/gitenv"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/cache"
	formatcfg "github.com/go-git/go-git/v6/plumbing/format/config"
	"github.com/go-git/go-git/v6/plumbing/format/index"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/storage/filesystem"
	"github.com/go-git/go-git/v6/storage/memory"
)

// For additional context: #1159.
func TestIndexEntrySizeUpdatedForNonRegularFiles(t *testing.T) {
	t.Parallel()
	w := osfs.New(t.TempDir(), osfs.WithBoundOS())
	dot, err := w.Chroot(GitDirName)
	require.NoError(t, err)

	s := filesystem.NewStorage(dot, cache.NewObjectLRUDefault())
	r, err := Init(s, WithWorkTree(w))
	require.NoError(t, err)
	require.NotNil(t, r)
	defer func() { _ = r.Close() }()

	wt, err := r.Worktree()
	require.NoError(t, err)
	require.NotNil(t, wt)

	file := "LICENSE"
	f, err := w.OpenFile(file, os.O_CREATE|os.O_WRONLY, 0o666)
	require.NoError(t, err)
	require.NotNil(t, f)

	content := []byte(strings.Repeat("a\n", 1000))
	_, err = f.Write(content)
	require.NoError(t, err)
	err = f.Close()
	require.NoError(t, err)

	_, err = wt.Add(file)
	require.NoError(t, err)

	_, err = wt.Commit("add file", &CommitOptions{})
	require.NoError(t, err)

	st, err := wt.StatusWithOptions(StatusOptions{Strategy: Preload})
	require.NoError(t, err)
	assert.Equal(t,
		&FileStatus{Worktree: Unmodified, Staging: Unmodified},
		st.File(file))

	// Make the file not regular. The same would apply to a transition
	// from regular file to symlink.
	err = os.Chmod(filepath.Join(w.Root(), file), 0o777)
	require.NoError(t, err)

	f, err = w.OpenFile(file, os.O_APPEND|os.O_RDWR, 0o777)
	require.NoError(t, err)
	require.NotNil(t, f)

	_, err = f.Write([]byte("\n\n"))
	require.NoError(t, err)
	err = f.Close()
	require.NoError(t, err)

	_, err = wt.Add(file)
	assert.NoError(t, err)

	// go-git's Status diverges from "git status", so this check does not
	// fail, even when the issue is present. As at this point "git status"
	// reports the unstaged file was modified while "git diff" would return
	// empty, as the files are the same but the index has the incorrect file
	// size.
	st, err = wt.StatusWithOptions(StatusOptions{Strategy: Preload})
	assert.NoError(t, err)
	assert.Equal(t,
		&FileStatus{Worktree: Unmodified, Staging: Modified},
		st.File(file))

	idx, err := wt.r.Storer.Index()
	assert.NoError(t, err)
	require.NotNil(t, idx)
	require.Len(t, idx.Entries, 1)

	// Check whether the index was updated with the two new line breaks.
	assert.Equal(t, uint32(len(content)+2), idx.Entries[0].Size)
}

// TestStatusReportsModifiedTrackedFileInIgnoredDirectory verifies that a
// file which is in the index but also matches a .gitignore rule (e.g. it
// was committed before the ignore rule was added) is still reported as
// Modified by Status(). The fast-path that skips ignored directories
// during the walk must descend into directories that contain tracked
// entries.
func TestStatusReportsModifiedTrackedFileInIgnoredDirectory(t *testing.T) {
	t.Parallel()

	repoDir := filepath.Join(t.TempDir(), "repo")
	repo, err := PlainInit(repoDir, false)
	require.NoError(t, err)
	defer func() { _ = repo.Close() }()

	wt, err := repo.Worktree()
	require.NoError(t, err)

	write := func(name string, data []byte) {
		require.NoError(t, wt.Filesystem().MkdirAll(filepath.Dir(name), 0o755))
		require.NoError(t, util.WriteFile(wt.Filesystem(), name, data, 0o644))
	}

	write("src/main.go", []byte("package main\n"))
	write("vendor/keep.go", []byte("original\n"))
	write(".gitignore", []byte("vendor/\n"))

	for _, p := range []string{"src/main.go", "vendor/keep.go", ".gitignore"} {
		_, err := wt.Add(p)
		require.NoError(t, err)
	}

	sig := &object.Signature{Name: "test", Email: "test@test.com"}
	_, err = wt.Commit("initial", &CommitOptions{Author: sig, Committer: sig})
	require.NoError(t, err)

	// Drop an untracked, ignored file alongside the tracked one. It must
	// not appear in Status output.
	write("vendor/extra.go", []byte("untracked\n"))

	// Modify the tracked-but-ignored file. It MUST appear as Modified.
	write("vendor/keep.go", []byte("changed\n"))

	st, err := wt.Status()
	require.NoError(t, err)

	// Status.File auto-inserts a default entry for any path queried, so
	// inspect the underlying map directly to assert presence/absence.
	keep, ok := st["vendor/keep.go"]
	require.True(t, ok, "tracked file inside an ignored directory must surface in Status")
	assert.Equal(t, Modified, keep.Worktree, "tracked-but-ignored file must be reported as Modified")

	_, ok = st["vendor/extra.go"]
	assert.False(t, ok, "untracked file inside an ignored directory must not surface in Status")
}

func BenchmarkWorktreeStatus(b *testing.B) {
	b.StopTimer()

	f := fixtures.Basic().One()
	dotgit, err := f.DotGit()
	if err != nil {
		b.Fatal(err)
	}
	st := filesystem.NewStorage(dotgit, cache.NewObjectLRUDefault())

	r, err := Open(st, memfs.New())
	require.NoError(b, err)
	defer func() { _ = r.Close() }()

	wt, err := r.Worktree()
	require.NoError(b, err)

	err = wt.Reset(&ResetOptions{Mode: HardReset})
	require.NoError(b, err)

	b.StartTimer()

	for b.Loop() {
		wt.Status()
	}
}

// TestAddSubdirectoryForwardSlash verifies that Add("dir/foo") stores the
// index entry with a forward-slash path. On Windows filepath.Clean converts
// "dir/foo" to "dir\foo"; without filepath.ToSlash the cleaned path would be
// stored in the index rather than the git-canonical forward-slash form.
func TestAddSubdirectoryForwardSlash(t *testing.T) {
	t.Parallel()

	repoDir := filepath.Join(t.TempDir(), "repo")
	repo, err := PlainInit(repoDir, false)
	require.NoError(t, err)
	defer func() { _ = repo.Close() }()

	wt, err := repo.Worktree()
	require.NoError(t, err)

	require.NoError(t, wt.Filesystem().MkdirAll("dir", 0o755))
	require.NoError(t, util.WriteFile(wt.Filesystem(), "dir/foo", []byte("content"), 0o644))

	_, err = wt.Add("dir/foo")
	require.NoError(t, err)

	idx, err := repo.Storer.Index()
	require.NoError(t, err)
	e, err := idx.Entry("dir/foo")
	require.NoError(t, err)
	assert.Equal(t, "dir/foo", e.Name)
}

// TestStatusMatchesReferenceGitForIgnoreLayouts compares the untracked set
// Status reports against `git ls-files --others --exclude-standard` over
// layouts that place ignore rules and negations at different depths. Ignore
// evaluation happens during the walk, so the check belongs at this level and
// not only against the gitignore package.
//
// Skipped under -short or without a git binary. Cases using a negation are
// skipped against Git 2.11.0, which CI builds and which does not honour
// re-include patterns in several positions.
func TestStatusMatchesReferenceGitForIgnoreLayouts(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("oracle disabled: -short")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("oracle disabled: git not found: %v", err)
	}

	for _, tc := range []struct {
		name  string
		files map[string]string
	}{{
		name: "repeated slash patterns do not hide files",
		files: map[string]string{
			".gitignore": "a//b\nc//\n",
			"a/b":        "x\n",
			"c/x":        "x\n",
		},
	}, {
		name: "negation below an excluded directory, re-excluded by a nested rule",
		files: map[string]string{
			".gitignore":               "outer/ignored/\n!outer/ignored/keep.txt\n",
			"outer/ignored/.gitignore": "keep.txt\n",
			"outer/ignored/keep.txt":   "x\n",
		},
	}, {
		name: "negation below an excluded directory",
		files: map[string]string{
			".gitignore":             "outer/ignored/\n!outer/ignored/keep.txt\n",
			"outer/ignored/keep.txt": "x\n",
		},
	}, {
		name: "negation inside an excluded directory",
		files: map[string]string{
			".gitignore":               "outer/ignored/\n",
			"outer/ignored/.gitignore": "!keep.txt\n",
			"outer/ignored/keep.txt":   "x\n",
		},
	}, {
		name: "rule declared in a subdirectory",
		files: map[string]string{
			"outer/.gitignore":         "ignored/\n",
			"outer/ignored/deep/f.txt": "x\n",
			"outer/keep.txt":           "x\n",
		},
	}, {
		name: "rule names a grandchild",
		files: map[string]string{
			".gitignore":               "outer/ignored/\n",
			"outer/ignored/deep/f.txt": "x\n",
			"outer/keep.txt":           "x\n",
		},
	}, {
		name: "rule in info/exclude",
		files: map[string]string{
			".git/info/exclude": "excluded/\n",
			"excluded/file":     "x\n",
			"kept.txt":          "x\n",
		},
	}, {
		name: "root .gitignore overrides info/exclude",
		files: map[string]string{
			".git/info/exclude": "*.log\n",
			".gitignore":        "!keep.log\n",
			"keep.log":          "x\n",
			"other.log":         "x\n",
		},
	}, {
		name: "children excluded but one re-included",
		files: map[string]string{
			".gitignore":      "foo/*\n!foo/bar\n",
			"foo/bar/baz.txt": "x\n",
			"foo/other.txt":   "x\n",
		},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if os.Getenv("GIT_VERSION") == "v2.11.0" {
				for _, content := range tc.files {
					if strings.Contains(content, "!") {
						t.Skip("oracle disabled: Git 2.11.0 does not honour re-include patterns")
					}
				}
			}

			dir := filepath.Join(t.TempDir(), "repo")
			require.NoError(t, os.MkdirAll(dir, 0o755))
			require.NoError(t, gitenv.Command("git", "-c", "init.defaultBranch=main", "-C", dir, "init", "-q").Run())

			for p, content := range tc.files {
				abs := filepath.Join(dir, filepath.FromSlash(p))
				require.NoError(t, os.MkdirAll(filepath.Dir(abs), 0o755))
				require.NoError(t, os.WriteFile(abs, []byte(content), 0o644))
			}

			out, err := gitenv.Command("git", "-C", dir, "ls-files", "--others", "--exclude-standard").Output()
			require.NoError(t, err)
			want := map[string]bool{}
			for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
				if line != "" {
					want[line] = true
				}
			}

			repo, err := PlainOpen(dir)
			require.NoError(t, err)
			defer func() { _ = repo.Close() }()

			wt, err := repo.Worktree()
			require.NoError(t, err)

			st, err := wt.Status()
			require.NoError(t, err)

			got := map[string]bool{}
			for path, s := range st {
				if s.Worktree == Untracked {
					got[path] = true
				}
			}

			assert.Equal(t, want, got, "untracked set must match reference git")
		})
	}
}

// `git maintenance run --task=loose-objects` packs loose objects into
// `loose-<hash>.pack` rather than `pack-<hash>.pack`. Its first run keeps the
// loose copies; the second deletes them, since they are now packed. A later
// commit that only touches the root leaves the subtree reachable solely
// through that pack.
func TestStatusReadsSubtreeStoredOnlyInLooseObjectsPack(t *testing.T) {
	t.Parallel()
	requireGitBinary(t)
	if !gitAtLeast(t, 2, 30, 0) {
		t.Skip("git maintenance gained the loose-objects task in 2.30")
	}

	dir := t.TempDir()
	git(t, dir, "init", "-q")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sub", "file"), []byte("sub\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "root"), []byte("one\n"), 0o644))
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-q", "-m", "first")

	git(t, dir, "maintenance", "run", "--task=loose-objects")
	git(t, dir, "maintenance", "run", "--task=loose-objects")

	require.NoError(t, os.WriteFile(filepath.Join(dir, "root"), []byte("two\n"), 0o644))
	git(t, dir, "commit", "-q", "-am", "second")

	subtree := strings.TrimSpace(git(t, dir, "rev-parse", "HEAD:sub"))
	_, err := os.Stat(filepath.Join(dir, ".git", "objects", subtree[:2], subtree[2:]))
	require.ErrorIs(t, err, os.ErrNotExist, "the subtree must live only in the loose-objects pack")
	packs, err := filepath.Glob(filepath.Join(dir, ".git", "objects", "pack", "pack-*"))
	require.NoError(t, err)
	require.Empty(t, packs)

	repo, err := PlainOpen(dir)
	require.NoError(t, err)
	defer func() { _ = repo.Close() }()

	wt, err := repo.Worktree()
	require.NoError(t, err)

	st, err := wt.Status()
	require.NoError(t, err)
	assert.True(t, st.IsClean(), "status: %v", st)
}

// A file whose metadata no longer matches its index entry is hashed to
// compare it with the entry, in the repository's object format: an
// unchanged file in a SHA-256 repository is not reported as modified.
func TestStatusHashesFilesInTheObjectFormat(t *testing.T) {
	t.Parallel()

	for _, f := range []formatcfg.ObjectFormat{formatcfg.SHA1, formatcfg.SHA256} {
		t.Run(f.String(), func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			r, err := PlainInit(dir, false, WithObjectFormat(f))
			require.NoError(t, err)
			t.Cleanup(func() { _ = r.Close() })
			w, err := r.Worktree()
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "a"), []byte("a\n"), 0o644))
			_, err = w.Add("a")
			require.NoError(t, err)
			_, err = w.Commit("a", &CommitOptions{Author: defaultSignature()})
			require.NoError(t, err)

			later := time.Now().Add(time.Hour)
			require.NoError(t, os.Chtimes(filepath.Join(dir, "a"), later, later))
			st, err := w.Status()
			require.NoError(t, err)
			require.True(t, st.IsClean(), "status: %v", st)
		})
	}
}

// beforeSetIndexStorer runs a hook when the index is stored, which a reset
// does last.
type beforeSetIndexStorer struct {
	*filesystem.Storage
	hook func()
}

func (s *beforeSetIndexStorer) SetIndex(idx *index.Index) error {
	if s.hook != nil {
		s.hook()
	}
	return s.Storage.SetIndex(idx)
}

func TestCheckoutCreateDoesNotOverwriteBranchCreatedDuringReset(t *testing.T) {
	t.Parallel()
	requireGitBinary(t)

	dir := t.TempDir()
	git(t, dir, "init", "-q")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "f"), []byte("1\n"), 0o644))
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-q", "-m", "c1")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "f"), []byte("2\n"), 0o644))
	git(t, dir, "commit", "-q", "-am", "c2")
	c1 := plumbing.NewHash(strings.TrimSpace(git(t, dir, "rev-parse", "HEAD~1")))
	c2 := plumbing.NewHash(strings.TrimSpace(git(t, dir, "rev-parse", "HEAD")))

	st := &beforeSetIndexStorer{Storage: filesystem.NewStorage(osfs.New(filepath.Join(dir, ".git")), cache.NewObjectLRUDefault())}
	r, err := Open(st, osfs.New(dir))
	require.NoError(t, err)
	w, err := r.Worktree()
	require.NoError(t, err)

	branch := plumbing.NewBranchReferenceName("feature")
	st.hook = func() {
		require.NoError(t, st.SetReference(plumbing.NewHashReference(branch, c2)))
	}

	err = w.Checkout(&CheckoutOptions{Hash: c1, Branch: branch, Create: true})
	require.ErrorContains(t, err, "already exists")

	ref, err := r.Reference(branch, true)
	require.NoError(t, err)
	assert.Equal(t, c2, ref.Hash())
}

// TestGitReportsFilteredUntrackedNames documents what reference git
// does with the names go-git's path gate filters out. Git lists every
// one of them as untracked and `clean -fdx` removes them, under all
// four combinations of core.protectNTFS and core.protectHFS — the
// settings gate what may enter the index, not what Status reports.
// core.ignorecase is off here, so .GIT and sub/.GIT are listed too;
// under it both Git and go-git skip them as .git.
// TestWorktreeOperationsSurviveDotGitDisguises pins go-git's side.
func TestGitReportsFilteredUntrackedNames(t *testing.T) {
	t.Parallel()

	if runtime.GOOS != "linux" {
		t.Skip("literal POSIX names")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is required")
	}

	names := []string{
		"git~1", ".GIT", ".git ", ".git.", ".git::$DATA", "GIT~1 ",
		".git\u200c", "sub/.GIT", "sub/git~1", "sub/.git\u200c",
	}

	for _, name := range names {
		for _, directory := range []bool{false, true} {
			t.Run(fmt.Sprintf("%q/directory=%t", name, directory), func(t *testing.T) {
				t.Parallel()

				dir := t.TempDir()
				gitRun(t, dir, "init", "-q")

				p := name
				if directory {
					p += "/inner.txt"
				}
				require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, p)), 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(dir, p), []byte("payload"), 0o644))

				for _, ntfs := range []bool{false, true} {
					for _, hfs := range []bool{false, true} {
						gitRun(t, dir, "config", "core.protectNTFS", fmt.Sprint(ntfs))
						gitRun(t, dir, "config", "core.protectHFS", fmt.Sprint(hfs))
						require.NotEmpty(t, gitRun(t, dir, "clean", "-fdxn"))
						reported := gitRun(t, dir, "status", "--porcelain", "-z", "--untracked-files=all")
						require.Equal(t, "?? "+p+"\x00", reported)
					}
				}

				require.Contains(t, gitRun(t, dir, "clean", "-fdx"), "Removing")
				_, err := os.Stat(filepath.Join(dir, p))
				require.ErrorIs(t, err, os.ErrNotExist)
			})
		}
	}
}

// TestStatusReadsInfoExcludeFromGitDir checks that info/exclude is found when
// the git directory is not at .git in the worktree. Status must match reference
// git, which reads the file from the common git directory.
//
// Skipped under -short or without a git binary.
func TestStatusReadsInfoExcludeFromGitDir(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("oracle disabled: -short")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("oracle disabled: git not found: %v", err)
	}

	run := func(t *testing.T, args ...string) {
		t.Helper()
		require.NoError(t, gitenv.Command("git", args...).Run())
	}

	for _, tc := range []struct {
		name string
		// setup returns the worktree to open and the git directory that holds
		// info/exclude.
		setup func(t *testing.T, base string) (worktree, gitDir string)
	}{{
		name: "separate git directory",
		setup: func(t *testing.T, base string) (string, string) {
			worktree, gitDir := filepath.Join(base, "repo"), filepath.Join(base, "storage")
			run(t, "init", "-q", "--separate-git-dir", gitDir, worktree)
			return worktree, gitDir
		},
	}, {
		name: "linked worktree",
		setup: func(t *testing.T, base string) (string, string) {
			main, linked := filepath.Join(base, "main"), filepath.Join(base, "linked")
			run(t, "-c", "init.defaultBranch=main", "init", "-q", main)
			run(t, "-C", main, "-c", "user.name=test", "-c", "user.email=test@example.com",
				"commit", "-q", "--allow-empty", "-m", "init")
			run(t, "-C", main, "worktree", "add", "-b", "linked", linked)

			// Git reads info/exclude only from the common directory, so a
			// file in the worktree's own git directory must not apply.
			dotGit, err := os.ReadFile(filepath.Join(linked, GitDirName))
			require.NoError(t, err)
			ownGitDir := strings.TrimSpace(strings.TrimPrefix(string(dotGit), "gitdir:"))
			require.NoError(t, os.MkdirAll(filepath.Join(ownGitDir, "info"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(ownGitDir, "info", "exclude"), []byte("kept.txt\n"), 0o644))

			return linked, filepath.Join(main, GitDirName)
		},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			worktree, gitDir := tc.setup(t, t.TempDir())

			require.NoError(t, os.MkdirAll(filepath.Join(gitDir, "info"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(gitDir, "info", "exclude"), []byte("excluded\n"), 0o644))
			for _, name := range []string{"excluded", "kept.txt"} {
				require.NoError(t, os.WriteFile(filepath.Join(worktree, name), []byte("x\n"), 0o644))
			}

			out, err := gitenv.Command("git", "-C", worktree, "ls-files", "--others", "--exclude-standard").Output()
			require.NoError(t, err)
			require.Equal(t, "kept.txt", strings.TrimSpace(string(out)))

			repo, err := PlainOpen(worktree)
			require.NoError(t, err)
			defer func() { _ = repo.Close() }()

			wt, err := repo.Worktree()
			require.NoError(t, err)

			st, err := wt.Status()
			require.NoError(t, err)

			got := map[string]bool{}
			for path, s := range st {
				if s.Worktree == Untracked {
					got[path] = true
				}
			}

			assert.Equal(t, map[string]bool{"kept.txt": true}, got)
		})
	}
}

// nilFilesystemStorer is a storer that implements storer.FilesystemStorer
// but has no filesystem to offer.
type nilFilesystemStorer struct {
	*memory.Storage
}

func (nilFilesystemStorer) Filesystem() billy.Filesystem { return nil }

func TestStatusWithStorerWithoutFilesystem(t *testing.T) {
	t.Parallel()

	storage, fs := memory.NewStorage(), memfs.New()
	_, err := Init(storage, WithWorkTree(fs))
	require.NoError(t, err)
	require.NoError(t, util.WriteFile(fs, "file", []byte("x\n"), 0o644))

	r, err := Open(nilFilesystemStorer{storage}, fs)
	require.NoError(t, err)
	defer func() { _ = r.Close() }()

	w, err := r.Worktree()
	require.NoError(t, err)

	status, err := w.Status()
	require.NoError(t, err)
	assert.Equal(t, Untracked, status.File("file").Worktree)
}
