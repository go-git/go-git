package pathutil

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestWindowsValidPath(t *testing.T) {
	t.Parallel()
	tests := []struct {
		path         string
		posix, win32 bool
	}{
		{".git", true, true},
		{".git . . .", false, false},
		{".git ", false, false},
		{".git  ", false, false},
		{".git . .", false, false},
		{".git . .", false, false},
		{".git::$INDEX_ALLOCATION", false, false},
		{".git:", false, false},
		{"git~1 ", false, false},
		{"git~1.", false, false},
		{"GIT~1 ", false, false},
		{"git~1::$DATA", false, false},
		{"CON", true, false},
		{"con", true, false},
		{"CON.txt", true, false},
		{"CON:ads", true, false},
		{"CON ", true, false},
		{"PRN", true, false},
		{"AUX", true, false},
		{"NUL", true, false},
		{"COM1", true, false},
		{"COM9", true, false},
		{"LPT1", true, false},
		{"LPT9", true, false},
		{"CONIN$", true, false},
		{"CONOUT$", true, false},
		{"a", true, true},
		{"a\\b", true, true},
		{"a/b", true, true},
		{".gitm", true, true},
		{"CONNECT", true, true},
		{"comic", true, true},
		{"COM", true, true},
		{"COM0", true, true},
		{"LPT0", true, true},
		// Bare ".git" / "git~1" stay valid here; the caller decides
		// whether they are permissible at the current path position.
		{".git", true, true},
		{"git~1", true, true},
	}

	for _, tc := range tests {
		t.Run(tc.path, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.posix, WindowsValidPath(tc.path, false), "non-Windows host")
			assert.Equal(t, tc.win32, WindowsValidPath(tc.path, true), "Windows host")
		})
	}
}

func TestIsNTFSDotGit(t *testing.T) {
	t.Parallel()

	tests := []struct {
		part string
		want bool
	}{
		// Bare canonical names match (parity with upstream).
		{".git", true},
		{".GIT", true},
		{"git~1", true},
		{"GIT~1", true},
		// Trailing-space / period / ADS variants on .git.
		{".git ", true},
		{".git.", true},
		{".git . . .", true},
		{".git::$INDEX_ALLOCATION", true},
		{".git:foo", true},
		// Same shapes on git~1.
		{"git~1 ", true},
		{"git~1.", true},
		{"git~1 . ", true},
		{"git~1::$DATA", true},
		{"GIT~1.", true},
		// Negatives.
		{".gitignore", false},
		{".gitmodules", false},
		{"gitfoo", false},
		{"git~2", false},
		{"git~10", false},
		{"git", false},
		{"", false},
		{".", false},
		{"readme.md", false},
	}

	for _, tc := range tests {
		t.Run(tc.part, func(t *testing.T) {
			t.Parallel()
			got := IsNTFSDotGit(tc.part)
			assert.Equal(t, tc.want, got, "IsNTFSDotGit(%q)", tc.part)
		})
	}
}

func TestIsNTFSDot(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		part            string
		dotgit          string
		shortnamePrefix string
		want            bool
	}{
		// .gitmodules direct match.
		{"plain .gitmodules", ".gitmodules", "gitmodules", "gi7eba", true},
		{"uppercase .GITMODULES", ".GITMODULES", "gitmodules", "gi7eba", true},
		{"mixed case .GitModules", ".GitModules", "gitmodules", "gi7eba", true},
		// NTFS trailing-space / period / ADS variants on .gitmodules.
		{"trailing space", ".gitmodules ", "gitmodules", "gi7eba", true},
		{"trailing dot", ".gitmodules.", "gitmodules", "gi7eba", true},
		{"trailing space and dot", ".gitmodules .", "gitmodules", "gi7eba", true},
		{"trailing many spaces", ".gitmodules   ", "gitmodules", "gi7eba", true},
		{"alternate data stream", ".gitmodules:foo", "gitmodules", "gi7eba", true},
		// 8.3 short-name standard form: gitmod~[1-4].
		{"short ~1", "gitmod~1", "gitmodules", "gi7eba", true},
		{"short ~4", "gitmod~4", "gitmodules", "gi7eba", true},
		{"short uppercase", "GITMOD~1", "gitmodules", "gi7eba", true},
		{"short ~5 not valid", "gitmod~5", "gitmodules", "gi7eba", false},
		{"short with ads", "gitmod~1:foo", "gitmodules", "gi7eba", true},
		// Fall-back short-name keyed on shortnamePrefix.
		{"fallback gi7eba~1", "gi7eba~1", "gitmodules", "gi7eba", true},
		{"fallback gi7eba~12345", "gi7eba~1", "gitmodules", "gi7eba", true},
		{"fallback gi7ebaX missing tilde", "gi7ebaXY", "gitmodules", "gi7eba", false},
		{"fallback gi7eba1 missing tilde", "gi7eba1X", "gitmodules", "gi7eba", false},
		// Negatives.
		{"plain .gitmodulesfoo", ".gitmodulesfoo", "gitmodules", "gi7eba", false},
		{"plain .gitignore is not gitmodules", ".gitignore", "gitmodules", "gi7eba", false},
		{"plain readme.md", "readme.md", "gitmodules", "gi7eba", false},
		{"empty string", "", "gitmodules", "gi7eba", false},
		{"only dot", ".", "gitmodules", "gi7eba", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := IsNTFSDot(tc.part, tc.dotgit, tc.shortnamePrefix)
			assert.Equal(t, tc.want, got, "IsNTFSDot(%q, %q, %q)", tc.part, tc.dotgit, tc.shortnamePrefix)
		})
	}
}

func TestIsNTFSDotGitmodules(t *testing.T) {
	t.Parallel()

	tests := []struct {
		part string
		want bool
	}{
		{".gitmodules", true},
		{".GITMODULES", true},
		{".gitmodules ", true},
		{".gitmodules.", true},
		{".gitmodules .", true},
		{".gitmodules:foo", true},
		{"gitmod~1", true},
		{"GITMOD~4", true},
		{"gi7eba~1", true},
		{".gitmodulesfoo", false},
		{".gitignore", false},
		{"readme.md", false},
		{"", false},
	}

	for _, tc := range tests {
		t.Run(tc.part, func(t *testing.T) {
			t.Parallel()
			got := IsNTFSDotGitmodules(tc.part)
			assert.Equal(t, tc.want, got, "IsNTFSDotGitmodules(%q)", tc.part)
		})
	}
}
