// Package diff defines interfaces for line-oriented diff backends.
// Backends compute text changes; callers handle file metadata and colors.
package diff

import (
	"context"
	"errors"
	"iter"
)

// ErrUnsupportedOption identifies an option the backend cannot honor.
var ErrUnsupportedOption = errors.New("diff: unsupported option")

// Options controls one comparison. Backends must not modify options or inputs.
// Unsupported requests must return an error that wraps ErrUnsupportedOption.
type Options struct {
	Algorithm       Algorithm
	Whitespace      Whitespace
	IndentHeuristic bool
}

// Algorithm selects a matching algorithm.
// Backends may use different heuristics and produce different edit boundaries.
type Algorithm uint8

const (
	// Default preserves the backend's default algorithm.
	Default Algorithm = iota
	// Myers requests the Myers algorithm.
	Myers
	// Minimal requests a minimal Myers edit script.
	Minimal
	// Patience requests the patience algorithm.
	Patience
	// Histogram requests the histogram algorithm.
	Histogram
)

// Whitespace is a set of whitespace comparison rules. Zero compares exactly.
type Whitespace uint8

const (
	// IgnoreAllSpace ignores whitespace within records.
	IgnoreAllSpace Whitespace = 1 << iota
	// IgnoreSpaceChange treats runs of whitespace as equivalent.
	IgnoreSpaceChange
	// IgnoreSpaceAtEOL ignores trailing whitespace.
	IgnoreSpaceAtEOL
	// IgnoreCRAtEOL ignores a carriage return before a record's newline.
	IgnoreCRAtEOL
)

// Differ compares text as newline-delimited byte records. A final record does
// not need a newline. Options apply only to this comparison. False and zero
// fields do not inherit constructor settings, except for Algorithm Default.
//
// The context must be non-nil. Implementations must not modify the inputs.
// A result may retain them, so callers must not modify the inputs while they
// use the result.
type Differ interface {
	Diff(ctx context.Context, oldContent, newContent []byte, options Options) (Result, error)
}

// Result describes a completed text comparison. Its methods must not modify it.
// Each method returns a reusable iterator. Iteration stops when the caller
// breaks its range loop; implementations must not start background work.
type Result interface {
	// Edits visits raw replacements, without context or output filters.
	// Edits are ordered and non-overlapping. Gaps between edits contain the
	// same number of records on both sides, including the final gap.
	// Comparison is complete, so iteration cannot return a new error.
	Edits() iter.Seq[Edit]
	// Hunks constructs display hunks without file metadata or colors.
	// The context must be non-nil. Negative context lengths are invalid.
	// An error is yielded once with an empty Hunk, then iteration stops.
	// Cancellation is checked between hunks and during their construction.
	Hunks(ctx context.Context, options HunkOptions) iter.Seq2[Hunk, error]
}

// LineRange identifies newline-delimited records with zero-based, half-open
// indexes. End must be at least Start and within the corresponding input.
type LineRange struct {
	Start int
	End   int
}

// Edit replaces Before with After. An empty Before range is an insertion;
// an empty After range is a deletion. At least one range must be nonempty.
type Edit struct {
	Before LineRange
	After  LineRange
}

// Operation identifies the role of an emitted line.
type Operation int8

const (
	// Delete identifies a removed line.
	Delete Operation = -1
	// Equal identifies unchanged context.
	Equal Operation = 0
	// Insert identifies an added line.
	Insert Operation = 1
)

// Line contains one input record, including its newline when present.
// Content is borrowed and is valid only during the current hunk iteration.
// The caller must not modify it.
// A caller can detect a missing final newline from Content.
type Line struct {
	Content   []byte
	Operation Operation
}

// Hunk contains display ranges, an optional section heading, and ordered lines.
// Lines and their content are valid only during the current iteration.
// Copy them before retention. The caller must not modify either slice.
// Equal lines consume a record from each input, Delete lines from Before,
// and Insert lines from After. Counts must match the ranges.
type Hunk struct {
	Before  LineRange
	After   LineRange
	Section string
	Lines   []Line
}

// HunkOptions controls display hunks without changing raw edits.
type HunkOptions struct {
	// Context is the number of unchanged lines before and after each change.
	Context int
	// InterHunkContext joins hunks separated by at most this many extra lines.
	InterHunkContext int
	// Section controls section headings and function expansion.
	Section SectionMode
}

// SectionMode selects section headings and function expansion.
type SectionMode uint8

const (
	// SectionDefault preserves the backend's default section policy.
	SectionDefault SectionMode = iota
	// SectionNone disables section headings and function expansion.
	SectionNone
	// SectionFunction adds function headings without expanding context.
	SectionFunction
	// SectionWholeFunction expands context to include complete functions.
	SectionWholeFunction
)
