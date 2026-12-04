package dotgit

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-git/go-billy/v6"
	"github.com/go-git/go-billy/v6/memfs"
	"github.com/go-git/go-billy/v6/osfs"
	"github.com/go-git/go-billy/v6/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const sampleHash = "e8d3ffab552895c19b9fcf7aa264d277cde33881"

func TestValidHeadRefRecognizesWhatGitRecognizes(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		head string
		want bool
	}{
		{name: "reference", head: "ref: refs/heads/master\n", want: true},
		{name: "reference without separator", head: "ref:refs/heads/master\n", want: true},
		{name: "reference without newline", head: "ref: refs/heads/master", want: true},
		{name: "reference after blanks", head: "ref: \t\r\nrefs/heads/master\n", want: true},
		{name: "bare refs directory", head: "ref: refs/", want: true},
		{name: "reference with a space in it", head: "ref: refs/heads/a b\n", want: true},
		{name: "reference followed by NUL", head: "ref: refs/heads/master\x00junk", want: true},
		{name: "refs without a separator", head: "ref: refs"},
		{name: "reference outside refs", head: "ref: HEAD\n"},
		{name: "bare reference name", head: "refs/heads/master\n"},
		{name: "leading space", head: " ref: refs/heads/master\n"},
		{name: "vertical tab", head: "ref:\vrefs/heads/master\n"},
		{name: "form feed", head: "ref:\frefs/heads/master\n"},
		{name: "no-break space", head: "ref: refs/heads/master\n"},
		{name: "NUL", head: "ref:\x00refs/heads/master\n"},
		{name: "upper case keyword", head: "REF: refs/heads/master\n"},
		{name: "space before the colon", head: "ref : refs/heads/master\n"},
		{name: "last name byte inside the limit", head: "ref:" + strings.Repeat(" ", 246) + "refs/", want: true},
		{name: "separator beyond the limit", head: "ref:" + strings.Repeat(" ", 247) + "refs/"},
		{name: "name beyond the limit", head: "ref:" + strings.Repeat(" ", 1000) + "refs/x"},
		{name: "long tail after a reference", head: "ref: refs/heads/master\n" + strings.Repeat(" ", 1000), want: true},
		{name: "SHA-1", head: sampleHash + "\n", want: true},
		{name: "SHA-1 without newline", head: sampleHash, want: true},
		{name: "SHA-256", head: strings.Repeat("ab", 32) + "\n", want: true},
		{name: "upper case digits", head: strings.ToUpper(sampleHash), want: true},
		{name: "hash and more digits", head: sampleHash + "0\n", want: true},
		{name: "hash and a word", head: sampleHash + " trailing\n", want: true},
		{name: "hash and a letter", head: sampleHash + "x\n", want: true},
		{name: "hash and NUL", head: sampleHash + "\x00junk", want: true},
		{name: "hash beyond the limit", head: sampleHash + strings.Repeat(" ", 216), want: true},
		{name: "leading space before a hash", head: " " + sampleHash},
		{name: "short hash", head: sampleHash[:39]},
		{name: "non digit in a hash", head: "g" + sampleHash[1:]},
		{name: "empty", head: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fs := memfs.New()
			require.NoError(t, util.WriteFile(fs, "HEAD", []byte(tc.head), 0o644))

			assert.Equal(t, tc.want, New(fs).validHeadRef("HEAD"))
		})
	}
}

func TestValidHeadRefOnlyAcceptsSymlinksIntoRefs(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		target string
		want   bool
	}{
		{name: "below refs", target: "refs/heads/master", want: true},
		{name: "refs directory", target: "refs/", want: true},
		{name: "refs itself", target: "refs"},
		{name: "outside refs", target: "../HEAD"},
		{name: "name of a hash", target: sampleHash},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fs := memfs.New()
			require.NoError(t, fs.Symlink(tc.target, "HEAD"))

			assert.Equal(t, tc.want, New(fs).validHeadRef("HEAD"))
		})
	}

	t.Run("symlink to a valid file", func(t *testing.T) {
		t.Parallel()

		fs := memfs.New()
		require.NoError(t, util.WriteFile(fs, "real", []byte("ref: refs/heads/master\n"), 0o644))
		require.NoError(t, fs.Symlink("real", "HEAD"))

		assert.False(t, New(fs).validHeadRef("HEAD"))
	})
}

