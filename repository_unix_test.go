//go:build !plan9 && unix && !windows

package git

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v6/internal/test/gitenv"
)

// preReceiveHook returns the bytes of a pre-receive hook script
// that prints m before exiting successfully
func preReceiveHook(m string) []byte {
	return fmt.Appendf(nil, "#!/bin/sh\nprintf '%s'\n", m)
}

func TestPlainInitFileMode(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	r, err := PlainInit(dir, false)
	require.NoError(t, err)
	defer func() { _ = r.Close() }()

	cfg, err := r.Config()
	require.NoError(t, err)
	assert.True(t, cfg.Core.FileMode)
}

// Both clients stage the same file in separate repositories so they write the
// same blob but neither can reuse the other's loose object.
func TestSharedLooseObjectPermissionsMatchGit(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("native git is not installed")
	}

	for _, mode := range []string{"0600", "0640", "0664"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			const filename = "shared.txt"
			runGit := func(dir string, args ...string) {
				t.Helper()
				cmd := gitenv.CommandContext(t.Context(), "git", args...)
				cmd.Dir = dir
				out, err := cmd.CombinedOutput()
				require.NoError(t, err, "%s: %s", args, out)
			}
			init := func() string {
				t.Helper()
				dir := t.TempDir()
				runGit(dir, "init", "-q")
				runGit(dir, "config", "core.sharedRepository", mode)
				runGit(dir, "config", "core.autocrlf", "false")
				require.NoError(t, os.WriteFile(filepath.Join(dir, filename), []byte("shared loose object\n"), 0o600))
				return dir
			}
			nativeDir, goDir := init(), init()
			runGit(nativeDir, "add", filename)

			r, err := PlainOpen(goDir)
			require.NoError(t, err)
			defer func() { require.NoError(t, r.Close()) }()
			w, err := r.Worktree()
			require.NoError(t, err)
			h, err := w.Add(filename)
			require.NoError(t, err)

			objectDir := filepath.Join(".git", "objects", h.String()[:2])
			for _, path := range []string{objectDir, filepath.Join(objectDir, h.String()[2:])} {
				want, err := os.Stat(filepath.Join(nativeDir, path))
				require.NoError(t, err)
				got, err := os.Stat(filepath.Join(goDir, path))
				require.NoError(t, err)
				assert.Equal(t, want.Mode(), got.Mode(), "%s", path)
			}
		})
	}
}
