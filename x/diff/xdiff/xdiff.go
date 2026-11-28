// Package xdiff adapts go-xdiff to go-git's optional diff backend interface.
// Register New with x/plugin to select the LGPL-licensed go-xdiff backend.
package xdiff

import (
	"context"
	"fmt"
	"iter"
	"regexp"
	"slices"

	native "github.com/go-git/go-xdiff"

	"github.com/go-git/go-git/v6/plumbing/diff"
)

// Options configures backend-specific comparison and default section behavior.
type Options struct {
	// Anchors are line prefixes that constrain patience diff.
	Anchors []string
	// IgnoreBlankLines suppresses blank-only hunks, not raw edits.
	IgnoreBlankLines bool
	// IgnoreRegex suppresses hunks whose changed lines all match an expression.
	// Expressions match full records, including final newlines.
	// Regexp pointers remain shared; do not modify them.
	IgnoreRegex []*regexp.Regexp
	// FunctionNames adds the preceding function header with SectionDefault.
	FunctionNames bool
	// FunctionContext expands hunks to whole functions with SectionDefault.
	FunctionContext bool
	// FindFunc identifies function headers. Nil uses native ASCII detection.
	// The input is borrowed and must not be modified or retained.
	FindFunc func([]byte) (name string, ok bool)
}

// New returns a backend with a snapshot of options, including its slices.
// Nil options disable backend filters and default function display.
// Each Diff request selects the algorithm, whitespace rules, and indent heuristic.
// Diff reports invalid options. Regexp pointers remain shared; do not modify them.
func New(options *Options) diff.Differ {
	opts := Options{}
	if options != nil {
		opts = *options
		opts.Anchors = slices.Clone(opts.Anchors)
		opts.IgnoreRegex = slices.Clone(opts.IgnoreRegex)
	}
	return &differ{options: opts}
}

type differ struct {
	options Options
}

func (d *differ) Diff(ctx context.Context, oldContent, newContent []byte, options diff.Options) (diff.Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	opts := native.Options{
		Anchors: d.options.Anchors, IgnoreBlankLines: d.options.IgnoreBlankLines,
		IgnoreRegex: d.options.IgnoreRegex, IndentHeuristic: options.IndentHeuristic,
	}
	switch options.Algorithm {
	case diff.Default, diff.Myers:
		opts.Algorithm = native.Myers
	case diff.Minimal:
		opts.Algorithm, opts.Minimal = native.Myers, true
	case diff.Patience:
		opts.Algorithm = native.Patience
	case diff.Histogram:
		opts.Algorithm = native.Histogram
	default:
		return nil, fmt.Errorf("%w: xdiff algorithm %d", diff.ErrUnsupportedOption, options.Algorithm)
	}
	if options.Whitespace & ^(diff.IgnoreAllSpace|diff.IgnoreSpaceChange|diff.IgnoreSpaceAtEOL|diff.IgnoreCRAtEOL) != 0 {
		return nil, fmt.Errorf("%w: xdiff whitespace flags %d", diff.ErrUnsupportedOption, options.Whitespace)
	}
	for _, flag := range []struct {
		neutral diff.Whitespace
		native  native.Whitespace
	}{
		{diff.IgnoreAllSpace, native.IgnoreAllSpace},
		{diff.IgnoreSpaceChange, native.IgnoreSpaceChange},
		{diff.IgnoreSpaceAtEOL, native.IgnoreSpaceAtEOL},
		{diff.IgnoreCRAtEOL, native.IgnoreCRAtEOL},
	} {
		if options.Whitespace&flag.neutral != 0 {
			opts.Whitespace |= flag.native
		}
	}
	r, err := native.Diff(ctx, oldContent, newContent, &opts)
	if err != nil {
		return nil, err
	}
	changes := r.Changes()
	edits := make([]diff.Edit, len(changes))
	for i, change := range changes {
		edits[i] = diff.Edit{
			Before: diff.LineRange{Start: change.OldStart, End: change.OldStart + change.OldLines},
			After:  diff.LineRange{Start: change.NewStart, End: change.NewStart + change.NewLines},
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &result{native: r, edits: edits, options: native.EmitOptions{
		FunctionNames: d.options.FunctionNames, FunctionContext: d.options.FunctionContext,
		FindFunc: d.options.FindFunc,
	}}, nil
}

type result struct {
	native  *native.Result
	edits   []diff.Edit
	options native.EmitOptions
}

func (r *result) Edits() iter.Seq[diff.Edit] {
	return slices.Values(r.edits)
}

func (r *result) Hunks(ctx context.Context, options diff.HunkOptions) iter.Seq2[diff.Hunk, error] {
	return func(yield func(diff.Hunk, error) bool) {
		if err := ctx.Err(); err != nil {
			yield(diff.Hunk{}, err)
			return
		}
		opts := r.options
		opts.Context, opts.InterHunkContext = options.Context, options.InterHunkContext
		switch options.Section {
		case diff.SectionDefault:
		case diff.SectionNone:
			opts.FunctionNames, opts.FunctionContext = false, false
		case diff.SectionFunction:
			opts.FunctionNames, opts.FunctionContext = true, false
		case diff.SectionWholeFunction:
			opts.FunctionNames, opts.FunctionContext = true, true
		default:
			yield(diff.Hunk{}, fmt.Errorf("%w: xdiff section mode %d", diff.ErrUnsupportedOption, options.Section))
			return
		}
		var lines []diff.Line
		stopped := false
		err := r.native.Emit(ctx, &opts, &native.EmitCallbacks{
			HunkHeaderFunc: func(h native.Hunk) error {
				lines = slices.Grow(lines[:0], len(h.Lines))
				for _, line := range h.Lines {
					if err := ctx.Err(); err != nil {
						return err
					}
					op := diff.Equal
					switch line.Operation {
					case native.Delete:
						op = diff.Delete
					case native.Insert:
						op = diff.Insert
					}
					lines = append(lines, diff.Line{Content: line.Content, Operation: op})
				}
				if !yield(diff.Hunk{
					Before:  diff.LineRange{Start: h.OldStart, End: h.OldStart + h.OldLines},
					After:   diff.LineRange{Start: h.NewStart, End: h.NewStart + h.NewLines},
					Section: h.Function, Lines: lines,
				}, nil) {
					stopped = true
					return stopIteration{}
				}
				return nil
			},
			// Complete hunks arrive above; native text and newline notices are unused.
			LineFunc: func(...[]byte) error { return nil },
		})
		if err != nil && !stopped {
			yield(diff.Hunk{}, err)
		}
	}
}

type stopIteration struct{}

func (stopIteration) Error() string { return "xdiff: iteration stopped" }
