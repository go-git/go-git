package diff

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"iter"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/sergi/go-diff/diffmatchpatch"
)

// NewDefault returns go-git's go-diff backend. Each comparison uses an
// independent diffmatchpatch instance with the existing one-hour time limit.
// Default and Myers select its Myers-based matcher with half-match heuristics.
//
// The backend supports context lengths, inter-hunk context, and section names.
// Cancellation is checked before and after the underlying comparison, which
// cannot be interrupted.
func NewDefault() Differ {
	return defaultDiffer{}
}

// DefaultOptions configures the go-diff backend.
type DefaultOptions struct {
	// FindSection identifies a section heading in a borrowed input record.
	// Nil selects the default rule: a leading ASCII letter, underscore, or $.
	// Return false for every record to omit section headings.
	FindSection func([]byte) (name string, ok bool)
}

// NewDefaultWithOptions returns the go-diff backend with custom section detection.
// The backend copies options and does not modify them.
func NewDefaultWithOptions(options DefaultOptions) Differ {
	return defaultDiffer{options: options}
}

type defaultDiffer struct {
	options DefaultOptions
}

func (d defaultDiffer) Diff(ctx context.Context, oldContent, newContent []byte, options Options) (Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if options.Algorithm != Default && options.Algorithm != Myers {
		return nil, fmt.Errorf("%w: go-diff algorithm %d", ErrUnsupportedOption, options.Algorithm)
	}
	if options.Whitespace != 0 {
		return nil, fmt.Errorf("%w: go-diff whitespace %d", ErrUnsupportedOption, options.Whitespace)
	}
	if options.IndentHeuristic {
		return nil, fmt.Errorf("%w: go-diff indent heuristic", ErrUnsupportedOption)
	}
	dmp := diffmatchpatch.New()
	dmp.DiffTimeout = time.Hour
	a, b, _ := dmp.DiffLinesToRunes(string(oldContent), string(newContent))
	script := dmp.DiffMainRunes(a, b, false)
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	r := &defaultResult{old: oldContent, new: newContent, options: d.options}
	oldLine, newLine := 0, 0
	var pending Edit
	flush := func() {
		if pending.Before.Start != pending.Before.End || pending.After.Start != pending.After.End {
			r.edits = append(r.edits, pending)
			pending = Edit{}
		}
	}
	for _, part := range script {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// Each encoded rune represents one complete input record.
		count := utf8.RuneCountInString(part.Text)
		if part.Type == diffmatchpatch.DiffEqual {
			flush()
			oldLine += count
			newLine += count
			continue
		}
		if pending.Before.Start == pending.Before.End && pending.After.Start == pending.After.End {
			pending = Edit{Before: LineRange{oldLine, oldLine}, After: LineRange{newLine, newLine}}
		}
		switch part.Type {
		case diffmatchpatch.DiffDelete:
			pending.Before.End += count
			oldLine += count
		case diffmatchpatch.DiffInsert:
			pending.After.End += count
			newLine += count
		}
	}
	flush()
	return r, nil
}

type defaultResult struct {
	old, new []byte
	edits    []Edit
	options  DefaultOptions
}

func (r *defaultResult) Edits() iter.Seq[Edit] {
	return slices.Values(r.edits)
}

