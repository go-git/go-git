package gitattributes_test

import (
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v6/plumbing/format/gitattributes"
)

// describe lists the states as `git check-attr -a` prints them, which leaves
// out attributes that are unspecified.
func describe(results map[string]gitattributes.Attribute) string {
	states := make([]string, 0, len(results))
	for name, attr := range results {
		switch {
		case attr.IsUnspecified():
			continue
		case attr.IsSet():
			states = append(states, name+"=set")
		case attr.IsUnset():
			states = append(states, name+"=unset")
		default:
			states = append(states, name+"="+attr.Value())
		}
	}
	sort.Strings(states)
	return strings.Join(states, " ")
}

// stackOf reads the root file, the file of directory d and the info file in
// ascending order of priority, as the worktree stacks them.
func stackOf(t testing.TB, root, nested, info string) []gitattributes.MatchAttribute {
	t.Helper()

	var stack []gitattributes.MatchAttribute
	for _, file := range []struct {
		content string
		domain  []string
	}{{root, nil}, {nested, []string{"d"}}, {info, nil}} {
		attrs, err := gitattributes.ReadAttributes(strings.NewReader(file.content), file.domain, file.domain == nil)
		require.NoError(t, err)
		stack = append(stack, attrs...)
	}
	return stack
}

// Each want lists what `git check-attr -a` prints for the path, with Git
// 2.54, in the form name=state sorted by name: attributes that are
// unspecified are not printed.
func TestMatcherReportsWhatGitCheckAttrPrints(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name               string
		root, nested, info string
		path               string
		want               string
	}{
		{name: "later line beats earlier line", root: "*.dat text\n*.dat -text\n", path: "x.dat", want: "text=unset"},
		{name: "later attribute beats earlier attribute", root: "*.dat text -text text=auto\n", path: "x.dat", want: "text=auto"},
		{name: "lines for different attributes combine", root: "*.dat text\n*.dat eol=lf\n*.dat !diff\n", path: "x.dat", want: "eol=lf text=set"},
		{name: "non matching line is ignored", root: "*.dat text\ny.txt -text\n", path: "x.dat", want: "text=set"},
		{name: "nested file beats root", root: "*.dat text\n", nested: "*.dat -text\n", path: "d/x.dat", want: "text=unset"},
		{name: "info beats nested", root: "*.dat text\n", nested: "*.dat -text\n", info: "*.dat text=auto\n", path: "d/x.dat", want: "text=auto"},
		{name: "builtin binary", root: "*.dat binary\n", path: "x.dat", want: "binary=set diff=unset merge=unset text=unset"},
		{name: "builtin binary after text", root: "*.dat text\n*.dat binary\n", path: "x.dat", want: "binary=set diff=unset merge=unset text=unset"},
		{name: "text after builtin binary", root: "*.dat binary\n*.dat text\n", path: "x.dat", want: "binary=set diff=unset merge=unset text=set"},
		{name: "text after builtin binary on one line", root: "*.dat binary text\n", path: "x.dat", want: "binary=set diff=unset merge=unset text=set"},
		{name: "text before builtin binary on one line", root: "*.dat text binary\n", path: "x.dat", want: "binary=set diff=unset merge=unset text=unset"},
		{name: "unset binary does not expand", root: "*.dat binary\n*.dat -binary\n", path: "x.dat", want: "binary=unset"},
		{name: "unspecified binary does not expand", root: "*.dat binary\n*.dat !binary\n", path: "x.dat", want: ""},
		{name: "binary with a value does not expand", root: "*.dat binary=yes\n", path: "x.dat", want: "binary=yes"},
		{name: "binary redefined", root: "[attr]binary text\n*.dat binary\n", path: "x.dat", want: "binary=set text=set"},
		{name: "binary redefined empty", root: "[attr]binary\n*.dat binary\n", path: "x.dat", want: "binary=set"},
		{name: "macro defined after use", root: "*.dat keep\n[attr]keep -text\n", path: "x.dat", want: "keep=set text=unset"},
		{name: "macro redefined replaces the earlier one", root: "[attr]keep -text\n[attr]keep -diff\n*.dat keep\n", path: "x.dat", want: "diff=unset keep=set"},
		{name: "macro redefined in info", root: "[attr]keep -text\n*.dat keep\n", info: "[attr]keep -diff\n", path: "x.dat", want: "diff=unset keep=set"},
		{name: "macro names are case sensitive", root: "[attr]Keep -text\n*.dat keep\n", path: "x.dat", want: "keep=set"},
		{name: "attribute names are case sensitive", root: "*.dat Text\n", path: "x.dat", want: "Text=set"},
		{name: "macro loses to a later attribute on its line", root: "[attr]keep diff\n*.dat keep -diff\n", path: "x.dat", want: "diff=unset keep=set"},
		{name: "macro beats an earlier attribute on its line", root: "[attr]keep diff\n*.dat -diff keep\n", path: "x.dat", want: "diff=set keep=set"},
		{name: "macro loses to a later line", root: "[attr]keep -text\n*.dat keep\n*.dat text\n", path: "x.dat", want: "keep=set text=set"},
		{name: "macro beats an earlier line", root: "[attr]keep -text\n*.dat text\n*.dat keep\n", path: "x.dat", want: "keep=set text=unset"},
		{name: "macro with a value is not expanded", root: "[attr]keep -text\n*.dat keep=1\n", path: "x.dat", want: "keep=1"},
		{name: "unset macro is not expanded", root: "[attr]keep -text\n*.dat keep\n*.dat -keep\n", path: "x.dat", want: "keep=unset"},
		{name: "macro expansion keeps values", root: "[attr]keep eol=crlf note=hi\n*.dat keep\n", path: "x.dat", want: "eol=crlf keep=set note=hi"},
		{name: "macro within a macro", root: "[attr]a b\n[attr]b c\n[attr]c -text\n*.dat a\n", path: "x.dat", want: "a=set b=set c=set text=unset"},
		{name: "inner macro beats earlier attribute of the outer", root: "[attr]a x b\n[attr]b -x\n*.dat a\n", path: "x.dat", want: "a=set b=set x=unset"},
		{name: "inner macro loses to later attribute of the outer", root: "[attr]a b x\n[attr]b -x\n*.dat a\n", path: "x.dat", want: "a=set b=set x=set"},
		{name: "outer macro beats the attribute it replaces", root: "*.dat text\n[attr]a -text\n*.dat a\n", path: "x.dat", want: "a=set text=unset"},
		{name: "macro expansion overrides a lower macro", root: "[attr]a b\n[attr]b -c d\n*.dat c=1\n*.dat a\n", path: "x.dat", want: "a=set b=set c=unset d=set"},
		{name: "expansion of an unset macro name is skipped", root: "[attr]a -b\n[attr]b -text\n*.dat a\n*.dat b\n", path: "x.dat", want: "a=set b=set text=unset"},
		{name: "macro cycle of two", root: "[attr]a b\n[attr]b a -text\n*.dat a\n", path: "x.dat", want: "a=set b=set text=unset"},
		{name: "macro cycle of two with values", root: "[attr]a b c=1\n[attr]b a d\n*.dat a\n", path: "x.dat", want: "a=set b=set c=1 d=set"},
		{name: "macro naming itself", root: "[attr]a a -text\n*.dat a\n", path: "x.dat", want: "a=set text=unset"},
		{name: "empty macro", root: "[attr]a\n*.dat a\n", path: "x.dat", want: "a=set"},
		{name: "explicitly unspecified attribute is not reported", root: "*.dat text\n*.dat !text\n", path: "x.dat", want: ""},
		{name: "value of an unset attribute is dropped", root: "*.dat text\n*.dat -text=x\n", path: "x.dat", want: "text=unset"},
		{name: "no line matches", root: "*.txt text\n", path: "x.dat", want: ""},
		{name: "no lines", root: "", path: "x.dat", want: ""},
		{name: "directory pattern matches no file", root: "docs/ -text\n", path: "docs/x", want: ""},
		{name: "path outside the nested domain", root: "*.dat text\n", nested: "*.dat -text\n", path: "x.dat", want: "text=set"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			m := gitattributes.NewMatcher(stackOf(t, tc.root, tc.nested, tc.info))
			path := strings.Split(tc.path, "/")

			all, _ := m.Match(path, nil)
			assert.Equal(t, tc.want, describe(all))
			for _, name := range append(strings.Fields(strings.ReplaceAll(tc.want, "=", " ")), "text", "absent") {
				one, _ := m.Match(path, []string{name})
				assert.Equal(t, all[name], one[name], name)
				assert.LessOrEqual(t, len(one), 1, name)
			}
		})
	}
}

