package filesystem_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-git/go-billy/v6/osfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v6/internal/test/gitenv"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/cache"
	"github.com/go-git/go-git/v6/storage/filesystem"
)

// FETCH_HEAD resolves to what git rev-parse gives for it, both as git fetch
// writes the file and for content git does not write itself.
func TestFetchHeadIsReadAsGitReadsIt(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git not found: %v", err)
	}

	for _, objectFormat := range []string{"sha1", "sha256"} {
		t.Run(objectFormat, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			out, err := gitenv.Command("git", "-C", dir, "-c", "init.defaultBranch=main",
				"init", "-q", "--object-format="+objectFormat).CombinedOutput()
			if err != nil {
				t.Skipf("git init --object-format=%s: %s", objectFormat, out)
			}
			if _, err := os.Stat(filepath.Join(dir, ".git", "reftable")); err == nil {
				t.Skip("git defaults to the reftable backend")
			}
			commit := func(msg string) string {
				packRefsGit(t, dir, "-c", "user.name=a", "-c", "user.email=a@example.com",
					"commit", "-q", "--allow-empty", "-m", msg)
				return packRefsGit(t, dir, "rev-parse", "HEAD")
			}
			dev := commit("dev")
			packRefsGit(t, dir, "branch", "dev")
			main := commit("main")
			packRefsGit(t, dir, "remote", "add", "origin", ".")

			sto := filesystem.NewStorage(osfs.New(filepath.Join(dir, ".git")), cache.NewObjectLRUDefault())
			t.Cleanup(func() { require.NoError(t, sto.Close()) })

			fetchHead := filepath.Join(dir, ".git", "FETCH_HEAD")
			assertSameAsGit := func() string {
				content, err := os.ReadFile(fetchHead)
				require.NoError(t, err)

				ref, err := sto.Reference("FETCH_HEAD")
				out, gitErr := gitenv.Command("git", "-C", dir, "rev-parse", "--verify", "--quiet", "FETCH_HEAD").Output()
				if gitErr != nil {
					assert.ErrorIs(t, err, plumbing.ErrReferenceNotFound, "FETCH_HEAD %q", content)
					return ""
				}
				require.NoError(t, err, "FETCH_HEAD %q", content)
				want := strings.TrimSpace(string(out))
				assert.Equal(t, want, ref.Hash().String(), "FETCH_HEAD %q", content)
				return want
			}

			for _, tc := range []struct {
				fetch []string
				want  string
			}{
				{fetch: []string{".", "main"}, want: main},
				{fetch: []string{".", "dev", "main"}, want: dev},
				// Without an upstream to merge, every line is not-for-merge.
				{fetch: []string{"origin"}, want: dev},
			} {
				packRefsGit(t, dir, append([]string{"fetch", "-q"}, tc.fetch...)...)
				assert.Equal(t, tc.want, assertSameAsGit(), "git fetch %v", tc.fetch)
			}

			for _, content := range []string{
				"",
				"\n" + main + "\t\tbranch 'main' of .\n",
				"garbage\n" + main + "\t\tbranch 'main' of .\n",
				" " + main + "\t\tbranch 'main' of .\n",
				main[:10] + "\t\tbranch 'main' of .\n",
				main + "branch\n",
				"ref: refs/heads/main\n",
				main + "\t\tbranch 'main' of .\r\n",
				main + " branch 'main' of .\n",
				main + "\n",
				main,
				strings.ToUpper(main) + "\t\tbranch 'main' of .\n",
			} {
				require.NoError(t, os.WriteFile(fetchHead, []byte(content), 0o644))
				assertSameAsGit()
			}
		})
	}
}
