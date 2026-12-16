package git

import (
	"os"
	"os/exec"
	"testing"

	"github.com/go-git/go-billy/v6/memfs"
	"github.com/go-git/go-billy/v6/util"
	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v6/internal/test/gitenv"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/cache"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	storagefs "github.com/go-git/go-git/v6/storage/filesystem"
	"github.com/go-git/go-git/v6/storage/memory"
)

func TestAddUpdatedSubmodule(t *testing.T) {
	t.Parallel()
	testAddGitlink(t, "configured")
}

func TestAddEmbeddedGitlink(t *testing.T) {
	t.Parallel()
	testAddGitlink(t, "embedded")
}

func TestAddUninitializedSubmodule(t *testing.T) {
	t.Parallel()
	testAddGitlink(t, "uninitialized")
}

func testAddGitlink(t *testing.T, layout string) {
	t.Helper()
	for _, backend := range []string{"memory", "disk", "git"} {
		for _, mode := range []string{"path", "all", "glob", "parent", "skip-status"} {
			if backend == "git" && mode == "skip-status" {
				continue
			}
			t.Run(backend+"/"+mode, func(t *testing.T) {
				t.Parallel()
				if backend == "git" {
					if _, err := exec.LookPath("git"); err != nil {
						t.Skip("git is required")
					}
				}
				var r *Repository
				var err error
				if backend == "memory" {
					r, err = Init(memory.NewStorage(), WithWorkTree(memfs.New()))
				} else {
					r, err = PlainInit(t.TempDir(), false)
				}
				require.NoError(t, err)
				defer func() { _ = r.Close() }()
				w, err := r.Worktree()
				require.NoError(t, err)
				entries := 1
				if layout != "embedded" {
					require.NoError(t, util.WriteFile(w.Filesystem(), ".gitmodules", []byte("[submodule \"dependency\"]\n\tpath = lib/sub\n\turl = https://example.com/sub.git\n"), 0o644))
					_, err = w.Add(".gitmodules")
					require.NoError(t, err)
					entries++
				}
				require.NoError(t, w.Filesystem().MkdirAll("lib/sub", 0o755))
				first := plumbing.NewHash("0123456789012345678901234567890123456789")
				var sw *Worktree
				if layout != "uninitialized" {
					var sr *Repository
					if layout == "embedded" {
						nested, err := w.Filesystem().Chroot("lib/sub")
						require.NoError(t, err)
						dot, err := nested.Chroot(".git")
						require.NoError(t, err)
						sr, err = Init(storagefs.NewStorage(dot, cache.NewObjectLRUDefault()), WithWorkTree(nested))
						require.NoError(t, err)
					} else {
						sub, err := w.Submodule("dependency")
						require.NoError(t, err)
						require.NoError(t, sub.Init())
						sr, err = sub.Repository()
						require.NoError(t, err)
					}
					defer func() { _ = sr.Close() }()
					sw, err = sr.Worktree()
					require.NoError(t, err)
					require.NoError(t, util.WriteFile(sw.Filesystem(), "file", []byte("first"), 0o644))
					_, err = sw.Add("file")
					require.NoError(t, err)
					first, err = sw.Commit("first", defaultTestCommitOptions())
					require.NoError(t, err)
				}
				idx, err := r.Storer.Index()
				require.NoError(t, err)
				entry, err := idx.Add("lib/sub")
				require.NoError(t, err)
				entry.Mode, entry.Hash = filemode.Submodule, first
				require.NoError(t, r.Storer.SetIndex(idx))
				_, err = w.Commit("initial gitlink", defaultTestCommitOptions())
				require.NoError(t, err)
				expected := first
				if sw != nil {
					require.NoError(t, util.WriteFile(sw.Filesystem(), "file", []byte("second"), 0o644))
					_, err = sw.Add("file")
					require.NoError(t, err)
					expected, err = sw.Commit("second", defaultTestCommitOptions())
					require.NoError(t, err)
					require.NoError(t, util.WriteFile(sw.Filesystem(), "dirty", []byte("untracked"), 0o644))
				}
				if backend == "git" {
					args := []string{"-C", w.Filesystem().Root(), "add"}
					switch mode {
					case "all":
						args = append(args, "-A")
					case "glob":
						args = append(args, "lib/*")
					case "parent":
						args = append(args, "lib")
					default:
						args = append(args, "lib/sub")
					}
					out, gitErr := gitenv.CommandContext(t.Context(), "git", args...).CombinedOutput()
					require.NoError(t, gitErr, "%s", out)
				} else {
					switch mode {
					case "path":
						_, err = w.Add("lib/sub")
					case "parent":
						_, err = w.Add("lib")
					case "skip-status":
						err = w.AddWithOptions(&AddOptions{Path: "lib/sub", SkipStatus: true})
					case "all":
						err = w.AddWithOptions(&AddOptions{All: true})
					case "glob":
						err = w.AddGlob("lib/*")
					}
					require.NoError(t, err)
				}
				idx, err = r.Storer.Index()
				require.NoError(t, err)
				entry, err = idx.Entry("lib/sub")
				require.NoError(t, err)
				require.Equal(t, filemode.Submodule, entry.Mode)
				require.Equal(t, expected, entry.Hash)
				require.Len(t, idx.Entries, entries)
				if layout == "embedded" {
					_, err = w.Filesystem().Lstat(".gitmodules")
					require.ErrorIs(t, err, os.ErrNotExist)
				}
				if layout == "uninitialized" {
					return
				}
				commit, err := w.Commit("update gitlink", defaultTestCommitOptions())
				require.NoError(t, err)
				c, err := r.CommitObject(commit)
				require.NoError(t, err)
				tree, err := c.Tree()
				require.NoError(t, err)
				te, err := tree.FindEntry("lib/sub")
				require.NoError(t, err)
				require.Equal(t, filemode.Submodule, te.Mode)
				require.Equal(t, expected, te.Hash)
			})
		}
	}
}
