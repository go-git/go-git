package xdiff_test

import (
	"bytes"
	"context"
	"fmt"

	"github.com/go-git/go-git/v6/plumbing/diff"
	"github.com/go-git/go-git/v6/x/plugin"

	"github.com/go-git/go-git/v6/x/diff/xdiff"
)

func ExampleNew() {
	if err := plugin.Register(plugin.Differ(), func() diff.Differ { return xdiff.New(nil) }); err != nil {
		panic(err)
	}
	backend, err := plugin.Get(plugin.Differ())
	if err != nil {
		panic(err)
	}
	ctx := context.Background()
	result, err := backend.Diff(ctx, []byte("before\n"), []byte("after\n"),
		diff.Options{Algorithm: diff.Histogram, IndentHeuristic: true})
	if err != nil {
		panic(err)
	}
	for hunk, err := range result.Hunks(ctx, diff.HunkOptions{}) {
		if err != nil {
			panic(err)
		}
		for _, line := range hunk.Lines {
			switch line.Operation {
			case diff.Delete:
				fmt.Printf("removed: %s", line.Content)
			case diff.Insert:
				fmt.Printf("added: %s", line.Content)
			}
		}
	}
	// Output:
	// removed: before
	// added: after
}

func ExampleNew_sections() {
	backend := xdiff.New(&xdiff.Options{
		FindFunc: func(line []byte) (string, bool) {
			return "greeting", bytes.HasPrefix(line, []byte("func "))
		},
	})
	ctx := context.Background()
	result, err := backend.Diff(ctx,
		[]byte("func greeting() {\n before\n}\n"),
		[]byte("func greeting() {\n after\n}\n"), diff.Options{})
	if err != nil {
		panic(err)
	}
	for edit := range result.Edits() {
		fmt.Printf("before [%d,%d), after [%d,%d)\n",
			edit.Before.Start, edit.Before.End, edit.After.Start, edit.After.End)
	}
	for _, mode := range []diff.SectionMode{diff.SectionNone, diff.SectionFunction, diff.SectionWholeFunction} {
		for hunk, err := range result.Hunks(ctx, diff.HunkOptions{Section: mode}) {
			if err != nil {
				panic(err)
			}
			fmt.Printf("section: %q, before [%d,%d)\n", hunk.Section, hunk.Before.Start, hunk.Before.End)
		}
	}
	// Output:
	// before [1,2), after [1,2)
	// section: "", before [1,2)
	// section: "greeting", before [1,2)
	// section: "", before [0,3)
}

func ExampleNew_whitespace() {
	backend := xdiff.New(nil)
	result, err := backend.Diff(context.Background(), []byte("a  b\r\n"), []byte("a b\n"),
		diff.Options{Algorithm: diff.Minimal, Whitespace: diff.IgnoreSpaceChange | diff.IgnoreCRAtEOL})
	if err != nil {
		panic(err)
	}
	count := 0
	for range result.Edits() {
		count++
	}
	fmt.Println("edits:", count)
	// Output:
	// edits: 0
}