func TestMatcherSelectionReturnsOnlyTheSelectedAttributes(t *testing.T) {
	t.Parallel()

	m := gitattributes.NewMatcher(stackOf(t, "[attr]keep -text eol=lf\n*.dat keep diff=lfs\n*.dat -filter\n", "", ""))
	path := []string{"x.dat"}

	for _, tc := range []struct {
		name      string
		selection []string
		want      string
	}{
		{name: "all when nothing is selected", selection: nil, want: "diff=lfs eol=lf filter=unset keep=set text=unset"},
		{name: "all when the selection is empty", selection: []string{}, want: "diff=lfs eol=lf filter=unset keep=set text=unset"},
		{name: "one attribute", selection: []string{"diff"}, want: "diff=lfs"},
		{name: "attribute of a macro", selection: []string{"eol", "text"}, want: "eol=lf text=unset"},
		{name: "repeated name", selection: []string{"diff", "diff"}, want: "diff=lfs"},
		{name: "unknown name", selection: []string{"nope", "filter"}, want: "filter=unset"},
		{name: "only unknown names", selection: []string{"nope"}, want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			results, matched := m.Match(path, tc.selection)
			assert.Equal(t, tc.want, describe(results))
			assert.True(t, matched)
		})
	}
}

func TestMatcherToleratesEmptyEntriesInTheStack(t *testing.T) {
	t.Parallel()

	stack := slices.Concat(
		[]gitattributes.MatchAttribute{
			{},
			{Name: "keep", Attributes: []gitattributes.Attribute{nil}},
		},
		stackOf(t, "*.dat keep text\n", "", ""),
		[]gitattributes.MatchAttribute{
			{Pattern: gitattributes.ParsePattern("*.dat", nil), Attributes: []gitattributes.Attribute{nil}},
		},
	)

	results, matched := gitattributes.NewMatcher(stack).Match([]string{"x.dat"}, nil)
	assert.True(t, matched)
	assert.Equal(t, "keep=set text=set", describe(results))

	results, matched = gitattributes.NewMatcher(nil).Match([]string{"x.dat"}, nil)
	assert.False(t, matched)
	assert.Empty(t, results)
}

