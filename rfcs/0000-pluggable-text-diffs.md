# RFC: Pluggable text diffs

## Summary

Add a line-oriented diff contract for go-git v6. Keep go-diff as the core
default. Let applications select an optional backend through the existing
plugin registry. Resolve plugins at the root or application boundary, not
inside plumbing. Backends return edits; core constructs and formats hunks.
Keep the LGPL-dependent go-xdiff adapter in `go-git/x`.

This proposal follows [the discussion] and [maintainer feedback]. It replaces
the backend-owned hunk contract proposed in [the core PR].

## Motivation

Applications need more matching algorithms without a mandatory LGPL
dependency. A shared formatter must preserve file metadata, colors, context,
section headings, and newline notices across backends.

The backend choice should normally apply to the whole application.
Algorithm and section settings can vary by file without a backend change.
Explicit injection keeps plumbing independent of the global registry and
lets tests select a backend without global state.

## Detailed design

### Backend contract

Add the following types to `plumbing/diff`:

```go
type Differ interface {
	Diff(
		ctx context.Context,
		before, after []byte,
		options Options,
	) ([]Edit, error)
}

type Options struct {
	Algorithm       Algorithm
	Whitespace      Whitespace
	IndentHeuristic IndentHeuristic
	Anchors         []string
}

type IndentHeuristic uint8

const (
	IndentDefault IndentHeuristic = iota
	IndentEnabled
	IndentDisabled
)

type LineRange struct {
	Start int
	End   int
}

type Edit struct {
	Before LineRange
	After  LineRange
}
```

Records end at LF bytes. A final record need not end with LF. Empty input has
no records. Inputs can contain arbitrary bytes; UTF-8 is not required.

Ranges use zero-based, half-open indexes. Edits are ordered and do not
overlap. At least one range in each edit is nonempty. Unchanged gaps,
including the final gap, contain the same record count on both sides.
Whitespace rules can make records equivalent without equal bytes.

The caller owns the returned edit slice. A later call must not change its
contents. Nil edits with a nil error mean no changes. Backends must not
modify inputs or options, or retain them after the call returns.

Keep the proposed algorithms `Default`, `Myers`, `Minimal`, `Patience`, and
`Histogram`. Keep the proposed whitespace flags. Unsupported requests must
return an error that wraps `ErrUnsupportedOption`. A backend must not ignore
an unsupported option or silently select another backend.

### Shared hunk construction

Core stores the source bytes and edits as ordinary data:

```go
type FileDiff struct {
	Before, After []byte
	Edits         []Edit
	Whitespace    Whitespace
	Display       DisplayOptions
}

type DisplayOptions struct {
	Section             SectionMode
	FindSection         func([]byte) (string, bool)
	IgnoreBlankLines    bool
	IgnoreMatchingLines func([]byte) bool
}

func Hunks(
	ctx context.Context,
	file FileDiff,
	options HunkOptions,
) iter.Seq2[Hunk, error]
```

`Whitespace` records the resolved comparison rules. Core needs those rules
to interpret blank-line suppression. It does not use this field to repeat
the comparison.

`HunkOptions` contains `Context`, `InterHunkContext`, and `Section`.
Zero context means zero context, not the encoder default of three lines.
Negative context lengths are invalid.

Keep the proposed `Hunk`, `Line`, and signed `Operation` types. Delete is
`-1`, Equal is `0`, and Insert is `1`. Each line includes its LF when present.
The encoder remains responsible for missing-newline notices.

Core constructs context ranges, merges nearby changes, finds sections,
expands whole functions, and applies display filters. Equal display lines
come from `After`, which matters when whitespace rules allow different
source bytes. Both source buffers remain available for deletions and
insertions.

Filters preserve raw edits. An ignored change near a visible change can
still appear in its context. Filtering must follow Git's observable grouping
behavior, rather than remove edits before context calculation or discard
only complete final hunks.

