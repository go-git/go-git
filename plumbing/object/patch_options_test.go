package object

import (
	"context"
	"errors"
	"iter"
	"os"
	"os/exec"
	"regexp"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/diff"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	fdiff "github.com/go-git/go-git/v6/plumbing/format/diff"
	"github.com/go-git/go-git/v6/storage/memory"
	"github.com/go-git/go-git/v6/x/plugin"
)

func TestPatchOptions(t *testing.T) {
	t.Parallel()
	for _, entryPoint := range []string{"change", "changes", "tree", "commit"} {
		t.Run(entryPoint, func(t *testing.T) {
			t.Parallel()
			if os.Getenv("GO_GIT_PATCH_PLUGIN_TEST") != t.Name() {
				cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+regexp.QuoteMeta(t.Name())+"$")
				cmd.Env = append(os.Environ(), "GO_GIT_PATCH_PLUGIN_TEST="+t.Name())
				output, err := cmd.CombinedOutput()
				require.NoError(t, err, "%s", output)
				return
			}
			storage := memory.NewStorage()
			trees := make([]*Tree, 2)
			commits := make([]*Commit, 2)
			for i, hash := range []string{
				"1111111111111111111111111111111111111111",
				"2222222222222222222222222222222222222222",
			} {
				tree := &Tree{s: storage, Entries: []TreeEntry{
					{Name: "module", Mode: filemode.Submodule, Hash: plumbing.NewHash(hash)},
					{Name: "second", Mode: filemode.Submodule, Hash: plumbing.NewHash(hash)},
				}}
				o := storage.NewEncodedObject()
				require.NoError(t, tree.Encode(o))
				treeHash, err := storage.SetEncodedObject(o)
				require.NoError(t, err)
				tree.Hash = treeHash
				trees[i] = tree
				commits[i] = &Commit{s: storage, TreeHash: treeHash}
			}
			change := &Change{
				From: ChangeEntry{Name: "module", Tree: trees[0], TreeEntry: trees[0].Entries[0]},
				To:   ChangeEntry{Name: "module", Tree: trees[1], TreeEntry: trees[1].Entries[0]},
			}
			second := &Change{
				From: ChangeEntry{Name: "second", Tree: trees[0], TreeEntry: trees[0].Entries[1]},
				To:   ChangeEntry{Name: "second", Tree: trees[1], TreeEntry: trees[1].Entries[1]},
			}
			backend := &patchTestDiffer{}
			factories := 0
			require.NoError(t, plugin.Register(plugin.Differ(), func() diff.Differ {
				factories++
				return backend
			}))
			options := &PatchOptions{Diff: diff.Options{Algorithm: diff.Histogram}}
			snapshot := *options
			run := func() (*Patch, error) {
				switch entryPoint {
				case "change":
					return change.PatchContext(t.Context(), options)
				case "changes":
					return Changes{change, second}.PatchContext(t.Context(), options)
				case "tree":
					return trees[0].PatchContext(t.Context(), trees[1], options)
				default:
					return commits[0].PatchContext(t.Context(), commits[1], options)
				}
			}
			patch, err := run()
			require.NoError(t, err)
			wantCalls := 2
			if entryPoint == "change" {
				wantCalls = 1
			}
			require.Equal(t, wantCalls, backend.calls)
			require.Equal(t, options.Diff, backend.options)
			require.Equal(t, snapshot, *options)
			require.Equal(t, 1, factories)
			require.ErrorIs(t, plugin.Register(plugin.Differ(), diff.NewDefault), plugin.ErrFrozen)
			require.Contains(t, patch.String(), "-Subproject commit 1111111111111111111111111111111111111111")
			require.Contains(t, patch.String(), "+Subproject commit 2222222222222222222222222222222222222222")
			stats := patch.Stats()
			wantStats := FileStats{{Name: "module", Addition: 1, Deletion: 1}}
			if entryPoint != "change" {
				wantStats = append(wantStats, FileStat{Name: "second", Addition: 1, Deletion: 1})
			}
			require.Equal(t, wantStats, stats)

			backend.err = errors.New("backend failed")
			_, err = run()
			require.ErrorIs(t, err, backend.err)
			backend.err = nil
			backend.nilResult = true
			_, err = run()
			require.ErrorContains(t, err, "nil result")
			require.Equal(t, 3, factories)
		})
	}
}

type patchTestDiffer struct {
	calls     int
	err       error
	nilResult bool
	options   diff.Options
}

func (d *patchTestDiffer) Diff(ctx context.Context, oldContent, newContent []byte, options diff.Options) (diff.Result, error) {
	d.calls++
	d.options = options
	if d.err != nil || d.nilResult {
		return nil, d.err
	}
	return diff.NewDefault().Diff(ctx, oldContent, newContent, diff.Options{})
}

func TestPatchStatsIgnoreDisplayFilters(t *testing.T) {
	t.Parallel()
	result, err := diff.NewDefault().Diff(t.Context(), []byte("old\n"), []byte("new\nextra\n"), diff.Options{})
	require.NoError(t, err)
	patch := &Patch{filePatches: []fdiff.FilePatch{&textFilePatch{
		result: statsOnlyResult{result},
		from: ChangeEntry{
			Name: "file", TreeEntry: TreeEntry{Mode: filemode.Regular},
		},
		to: ChangeEntry{
			Name: "file", TreeEntry: TreeEntry{Mode: filemode.Regular},
		},
	}}}
	require.Empty(t, patch.String())
	require.Equal(t, FileStats{{Name: "file", Addition: 2, Deletion: 1}}, patch.Stats())
}

func TestPatchOptionsCancellation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := Changes(nil).PatchContext(ctx, nil)
	require.ErrorIs(t, err, ErrCanceled)
}

type statsOnlyResult struct{ diff.Result }

func (statsOnlyResult) Hunks(context.Context, diff.HunkOptions) iter.Seq2[diff.Hunk, error] {
	return func(func(diff.Hunk, error) bool) {}
}
