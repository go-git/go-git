package gitattributes_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v6/plumbing/format/gitattributes"
)

func macroChain(length int) string {
	var chain strings.Builder
	for i := 1; i < length; i++ {
		fmt.Fprintf(&chain, "[attr]m%d m%d\n", i, i+1)
	}
	fmt.Fprintf(&chain, "[attr]m%d -text\n", length)
	return chain.String()
}

// The states the matcher reports are those `git check-attr -a` prints, for
// macros that are chained, cyclic, redefined, defined after use and given by
// the root, nested and info files.
func TestMatcherAgreesWithTheGitBinary(t *testing.T) {
	t.Parallel()

	gitBinary, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not available")
	}

	for _, tc := range []struct {
		name               string
		root, nested, info string
	}{
		{name: "chain of ten", root: macroChain(10) + "f m1\n"},
		{name: "chain of a thousand", root: macroChain(1000) + "f m1\n"},
		{name: "chain overridden by a later line", root: macroChain(50) + "f m1\nf text\n"},
		{name: "chain below a nested unset", root: macroChain(50) + "f m1\n", nested: "f m1 -text\n"},
		{name: "cycle", root: "[attr]a b x=1\n[attr]b a y=2\nf a\n"},
		{name: "macro defined after use", root: "f m\n[attr]m -diff v=1\n"},
		{name: "macro redefined", root: "[attr]m -diff\n[attr]m -merge\nf m\n"},
		{name: "binary redefined empty", root: "[attr]binary\nf binary\n"},
		{name: "binary below a later line", root: "f binary\nf text\n"},
		{name: "unset macro does not expand", root: "[attr]m -diff\nf -m\n"},
		{name: "valued macro does not expand", root: "[attr]m -diff\nf m=1\n"},
		{name: "info over nested over root", root: "f a=root\n", nested: "f a=nested b=nested\n", info: "f b=info\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			repo := t.TempDir()
			git := func(args ...string) string {
				cmd := exec.Command(gitBinary, args...)
				cmd.Dir = repo
				cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull)
				out, err := cmd.CombinedOutput()
				require.NoError(t, err, string(out))
				return string(out)
			}
			git("init", "-q")
			require.NoError(t, os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte(tc.root), 0o644))
			require.NoError(t, os.MkdirAll(filepath.Join(repo, "d"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(repo, "d", ".gitattributes"), []byte(tc.nested), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(repo, ".git", "info", "attributes"), []byte(tc.info), 0o644))
			stack := stackOf(t, tc.root, tc.nested, tc.info)

			for _, path := range []string{"f", "d/f"} {
				var want []string
				for line := range strings.SplitSeq(strings.TrimSpace(git("check-attr", "-a", "--", path)), "\n") {
					if line == "" {
						continue
					}
					fields := strings.SplitN(line, ": ", 3)
					require.Len(t, fields, 3, line)
					want = append(want, fields[1]+"="+fields[2])
				}
				require.NotEmpty(t, want, path)
				got, _ := gitattributes.NewMatcher(stack).Match(strings.Split(path, "/"), nil)
				assert.ElementsMatch(t, want, strings.Fields(describe(got)), path)
			}
		})
	}
}

func TestMatcherFollowsALongChainOfMacros(t *testing.T) {
	t.Parallel()

	stack := stackOf(t, macroChain(200000)+"f m1\n", "", "")

	got, matched := gitattributes.NewMatcher(stack).Match([]string{"f"}, []string{"text"})

	assert.True(t, matched)
	assert.True(t, got["text"].IsUnset())
}