A matching callback receives one full record, including its LF when present.
It must not modify or retain the record. The callback avoids a shared API
dependency on Go regex semantics. Git driver regex compatibility requires
separate validation; accepting a Go regex does not establish that compatibility.

`SectionDefault` in render options uses the file's display policy.
`SectionDefault` in that policy means function headings without whole-function
expansion. An explicit render mode overrides the file policy. A nil finder
uses the standard heading rule: the first byte is an ASCII letter, `_`, or
`$`. Leading indentation does not qualify.

Hunk traversal is synchronous and reusable. Each traversal has independent
state and stops when the consumer stops. Hunk line slices are borrowed for
the current iteration; consumers must copy them before retention.
Invalid ranges, unsupported section modes, and cancellation yield one error,
then stop. Hunk construction must not panic on malformed external edits.

### File patch contract

Replace `FilePatch.Chunks` with the following method in
`plumbing/format/diff`:

```go
type FilePatch interface {
	IsBinary() bool
	Files() (from, to File)
	Diff() *textdiff.FileDiff
}
```

Binary patches return nil from `Diff`. Text patches return a non-nil value,
including empty files and mode-only changes. Metadata still comes from
`Files`. External implementations can supply buffers and edits without a
backend-specific result type.

The patch owns its source buffers and edit slice. Values returned by `Diff`
are read-only views, valid for the patch's lifetime. Encoding must not mutate
them. The encoder reports an error for a text patch without diff data.

Statistics count raw edits, independent of display suppression. Blame also
uses raw edits, not display hunks. These APIs do not claim to implement Git's
filtered statistics through display options.

### Operation options and per-file settings

Use the following shared configuration types:

```go
type FileOptions struct {
	Diff    Options
	Display DisplayOptions
}

type OptionsResolver func(
	ctx context.Context,
	beforePath, afterPath string,
	base FileOptions,
) (FileOptions, error)
```

Expose these fields in `object.PatchOptions`:

```go
type PatchOptions struct {
	Differ  diff.Differ
	Diff    diff.Options
	Display diff.DisplayOptions
	ForFile diff.OptionsResolver
}
```

Expose these fields in root `git.BlameOptions`:

```go
type BlameOptions struct {
	Differ  diff.Differ
	Diff    diff.Options
	ForFile diff.OptionsResolver
}
```

Nil options use normal defaults. Options and their referenced slices remain
unchanged. Internal snapshots must not share mutable configuration slices
with callbacks. Callbacks must not modify shared state or caller options.

For each text comparison, `ForFile` receives both paths and a configuration
snapshot. A missing side has an empty path. Blame supplies the paths for the
compared revisions, including renames. Resolver errors stop the operation.

The returned settings replace the base settings completely. There is no
implicit field-by-field merge. The resolver can preserve explicit operation
settings while it applies file-specific defaults. Blame ignores display
settings. A resolver cannot replace the operation's backend.

This callback supports per-file algorithms and section detection.
Automatic `.gitattributes` resolution, `diff.<driver>.algorithm`, and
`diff.<driver>.xfuncname` integration require a separate change.
That change must establish Git's precedence and path rules through
documentation and black-box tests.

### Application-wide plugin selection

Add `plugin.Differ()` with `diff.NewDefault` as its default factory.
Keep the existing registry rules: registration occurs before the first
lookup, and that lookup freezes the key.

An application normally registers one backend factory at startup. Root
operations use an explicit `Differ` when present. Otherwise, they resolve
the registered factory once per operation. They reuse that instance across
the operation's comparisons.

Plumbing never calls `plugin.Get`. It uses the injected backend, or
`diff.NewDefault()` when none is supplied. Following the signer pattern,
an explicit backend must not trigger or freeze registry lookup.

This selects one backend implementation for the application, not one shared
mutable instance. The factory should return independent instances. A backend
need not support concurrent comparisons on the same instance.
Registry errors propagate, and a nil backend is an error.