func TestValidHeadRefRejectsWhatIsNotAFile(t *testing.T) {
	t.Parallel()

	fs := memfs.New()
	require.NoError(t, fs.MkdirAll("HEAD", 0o755))

	assert.False(t, New(fs).validHeadRef("HEAD"))
	assert.False(t, New(fs).validHeadRef("missing"))
}

// bytesReadFS counts the bytes read through the files it opens.
type bytesReadFS struct {
	billy.Filesystem
	read int
}

type bytesReadFile struct {
	billy.File
	fs *bytesReadFS
}

func (f *bytesReadFile) Read(p []byte) (int, error) {
	n, err := f.File.Read(p)
	f.fs.read += n
	return n, err
}

func (fs *bytesReadFS) Open(name string) (billy.File, error) {
	f, err := fs.Filesystem.Open(name)
	if err != nil {
		return nil, err
	}
	return &bytesReadFile{File: f, fs: fs}, nil
}

func TestHeadAndCommonDirReadsAreBounded(t *testing.T) {
	t.Parallel()

	const huge = 4 << 20
	fs := &bytesReadFS{Filesystem: memfs.New()}
	require.NoError(t, util.WriteFile(fs, "HEAD", append([]byte("ref: refs/heads/master\n"), bytes.Repeat([]byte{' '}, huge)...), 0o644))

	assert.True(t, New(fs).validHeadRef("HEAD"))
	assert.LessOrEqual(t, fs.read, maxHeadRefSize)

	for _, dir := range []string{"objects", "refs"} {
		require.NoError(t, fs.MkdirAll(dir, 0o755))
	}
	require.NoError(t, util.WriteFile(fs, "commondir", bytes.Repeat([]byte{'x'}, huge), 0o644))
	fs.read = 0

	nested, err := New(fs).isGitDir(".")
	assert.False(t, nested)
	assert.ErrorContains(t, err, "exceeds")
	assert.LessOrEqual(t, fs.read, maxHeadRefSize+maxCommonDirSize+1)
}