func TestMatcherLeavesTheStackAsItWasGiven(t *testing.T) {
	t.Parallel()

	stack := stackOf(t, "[attr]keep -text\n[attr]binary text\n*.dat keep binary\n", "*.dat -diff\n", "*.dat eol=lf\n")
	before := stackOf(t, "[attr]keep -text\n[attr]binary text\n*.dat keep binary\n", "*.dat -diff\n", "*.dat eol=lf\n")

	m := gitattributes.NewMatcher(stack)
	_, _ = m.Match([]string{"d", "x.dat"}, nil)

	require.Len(t, stack, len(before))
	for i := range stack {
		assert.Equal(t, before[i].Name, stack[i].Name)
		assert.True(t, reflect.DeepEqual(before[i].Attributes, stack[i].Attributes), "line %d", i)
	}
}

func TestMatcherIsSafeForConcurrentUse(t *testing.T) {
	t.Parallel()

	m := gitattributes.NewMatcher(stackOf(t, "[attr]keep -text\n*.dat keep\n*.dat diff=lfs\n", "*.dat eol=lf\n", ""))

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 200 {
				all, _ := m.Match([]string{"d", "x.dat"}, nil)
				assert.Equal(t, "diff=lfs eol=lf keep=set text=unset", describe(all))
				one, _ := m.Match([]string{"d", "x.dat"}, []string{"text"})
				assert.Equal(t, "text=unset", describe(one))
			}
		})
	}
	wg.Wait()
}

// The reset keeps one matcher per directory stack and asks it about many
// paths, so building one should cost little against the lines it reads and
// asking about a path should stay cheap when few lines apply to it.
func benchmarkStack(lines int) []gitattributes.MatchAttribute {
	var content strings.Builder
	content.WriteString("[attr]keep -text\n")
	for i := range lines {
		fmt.Fprintf(&content, "dir%d/*.go text eol=lf diff=go\n", i)
	}
	content.WriteString("*.dat keep\n")
	stack, _ := gitattributes.ReadAttributes(strings.NewReader(content.String()), nil, true)
	return stack
}

func BenchmarkNewMatcher(b *testing.B) {
	for _, lines := range []int{100, 10000} {
		stack := benchmarkStack(lines)
		b.Run(fmt.Sprintf("lines=%d", lines), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				gitattributes.NewMatcher(stack)
			}
		})
	}
}

