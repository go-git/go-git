package xdiff_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"iter"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	native "github.com/go-git/go-xdiff"

	"github.com/go-git/go-git/v6/plumbing/diff"

	"github.com/go-git/go-git/v6/x/diff/xdiff"
)

func compare(t *testing.T, d diff.Differ, old, updated []byte, options ...diff.Options) diff.Result {
	t.Helper()
	opts := diff.Options{}
	if len(options) != 0 {
		opts = options[0]
	}
	r, err := d.Diff(context.Background(), old, updated, opts)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func collectHunks(t *testing.T, sequence iter.Seq2[diff.Hunk, error]) []diff.Hunk {
	t.Helper()
	var hunks []diff.Hunk
	for h, err := range sequence {
		if err != nil {
			t.Fatal(err)
		}
		h.Lines = slices.Clone(h.Lines)
		for i := range h.Lines {
			h.Lines[i].Content = bytes.Clone(h.Lines[i].Content)
		}
		hunks = append(hunks, h)
	}
	return hunks
}

func TestOptionsSnapshot(t *testing.T) {
	t.Parallel()
	options := xdiff.Options{
		Anchors:     []string{"north"},
		IgnoreRegex: []*regexp.Regexp{regexp.MustCompile("^stamp:")},
	}
	before := options
	before.Anchors = slices.Clone(options.Anchors)
	before.IgnoreRegex = slices.Clone(options.IgnoreRegex)
	d := xdiff.New(&options)
	old, updated := []byte("north\neast\nsouth\n"), []byte("south\neast\nnorth\n")
	opts := diff.Options{Algorithm: diff.Patience}
	want := slices.Collect(compare(t, d, old, updated, opts).Edits())
	if !reflect.DeepEqual(options, before) {
		t.Fatal("constructor modified options")
	}
	options.Anchors[0] = "east"
	options.IgnoreRegex[0] = regexp.MustCompile("^never$")
	if got := slices.Collect(compare(t, d, old, updated, opts).Edits()); !reflect.DeepEqual(got, want) {
		t.Fatalf("options changed backend: got %+v, want %+v", got, want)
	}
	r := compare(t, d, []byte("stamp: yesterday\n"), []byte("stamp: today\n"))
	if len(slices.Collect(r.Edits())) != 1 {
		t.Fatal("output filter removed raw edit")
	}
	if got := collectHunks(t, r.Hunks(context.Background(), diff.HunkOptions{})); len(got) != 0 {
		t.Fatal("backend did not retain the original regex slice")
	}
}

func TestAlgorithms(t *testing.T) {
	t.Parallel()
	old := []byte("start\nred\nblue\nred\ngreen\nend\n")
	updated := []byte("start\ngreen\nred\nblue\nred\nend\n")
	for _, tc := range []struct {
		name    string
		options diff.Options
		opts    native.Options
	}{
		{"defaults", diff.Options{}, native.Options{}},
		{"myers", diff.Options{Algorithm: diff.Myers}, native.Options{Algorithm: native.Myers}},
		{"minimal", diff.Options{Algorithm: diff.Minimal}, native.Options{Minimal: true}},
		{"patience", diff.Options{Algorithm: diff.Patience}, native.Options{Algorithm: native.Patience}},
		{"anchors", diff.Options{Algorithm: diff.Patience}, native.Options{Algorithm: native.Patience, Anchors: []string{"green"}}},
		{"histogram", diff.Options{Algorithm: diff.Histogram, IndentHeuristic: true}, native.Options{Algorithm: native.Histogram, IndentHeuristic: true}},
		{"indent", diff.Options{IndentHeuristic: true}, native.Options{IndentHeuristic: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			before := tc.opts
			before.Anchors = slices.Clone(tc.opts.Anchors)
			expected, err := native.Diff(context.Background(), old, updated, &tc.opts)
			if err != nil {
				t.Fatal(err)
			}
			var want []diff.Edit
			for _, c := range expected.Changes() {
				want = append(want, diff.Edit{
					Before: diff.LineRange{Start: c.OldStart, End: c.OldStart + c.OldLines},
					After:  diff.LineRange{Start: c.NewStart, End: c.NewStart + c.NewLines},
				})
			}
			options := &xdiff.Options{Anchors: tc.opts.Anchors}
			if tc.name == "defaults" {
				options = nil
			}
			request := tc.options
			got := slices.Collect(compare(t, xdiff.New(options), old, updated, request).Edits())
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("got %+v, want %+v", got, want)
			}
			if !reflect.DeepEqual(tc.opts, before) || request != tc.options {
				t.Fatal("comparison modified options")
			}
		})
	}
}