func TestIsGitDirNeedsHeadObjectsAndRefs(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		remove string
		want   bool
	}{
		{name: "complete", want: true},
		{name: "no HEAD", remove: "HEAD"},
		{name: "no objects", remove: "objects"},
		{name: "no refs", remove: "refs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fs := memfs.New()
			require.NoError(t, util.WriteFile(fs, "g/HEAD", []byte("ref: refs/heads/master\n"), 0o644))
			require.NoError(t, fs.MkdirAll("g/objects", 0o755))
			require.NoError(t, fs.MkdirAll("g/refs", 0o755))
			if tc.remove != "" {
				require.NoError(t, util.RemoveAll(fs, "g/"+tc.remove))
			}

			got, err := New(fs).isGitDir("g")
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestIsGitDirReadsCommonDirLikeGit(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		commondir string
		wantGit   bool
		wantErr   string
	}{
		{name: "relative", commondir: "../common\n", wantGit: true},
		{name: "no newline", commondir: "../common", wantGit: true},
		{name: "CRLF", commondir: "../common\r\n", wantGit: true},
		{name: "several line ends", commondir: "../common\n\r\n", wantGit: true},
		{name: "trailing slash", commondir: "../common/\n", wantGit: true},
		{name: "text after NUL is ignored", commondir: "../common\x00junk\n", wantGit: true},
		{name: "NUL then newline", commondir: "../common\x00\n", wantGit: true},
		{name: "newline then NUL", commondir: "../common\n\x00junk"},
		{name: "trailing tab", commondir: "../common\t\n"},
		{name: "leading space", commondir: " ../common\n", wantErr: "invalid path"},
		{name: "embedded newline", commondir: "../common\n../x\n", wantErr: "invalid path"},
		{name: "missing last component", commondir: "../nothere\n"},
		{name: "missing middle component", commondir: "../nothere/x\n", wantErr: "invalid path"},
		{name: "empty", commondir: "", wantErr: "empty"},
		{name: "only line ends", commondir: "\r\n", wantErr: "empty"},
		{name: "NUL first", commondir: "\x00../common", wantErr: "empty"},
		{name: "past the limit", commondir: strings.Repeat("x", maxCommonDirSize+1), wantErr: "exceeds"},
		{name: "at the limit", commondir: strings.Repeat("x", maxCommonDirSize)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fs := memfs.New()
			require.NoError(t, util.WriteFile(fs, "g/HEAD", []byte("ref: refs/heads/master\n"), 0o644))
			require.NoError(t, util.WriteFile(fs, "g/commondir", []byte(tc.commondir), 0o644))
			require.NoError(t, fs.MkdirAll("common/objects", 0o755))
			require.NoError(t, fs.MkdirAll("common/refs", 0o755))

			got, err := New(fs).isGitDir("g")
			assert.Equal(t, tc.wantGit, got)
			if tc.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestIsGitDirReportsAnUnreadableCommonDirAsAnError(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, fs billy.Filesystem)
	}{
		{name: "directory", setup: func(t *testing.T, fs billy.Filesystem) {
			require.NoError(t, fs.MkdirAll("g/commondir", 0o755))
		}},
		{name: "dangling symbolic link", setup: func(t *testing.T, fs billy.Filesystem) {
			require.NoError(t, fs.Symlink("nowhere", "g/commondir"))
		}},
		{name: "outside the filesystem", setup: func(t *testing.T, fs billy.Filesystem) {
			require.NoError(t, util.WriteFile(fs, "g/commondir", []byte("../../../outside\n"), 0o644))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fs := memfs.New()
			require.NoError(t, util.WriteFile(fs, "g/HEAD", []byte("ref: refs/heads/master\n"), 0o644))
			tc.setup(t, fs)

			got, err := New(fs).isGitDir("g")
			assert.False(t, got)
			assert.Error(t, err)
		})
	}
}

func TestCheckModuleGitDirNestingWalksProperPrefixes(t *testing.T) {
	t.Parallel()

	fs := memfs.New()
	for _, dir := range []string{"modules/a/b/objects", "modules/a/b/refs", "modules/a/c"} {
		require.NoError(t, fs.MkdirAll(dir, 0o755))
	}
	require.NoError(t, util.WriteFile(fs, "modules/a/b/HEAD", []byte("ref: refs/heads/master\n"), 0o644))
	d := New(fs)

	assert.NoError(t, d.checkModuleGitDirNesting("modules/a"))
	assert.NoError(t, d.checkModuleGitDirNesting("modules/a/b"))
	assert.NoError(t, d.checkModuleGitDirNesting("modules/a/c/d"))
	assert.NoError(t, d.checkModuleGitDirNesting("modules/x/y/z"))

	for _, name := range []string{"modules/a/b/c", "modules/a/b/objects", "modules/a/b//c", "modules/a/b/c/d/e"} {
		assert.ErrorIs(t, d.checkModuleGitDirNesting(name), ErrModuleGitDirNested, name)
	}
}

func TestCheckModuleGitDirNestingIgnoresNonDirectoryPrefix(t *testing.T) {
	t.Parallel()

	fs := memfs.New()
	require.NoError(t, util.WriteFile(fs, "modules/a", []byte("file"), 0o644))

	assert.NoError(t, New(fs).checkModuleGitDirNesting("modules/a/b/c"))
}

// The fixtures of the differential tests are written to disk, where
// `git rev-parse --resolve-git-dir` can read them.
func gitRecognizes(t *testing.T, dir string) bool {
	t.Helper()

	cmd := exec.Command("git", "rev-parse", "--resolve-git-dir", dir)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "GIT_CONFIG_NOSYSTEM=1"}
	return cmd.Run() == nil
}

func TestIsGitDirAgreesWithGitOnHeadContents(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}

	root := t.TempDir()
	fs := osfs.New(root)
	require.NoError(t, fs.MkdirAll("g/objects", 0o755))
	require.NoError(t, fs.MkdirAll("g/refs", 0o755))

	fragments := []string{
		"ref:", "ref: ", " ", "\t", "\n", "\r", "\v", "\f", "\x00", " ", "refs/", "refs", "heads/", "master", "HEAD",
		"e8d3ffab552895c19b9fcf7aa264d277cde33881", "e8d3ffab552895c19b9fcf7aa264d277cde3388", "E8D3", "0", "f", "g", "REF:", "..",
	}
	rng := rand.New(rand.NewPCG(1, 2))
	heads := append(make([]string, 0, 155), "", "ref: refs/heads/master\n", sampleHash, "ref:"+strings.Repeat(" ", 246)+"refs/", "ref:"+strings.Repeat(" ", 247)+"refs/")
	for range 150 {
		var head strings.Builder
		for range 1 + rng.IntN(6) {
			head.WriteString(fragments[rng.IntN(len(fragments))])
		}
		heads = append(heads, head.String())
	}

	for i, head := range heads {
		require.NoError(t, util.WriteFile(fs, "g/HEAD", []byte(head), 0o644))

		got, err := New(fs).isGitDir("g")
		require.NoError(t, err)
		assert.Equal(t, gitRecognizes(t, filepath.Join(root, "g")), got, "case %d: HEAD %q", i, head)
	}
}