func (r *defaultResult) Hunks(ctx context.Context, options HunkOptions) iter.Seq2[Hunk, error] {
	return func(yield func(Hunk, error) bool) {
		if err := ctx.Err(); err != nil {
			yield(Hunk{}, err)
			return
		}
		if options.Context < 0 || options.InterHunkContext < 0 {
			yield(Hunk{}, errors.New("diff: negative context length"))
			return
		}
		switch options.Section {
		case SectionDefault, SectionNone, SectionFunction:
		default:
			yield(Hunk{}, fmt.Errorf("%w: go-diff section mode %d", ErrUnsupportedOption, options.Section))
			return
		}
		if len(r.edits) == 0 {
			return
		}
		oldOffsets, newOffsets := recordOffsets(r.old), recordOffsets(r.new)
		var lines []Line
		var section string
		sectionBoundary := 0
		for first := 0; first < len(r.edits); {
			if err := ctx.Err(); err != nil {
				yield(Hunk{}, err)
				return
			}
			last := first
			for last+1 < len(r.edits) {
				if err := ctx.Err(); err != nil {
					yield(Hunk{}, err)
					return
				}
				gap := r.edits[last+1].Before.Start - r.edits[last].Before.End
				// Subtraction avoids overflow for very large context settings.
				if gap > options.Context && gap-options.Context > options.Context &&
					gap-options.Context-options.Context > options.InterHunkContext {
					break
				}
				last++
			}
			start, end := r.edits[first], r.edits[last]
			before := min(options.Context, start.Before.Start, start.After.Start)
			after := min(options.Context, len(oldOffsets)-1-end.Before.End, len(newOffsets)-1-end.After.End)
			h := Hunk{
				Before: LineRange{start.Before.Start - before, end.Before.End + after},
				After:  LineRange{start.After.Start - before, end.After.End + after},
			}
			var err error
			if options.Section != SectionNone {
				h.Section, err = r.sectionName(ctx, oldOffsets, h.Before.Start, sectionBoundary, section)
				if err != nil {
					yield(Hunk{}, err)
					return
				}
				section, sectionBoundary = h.Section, h.Before.Start
			}
			lineCount := h.Before.End - h.Before.Start
			for _, edit := range r.edits[first : last+1] {
				lineCount += edit.After.End - edit.After.Start
			}
			lines = slices.Grow(lines[:0], lineCount)
			appendLines := func(data []byte, offsets []int, begin, end int, op Operation) error {
				for i := begin; i < end; i++ {
					if err := ctx.Err(); err != nil {
						return err
					}
					lines = append(lines, Line{Content: data[offsets[i]:offsets[i+1]], Operation: op})
				}
				return nil
			}
			pos := h.Before.Start
			for _, edit := range r.edits[first : last+1] {
				if err = appendLines(r.old, oldOffsets, pos, edit.Before.Start, Equal); err == nil {
					err = appendLines(r.old, oldOffsets, edit.Before.Start, edit.Before.End, Delete)
				}
				if err == nil {
					err = appendLines(r.new, newOffsets, edit.After.Start, edit.After.End, Insert)
				}
				if err != nil {
					yield(Hunk{}, err)
					return
				}
				pos = edit.Before.End
			}
			if err := appendLines(r.old, oldOffsets, pos, h.Before.End, Equal); err != nil {
				yield(Hunk{}, err)
				return
			}
			h.Lines = lines
			if !yield(h, nil) {
				return
			}
			first = last + 1
		}
		if err := ctx.Err(); err != nil {
			yield(Hunk{}, err)
		}
	}
}

func recordOffsets(data []byte) []int {
	count := bytes.Count(data, []byte{'\n'})
	offsets := make([]int, 1, count+2)
	// Short records favor a scalar scan over one search call per newline.
	if count > len(data)/16 {
		for i, c := range data {
			if c == '\n' {
				offsets = append(offsets, i+1)
			}
		}
	} else {
		for start := 0; start < len(data); {
			index := bytes.IndexByte(data[start:], '\n')
			if index < 0 {
				break
			}
			start += index + 1
			offsets = append(offsets, start)
		}
	}
	if len(data) > 0 && data[len(data)-1] != '\n' {
		offsets = append(offsets, len(data))
	}
	return offsets
}

func (r *defaultResult) sectionName(ctx context.Context, offsets []int, start, boundary int, previous string) (string, error) {
	for i := start - 1; i >= boundary; i-- {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		line := r.old[offsets[i]:offsets[i+1]]
		if r.options.FindSection != nil {
			name, ok := r.options.FindSection(line)
			if err := ctx.Err(); err != nil {
				return "", err
			}
			if ok {
				return name[:min(len(name), 80)], nil
			}
			continue
		}
		c := line[0]
		if c == '_' || c == '$' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' {
			return string(bytes.TrimRight(line[:min(len(line), 80)], " \t\r\n\v\f")), nil
		}
	}
	return previous, nil
}