func TestWhitespace(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		flag         diff.Whitespace
		old, updated string
	}{
		{"all", diff.IgnoreAllSpace, " a b\n", "ab\n"},
		{"change", diff.IgnoreSpaceChange, "a  b\n", "a b\n"},
		{"end", diff.IgnoreSpaceAtEOL, "ab \t\n", "ab\n"},
		{"cr", diff.IgnoreCRAtEOL, "ab\r\n", "ab\n"},
		{"combined", diff.IgnoreCRAtEOL | diff.IgnoreAllSpace, " a b\r\n", "ab\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			backend := xdiff.New(nil)
			if got := slices.Collect(compare(t, backend, []byte(tc.old), []byte(tc.updated)).Edits()); len(got) == 0 {
				t.Fatal("fixture has no byte changes")
			}
			r := compare(t, backend, []byte(tc.old), []byte(tc.updated), diff.Options{Whitespace: tc.flag})
			if got := slices.Collect(r.Edits()); len(got) != 0 {
				t.Fatalf("whitespace option was lost: %+v", got)
			}
		})
	}
}

func TestUnsupportedOptions(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, opts := range []diff.Options{
		{Algorithm: diff.Algorithm(255)},
		{Whitespace: diff.Whitespace(128)},
		{Whitespace: diff.IgnoreAllSpace | diff.Whitespace(128)},
	} {
		for _, inputs := range [][2][]byte{{nil, nil}, {[]byte("old\n"), []byte("new\n")}} {
			result, err := xdiff.New(nil).Diff(context.Background(), inputs[0], inputs[1], opts)
			if result != nil || !errors.Is(err, diff.ErrUnsupportedOption) {
				t.Fatalf("options %+v: result=%v, error=%v", opts, result, err)
			}
			if _, err := xdiff.New(nil).Diff(ctx, inputs[0], inputs[1], opts); !errors.Is(err, context.Canceled) {
				t.Fatalf("cancellation lost precedence: %v", err)
			}
		}
	}
}

func TestHunkRecords(t *testing.T) {
	t.Parallel()
	old, updated := []byte("same\r\n\x00\xff\r\nlast"), []byte("same\r\n\x00\xfe\r\nlast!")
	oldBefore, newBefore := bytes.Clone(old), bytes.Clone(updated)
	r := compare(t, xdiff.New(nil), old, updated)
	want := []diff.Line{
		{Operation: diff.Equal, Content: []byte("same\r\n")},
		{Operation: diff.Delete, Content: []byte("\x00\xff\r\n")},
		{Operation: diff.Delete, Content: []byte("last")},
		{Operation: diff.Insert, Content: []byte("\x00\xfe\r\n")},
		{Operation: diff.Insert, Content: []byte("last!")},
	}
	count := 0
	for h, err := range r.Hunks(context.Background(), diff.HunkOptions{Context: 1}) {
		if err != nil {
			t.Fatal(err)
		}
		if h.Before != (diff.LineRange{End: 3}) || h.After != (diff.LineRange{End: 3}) ||
			!reflect.DeepEqual(h.Lines, want) {
			t.Fatalf("unexpected hunk: %+v", h)
		}
		for _, line := range h.Lines {
			borrowed := false
			for _, source := range [][]byte{old, updated} {
				offset := bytes.Index(source, line.Content)
				if offset >= 0 && &line.Content[0] == &source[offset] {
					borrowed = true
				}
			}
			if !borrowed {
				t.Fatal("line content does not borrow input bytes")
			}
		}
		count++
	}
	if count != 1 || !bytes.Equal(old, oldBefore) || !bytes.Equal(updated, newBefore) {
		t.Fatal("unexpected hunk count or modified inputs")
	}
}