func TestIsGitDirAgreesWithGitOnCommonDirs(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}

	for i, content := range []string{
		"../common\n", "../common", "../common\r\n", "../common\n\r\n", "../common\r", "../common/\n", "../common/.\n",
		"../common\x00junk\n", "../common\x00\n", "../common\n\x00junk", "\x00../common", "../common\t\n", " ../common\n",
		"../common\n../x\n", "../nothere\n", "../nothere/x\n", "", "\n", ".\n", "../common/../common\n", "{root}/common\n",
		"{root}/common/\n", "{root}/nothere\n", "../g/../common\n", "../common/objects/..\n",
	} {
		t.Run(fmt.Sprintf("%d", i), func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			fs := osfs.New(root)
			require.NoError(t, fs.MkdirAll("common/objects", 0o755))
			require.NoError(t, fs.MkdirAll("common/refs", 0o755))
			require.NoError(t, util.WriteFile(fs, "g/HEAD", []byte("ref: refs/heads/master\n"), 0o644))
			content = strings.ReplaceAll(content, "{root}", root)
			require.NoError(t, util.WriteFile(fs, "g/commondir", []byte(content), 0o644))

			got, _ := New(fs).isGitDir("g")
			assert.Equal(t, gitRecognizes(t, filepath.Join(root, "g")), got, "commondir %q", content)
		})
	}
}

func TestIsGitDirAgreesWithGitOnSymbolicHeads(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}

	for _, target := range []string{"refs/heads/master", "refs/", "refs", "../HEAD", sampleHash, "refs/../../x"} {
		t.Run(target, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			fs := osfs.New(root)
			require.NoError(t, fs.MkdirAll("g/objects", 0o755))
			require.NoError(t, fs.MkdirAll("g/refs", 0o755))
			require.NoError(t, fs.Symlink(target, "g/HEAD"))

			got, err := New(fs).isGitDir("g")
			require.NoError(t, err)
			assert.Equal(t, gitRecognizes(t, filepath.Join(root, "g")), got)
		})
	}
}