Direct `Commit.Patch`, `Tree.Patch`, `Change.Patch`, and `Changes.Patch`
calls are plumbing calls. Nil options use go-diff, not the plugin registry.
Applications that need their registered backend for these calls resolve it
at their own boundary and pass it through `PatchOptions`.
This RFC does not add a root patch wrapper.

The following excerpt shows the proposed use:

```go
if err := plugin.Register(plugin.Differ(), xdiff.New); err != nil {
	return err
}

backend, err := plugin.Get(plugin.Differ())
if err != nil {
	return err
}
patch, err := before.PatchContext(ctx, after, &object.PatchOptions{
	Differ: backend,
	Diff:   diff.Options{Algorithm: diff.Histogram},
})
if err != nil {
	return err
}

attribution, err := git.BlameContext(ctx, after, path, nil)
```

Here `xdiff` is the proposed external adapter. Root blame resolves the
registered backend without an explicit option. The excerpt assumes that
the caller checks the returned error and consumes both results.

### Defaults and error behavior

| Setting | Rule |
| --- | --- |
| Default algorithm | Myers, unless anchors select Patience |
| Explicit `Minimal` | Request a minimal Myers script |
| `IndentDefault` | Enabled, consistent with Git's default |
| Whitespace zero | Compare records exactly |
| Anchors with `Default` | Select Patience |
| Anchors with explicit Patience | Use the requested anchors |
| Anchors with another explicit algorithm | Return an unsupported-option error |
| Display filters false or nil | No suppression |
| Nil operation options | Normal defaults; no panic |
| Nil context | Return a validation error |
| Patch cancellation | Return `object.ErrCanceled` |
| Blame or encoder cancellation | Return `ctx.Err()` |

Unknown enum values and whitespace bits must return errors. No layer
substitutes `context.Background()` for a nil context supplied to a context
entry point. Non-context entry points continue to supply their own context.

The current proposed go-diff backend rejects enabled indentation.
Supporting this default therefore requires an independent implementation
of compatible behavior. Default and nil options must not fail because the
default backend lacks that support. Silently disabling it or selecting
go-xdiff as a fallback is not acceptable.

go-diff remains a Myers-based matcher with its existing time limit and
matching heuristics. It does not become an exact replacement for every Git
matching decision. Its underlying comparison cannot stop mid-call; context
checks surround that call. Unsupported algorithms and whitespace modes
remain explicit errors until implemented.

### Repository and license boundaries

Core continues to depend on go-diff. It does not import go-xdiff, contain its
adapter, or depend on an external module that imports it.

The adapter belongs in `go-git/x`, with a separately managed module.
`github.com/go-git/x/diff/xdiff` is the proposed module path. Its constructor
returns a `diff.Differ`. Shared comparison and display settings replace its
current constructor options. It returns converted edits without native hunk
emission or a retained native result.

Cut a tagged go-xdiff release before publishing the replacement adapter.
The adapter must not require a go-xdiff pseudo-version. Release selection
and publication remain separate maintainer actions.

Implement core behavior independently under Apache-2.0. Do not copy or
translate Git or go-xdiff implementation code. Record dependency licenses
and provenance under the repository's contribution rules.

### Compatibility and delivery

This proposal targets v6 only. It does not change `releases/v5.x`.
Callers must migrate from chunks to source bytes and edit ranges.
Patch and blame calls gain options; nil preserves default operation.
Remove `utils/diff` and update its callers in the API migration.

Deliver the work as separate changes:

1. Extract rename cancellation and its regressions without diff API changes.
2. Introduce the v6 API migration and shared core engine with go-diff.
3. Add root plugin integration without registry access from plumbing.
4. Publish the optional adapter in `go-git/x` after a tagged go-xdiff release.

The API change must leave a usable default implementation at every boundary.
Do not split dependent types and callers into changes that cannot compile.
Preserve the existing PR branches until replacements are ready.

Document and test these behavior changes against Git:

- Empty text files are not binary.
- Statistics include empty and mode-only text files.
- Standard section headings do not start with indentation.
- Zero-context output uses the correct empty and nonempty ranges.
- Enabled indentation affects edit boundaries where applicable.

### Verification

Use original fixed source, edit, and hunk fixtures for encoder tests.
Do not derive encoder expectations from a particular backend.
Cover malformed edits, missing final newlines, CRLF, arbitrary bytes,
section detection, whole functions, filters, and whitespace-equivalent context.
Keep fuzz coverage for the changed comparison and encoding paths.

Black-box checks with Git 2.56.0 establish these specific requirements:

- Inserting an empty LF record produces no patch with `--ignore-blank-lines`.
- Inserting a space-only record still produces a patch with that option alone.
- Adding `--ignore-all-space` suppresses that space-only insertion.
- With `--ignore-all-space`, visible context uses the new record's indentation.

These observations explain why `FileDiff` retains the resolved whitespace
rules and both source buffers. They do not establish complete algorithm or
filter compatibility.

Use table-driven tests for direct injection, plugin precedence, per-file
settings, result ownership, unsupported options, errors, and cancellation.
Keep registry tests isolated. Explicit injection tests must not require a
subprocess.

Pin nil-options behavior with explicit `require.NotPanics` tests for every
Patch/PatchContext variant and Blame/BlameContext. Test nil contexts
separately. Verify that options remain unchanged after success and failure.

Compare patch, statistics, and blame results across fixture history.
Record intentional differences instead of changing expected results without
explanation. Check display behavior against native Git with indentation
both enabled and disabled. Use independent, observable examples for
blank-line filters, matching-line filters, and per-file driver precedence.

Run the patch example and backend examples. Measure complete patch and blame
operations, including allocations, after the contract change. Do not reuse
performance claims from the previous result-based design.

An exported backend conformance suite is optional. Add one only if the
external adapter needs shared checks that do not fit ordinary fixtures.

## Drawbacks

The public API changes require caller updates. Direct plumbing calls cannot
automatically use the application plugin without explicit injection.
This limitation follows from the required dependency direction.

Core assumes more responsibility for hunk behavior. Compatible indentation,
filters, and function context require independent work and broad regression
coverage. Callback-based settings do not provide automatic attribute support.

Patch data retains both source buffers until the patch is released.
Edit slices also require stable storage. These costs need measurement;
the smaller interface alone does not establish a performance improvement.

The external adapter has separate releases and compatibility requirements.
Its license obligations remain relevant to applications that select it.

## Rationale and alternatives

Backend-owned hunks duplicate display policy and make output depend on the
selected backend. A shared edit contract gives core one place to maintain
formatting and Git-compatible display behavior.

A mandatory go-xdiff dependency would remove backend choice and cross the
intended license boundary. A nested module in this repository would still
place the adapter source in core's repository.

Registry lookup in plumbing would make low-level operations depend on global
state. Explicit injection preserves isolated tests and follows the existing
signer pattern. Application-wide registration remains the normal root path.

A backend choice for each file is not required. Per-file comparison and
display settings provide the needed variation without extra factories.
Automatic attribute integration and additional backend features can follow
without expanding the initial dependency boundary.

### References

- [Git diff options](https://git-scm.com/docs/diff-options):
  algorithms, anchors, indentation, context, sections, and filters.
- [Git attributes](https://git-scm.com/docs/gitattributes):
  diff drivers, function patterns, and per-file algorithms.
- [Git diff configuration](https://git-scm.com/docs/diff-config):
  default comparison and driver settings.
- [RFC process](README.md) and
  [licensing rules](../CONTRIBUTING.md#licensing-and-provenance).

[the discussion]: https://github.com/go-git/go-git/issues/2659
[maintainer feedback]: https://github.com/go-git/go-git/issues/2659#issuecomment-7867696092
[the core PR]: https://github.com/go-git/go-git/pull/2660