func TestFunctionOptions(t *testing.T) {
	t.Parallel()
	old := []byte("func first() {\n old\n keep\n}\n\nfunc second() {\n next\n}\n")
	updated := bytes.Replace(old, []byte(" old\n"), []byte(" new\n"), 1)
	for _, tc := range []struct{ custom, full bool }{
		{false, false}, {true, false}, {false, true}, {true, true},
	} {
		opts := xdiff.Options{FunctionContext: tc.full, FunctionNames: true}
		if tc.custom {
			opts.FindFunc = func(line []byte) (string, bool) {
				return "first-custom", bytes.HasPrefix(line, []byte("func "))
			}
		}
		before := opts
		backend := xdiff.New(&opts)
		if opts.FunctionNames != before.FunctionNames || opts.FunctionContext != before.FunctionContext ||
			reflect.ValueOf(opts.FindFunc).Pointer() != reflect.ValueOf(before.FindFunc).Pointer() {
			t.Fatal("constructor modified function options")
		}
		opts.FunctionNames, opts.FunctionContext, opts.FindFunc = false, false, nil
		r := compare(t, backend, old, updated)
		hunks := collectHunks(t, r.Hunks(context.Background(), diff.HunkOptions{}))
		if len(hunks) != 1 {
			t.Fatalf("unexpected hunks: %+v", hunks)
		}
		h := hunks[0]
		var output strings.Builder
		for _, line := range h.Lines {
			output.Write(line.Content)
		}
		if tc.full && (h.Before.Start != 0 || h.Before.End < 4 ||
			!strings.Contains(output.String(), " keep\n}\n") ||
			strings.Contains(output.String(), "func second()")) {
			t.Fatalf("function context lost: %+v %q", h, output.String())
		}
		if !tc.full && tc.custom && h.Section != "first-custom" {
			t.Fatalf("custom function name lost: %+v", h)
		}
		if !tc.full && !tc.custom && h.Section != "func first() {" {
			t.Fatalf("default function name lost: %+v", h)
		}
	}
}

func TestSectionOverrides(t *testing.T) {
	t.Parallel()
	old := []byte("func first() {\n old\n keep\n}\n\nfunc second() {\n next\n}\n")
	updated := bytes.Replace(old, []byte(" old\n"), []byte(" new\n"), 1)
	for _, defaults := range []struct{ names, whole bool }{
		{false, false}, {true, false}, {false, true}, {true, true},
	} {
		options := xdiff.Options{FunctionNames: defaults.names, FunctionContext: defaults.whole}
		result := compare(t, xdiff.New(&options), old, updated)
		for _, tc := range []struct {
			name         string
			mode         diff.SectionMode
			names, whole bool
		}{
			{"default", diff.SectionDefault, defaults.names, defaults.whole},
			{"none", diff.SectionNone, false, false},
			{"function", diff.SectionFunction, true, false},
			{"whole", diff.SectionWholeFunction, true, true},
			{"default-again", diff.SectionDefault, defaults.names, defaults.whole},
		} {
			t.Run(fmt.Sprintf("names=%t/whole=%t/%s", defaults.names, defaults.whole, tc.name), func(t *testing.T) {
				t.Parallel()
				opts := diff.HunkOptions{Section: tc.mode}
				before := opts
				hunks := collectHunks(t, result.Hunks(context.Background(), opts))
				if len(hunks) != 1 {
					t.Fatalf("hunks=%+v", hunks)
				}
				h := hunks[0]
				if tc.names && !tc.whole && h.Section != "func first() {" {
					t.Fatalf("section=%q", h.Section)
				}
				if !tc.names && !tc.whole && h.Section != "" {
					t.Fatalf("unexpected section=%q", h.Section)
				}
				if tc.whole {
					if h.Before.Start != 0 || h.Before.End != 4 {
						t.Fatalf("whole function range=%+v", h.Before)
					}
				} else if h.Before != (diff.LineRange{Start: 1, End: 2}) {
					t.Fatalf("line range=%+v", h.Before)
				}
				if opts != before || options.FunctionNames != defaults.names || options.FunctionContext != defaults.whole {
					t.Fatal("render modified options")
				}
			})
		}
	}
	t.Run("invalid-without-edits", func(t *testing.T) {
		t.Parallel()
		result := compare(t, xdiff.New(nil), nil, nil)
		count := 0
		for h, err := range result.Hunks(context.Background(), diff.HunkOptions{Section: diff.SectionMode(255)}) {
			count++
			if !errors.Is(err, diff.ErrUnsupportedOption) || !reflect.DeepEqual(h, diff.Hunk{}) {
				t.Fatalf("hunk=%+v, error=%v", h, err)
			}
		}
		if count != 1 {
			t.Fatalf("error yielded %d times", count)
		}
	})
}