func BenchmarkMatch(b *testing.B) {
	selection := []string{"text", "crlf", "filter"}
	for _, lines := range []int{100, 10000} {
		m := gitattributes.NewMatcher(benchmarkStack(lines))
		for _, tc := range []struct {
			name      string
			path      []string
			selection []string
		}{
			{name: "no line applies", path: []string{"src", "main.rs"}, selection: selection},
			{name: "last line applies", path: []string{"src", "x.dat"}, selection: selection},
			{name: "a middle line applies", path: []string{fmt.Sprintf("dir%d", lines/2), "a.go"}, selection: selection},
			{name: "all attributes of a middle line", path: []string{fmt.Sprintf("dir%d", lines/2), "a.go"}},
		} {
			b.Run(fmt.Sprintf("lines=%d/%s", lines, tc.name), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					m.Match(tc.path, tc.selection)
				}
			})
		}
	}
}

func TestMatcherReportsAttributesLinesMakeUnspecified(t *testing.T) {
	t.Parallel()

	m := gitattributes.NewMatcher(stackOf(t, "*.dat text eol=lf\n*.dat !text\n", "", ""))
	path := []string{"x.dat"}

	all, matched := m.Match(path, nil)
	assert.True(t, matched)
	require.Contains(t, all, "text")
	assert.True(t, all["text"].IsUnspecified())

	one, matched := m.Match(path, []string{"text"})
	assert.True(t, matched)
	require.Contains(t, one, "text")
	assert.True(t, one["text"].IsUnspecified())

	assert.NotContains(t, all, "diff")
}

func TestMatcherReportsWhetherAnyLineApplies(t *testing.T) {
	t.Parallel()

	m := gitattributes.NewMatcher(stackOf(t, "*.dat text\n*.txt !text\n", "", ""))

	for _, tc := range []struct {
		name      string
		path      string
		selection []string
		want      bool
	}{
		{name: "line applies", path: "x.dat", want: true},
		{name: "line applies and selection finds nothing", path: "x.dat", selection: []string{"diff"}, want: true},
		{name: "line only makes unspecified", path: "x.txt", want: true},
		{name: "no line applies", path: "x.rs", want: false},
		{name: "no line applies with a selection", path: "x.rs", selection: []string{"text"}, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, matched := m.Match([]string{tc.path}, tc.selection)
			assert.Equal(t, tc.want, matched)
		})
	}
}

func TestMatcherFollowsLongMacroChainsAndCycles(t *testing.T) {
	t.Parallel()

	const length = 200000
	var content strings.Builder
	for i := range length {
		fmt.Fprintf(&content, "[attr]m%d m%d\n", i, i+1)
	}
	fmt.Fprintf(&content, "[attr]m%d -text eol=lf\n", length)
	content.WriteString("*.dat m0\n")

	m := gitattributes.NewMatcher(stackOf(t, content.String(), "", ""))
	path := []string{"x.dat"}

	all, matched := m.Match(path, nil)
	assert.True(t, matched)
	assert.Len(t, all, length+3)
	assert.Equal(t, "m0=set", describe(map[string]gitattributes.Attribute{"m0": all["m0"]}))
	assert.True(t, all[fmt.Sprintf("m%d", length)].IsSet())
	assert.True(t, all["text"].IsUnset())
	assert.Equal(t, "lf", all["eol"].Value())

	one, _ := m.Match(path, []string{"text"})
	assert.Equal(t, "text=unset", describe(one))

	content.WriteString("[attr]m" + fmt.Sprint(length) + " m0\n")
	cyclic := gitattributes.NewMatcher(stackOf(t, content.String(), "", ""))
	all, _ = cyclic.Match(path, nil)
	assert.Len(t, all, length+1)
	assert.True(t, all["m0"].IsSet())
}

func TestMatcherKeepsPrecedenceInsideDeepMacros(t *testing.T) {
	t.Parallel()

	const depth = 50000
	var content strings.Builder
	for i := range depth {
		fmt.Fprintf(&content, "[attr]m%d x%d m%d\n", i, i, i+1)
	}
	fmt.Fprintf(&content, "[attr]m%d -x0 -x%d\n", depth, depth-1)
	content.WriteString("*.dat m0\n")

	all, _ := gitattributes.NewMatcher(stackOf(t, content.String(), "", "")).Match([]string{"x.dat"}, []string{"x0", fmt.Sprintf("x%d", depth-1), "x1"})
	assert.True(t, all["x0"].IsUnset())
	assert.True(t, all[fmt.Sprintf("x%d", depth-1)].IsUnset())
	assert.True(t, all["x1"].IsSet())
}