func TestReusableIteratorsAndContext(t *testing.T) {
	t.Parallel()
	r := compare(t, xdiff.New(nil), []byte("a\nkeep\nb\n"), []byte("A\nkeep\nB\n"))
	edits := r.Edits()
	for range edits {
		break
	}
	want := []diff.Edit{
		{Before: diff.LineRange{End: 1}, After: diff.LineRange{End: 1}},
		{Before: diff.LineRange{Start: 2, End: 3}, After: diff.LineRange{Start: 2, End: 3}},
	}
	for range 2 {
		if got := slices.Collect(edits); !reflect.DeepEqual(got, want) {
			t.Fatalf("edits=%+v, want %+v", got, want)
		}
	}
	for _, tc := range []struct {
		opts diff.HunkOptions
		want int
	}{
		{diff.HunkOptions{}, 2},
		{diff.HunkOptions{InterHunkContext: 1}, 1},
		{diff.HunkOptions{Context: 1}, 1},
	} {
		sequence := r.Hunks(context.Background(), tc.opts)
		for _, err := range sequence {
			if err != nil {
				t.Fatal(err)
			}
			break
		}
		for range 2 {
			got := collectHunks(t, sequence)
			if len(got) != tc.want {
				t.Fatalf("options %+v: hunks=%d, want %d", tc.opts, len(got), tc.want)
			}
		}
	}
}

func TestHunkErrorsAndEarlyStop(t *testing.T) {
	t.Parallel()
	r := compare(t, xdiff.New(nil), []byte("old\nsame\nold\n"), []byte("new\nsame\nnew\n"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := xdiff.New(nil).Diff(ctx, nil, nil, diff.Options{}); err != context.Canceled {
		t.Fatalf("Diff: %v", err)
	}
	for _, tc := range []struct {
		ctx  context.Context
		opts diff.HunkOptions
		want error
	}{
		{ctx: ctx, want: context.Canceled},
		{ctx: context.Background(), opts: diff.HunkOptions{Context: -1}},
		{ctx: context.Background(), opts: diff.HunkOptions{InterHunkContext: -1}},
		{ctx: context.Background(), opts: diff.HunkOptions{Section: diff.SectionMode(255)}, want: diff.ErrUnsupportedOption},
		{ctx: ctx, opts: diff.HunkOptions{Section: diff.SectionMode(255)}, want: context.Canceled},
	} {
		count := 0
		for h, err := range r.Hunks(tc.ctx, tc.opts) {
			if err == nil || (tc.want != nil && !errors.Is(err, tc.want)) || !reflect.DeepEqual(h, diff.Hunk{}) {
				t.Fatalf("unexpected error yield: %+v, %v", h, err)
			}
			count++
		}
		if count != 1 {
			t.Fatalf("error yielded %d times", count)
		}
	}
	t.Run("cancel-after-yield", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		count := 0
		for h, err := range r.Hunks(ctx, diff.HunkOptions{}) {
			count++
			if count == 1 {
				if err != nil {
					t.Fatal(err)
				}
				cancel()
			} else if err != context.Canceled || !reflect.DeepEqual(h, diff.Hunk{}) {
				t.Fatalf("unexpected cancellation yield: %+v, %v", h, err)
			}
		}
		if count != 2 {
			t.Fatalf("yield count=%d, want one hunk and one error", count)
		}
	})
	t.Run("stop-and-reuse", func(t *testing.T) {
		t.Parallel()
		finds := 0
		d := xdiff.New(&xdiff.Options{FunctionNames: true, FindFunc: func([]byte) (string, bool) {
			finds++
			return "section", true
		}})
		result := compare(t, d, []byte("header\nold\nsame\nold\n"), []byte("header\nnew\nsame\nnew\n"))
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		sequence := result.Hunks(ctx, diff.HunkOptions{})
		count, findsAtYield := 0, 0
		sequence(func(_ diff.Hunk, err error) bool {
			if err != nil {
				t.Fatal(err)
			}
			count++
			findsAtYield = finds
			cancel()
			return false
		})
		if count != 1 || finds != findsAtYield {
			t.Fatal("iterator continued after early stop")
		}
		if got := collectHunks(t, result.Hunks(context.Background(), diff.HunkOptions{})); len(got) != 2 {
			t.Fatal("early stop modified result")
		}
	})
	t.Run("cancel-during-construction", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		d := xdiff.New(&xdiff.Options{FunctionNames: true, FindFunc: func([]byte) (string, bool) {
			cancel()
			return "section", true
		}})
		result := compare(t, d, []byte("header\nold\n"), []byte("header\nnew\n"))
		count := 0
		for h, err := range result.Hunks(ctx, diff.HunkOptions{}) {
			count++
			if err != context.Canceled || !reflect.DeepEqual(h, diff.Hunk{}) {
				t.Fatalf("unexpected construction error: %+v, %v", h, err)
			}
		}
		if count != 1 {
			t.Fatalf("cancellation yielded %d times", count)
		}
	})
}

func FuzzRoundTrip(f *testing.F) {
	f.Add([]byte("same\n\x00\xff\nold"), []byte("same\n\x00\xfe\nnew"))
	f.Add([]byte{}, []byte("added"))
	f.Add([]byte("removed\n"), []byte{})
	f.Add([]byte("equal"), []byte("equal"))
	f.Fuzz(func(t *testing.T, old, updated []byte) {
		r := compare(t, xdiff.New(nil), old, updated)
		if bytes.Equal(old, updated) {
			if len(slices.Collect(r.Edits())) != 0 {
				t.Fatal("equal inputs have edits")
			}
			return
		}
		var gotOld, gotNew bytes.Buffer
		for h, err := range r.Hunks(context.Background(), diff.HunkOptions{Context: max(len(old), len(updated))}) {
			if err != nil {
				t.Fatal(err)
			}
			before, after := 0, 0
			for _, line := range h.Lines {
				if line.Operation != diff.Insert {
					gotOld.Write(line.Content)
					before++
				}
				if line.Operation != diff.Delete {
					gotNew.Write(line.Content)
					after++
				}
			}
			if before != h.Before.End-h.Before.Start || after != h.After.End-h.After.Start {
				t.Fatal("line counts do not match hunk ranges")
			}
		}
		if !bytes.Equal(gotOld.Bytes(), old) || !bytes.Equal(gotNew.Bytes(), updated) {
			t.Fatal("hunk records do not reconstruct inputs")
		}
	})
}
