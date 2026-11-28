# Optional go-xdiff adapter

This separate Go module adapts `github.com/go-git/go-xdiff` to
`github.com/go-git/go-git/v6/plumbing/diff`.
Its module path is `github.com/go-git/go-git/x/diff/xdiff`.
The root module does not depend on this adapter.

Register this backend before the first patch or blame operation.
Pass `xdiff.Options` to select backend-specific rules and default section behavior.
The constructor signature is `func New(options *Options) diff.Differ`.
For example:

```go
import (
    "github.com/go-git/go-git/v6/plumbing/diff"
    "github.com/go-git/go-git/v6/x/plugin"
    "github.com/go-git/go-git/x/diff/xdiff"
)

// In application setup, before the first diff operation:
if err := plugin.Register(plugin.Differ(), func() diff.Differ {
    return xdiff.New(&xdiff.Options{FunctionContext: true})
}); err != nil {
    panic(err)
}
```

The registry freezes this entry on its first use.
Import does not register this backend.
Set `FunctionNames: true` to add section headings.
Set `FindFunc` to supply a custom function finder.
Nil `FindFunc` uses native ASCII detection.
The example tests show backend selection and a custom section heading.

Zero comparison options select Myers with `IndentHeuristic: false`.
Pass `diff.Options{IndentHeuristic: true}` to enable that heuristic.
The request controls the heuristic exactly, including an explicit false value.
Use `diff.Options.Algorithm` to select Default, Myers, Minimal, Patience, or Histogram.
Default selects native Myers; Minimal selects Myers with minimal mode.
Use `diff.Options.Whitespace` for the neutral whitespace flags.
Unknown algorithms and whitespace flags return errors that wrap `diff.ErrUnsupportedOption`.
Nil options disable function names and full function context.
The constructor copies the options and both slices, `Anchors` and `IgnoreRegex`.
It does not modify caller options.
Regexp pointers remain shared; do not modify those expressions.
Use neutral `diff.HunkOptions` to control context lengths.
Its `Section` field overrides the backend policy for each render:

- `SectionDefault` retains `FunctionNames` and `FunctionContext`.
- `SectionNone` disables both function options.
- `SectionFunction` enables names without whole-function context.
- `SectionWholeFunction` enables names and whole-function context.

An unknown section mode yields one error that wraps `diff.ErrUnsupportedOption`, without hunks.
Context cancellation takes precedence over unsupported options.
Pass comparison options through `object.PatchOptions{Diff: options}` or `git.BlameOptions{Diff: options}`.
For example, call `oldCommit.Patch(newCommit, &object.PatchOptions{Diff: options})`
or `git.Blame(commit, path, &git.BlameOptions{Diff: options})`.
The global registration selects the backend for both operations.
The runnable examples show global selection, whitespace rules, and section overrides.
Run the examples:

```sh
GOPRIVATE=github.com/go-git/go-xdiff go test -run ExampleNew -v .
```

The backend retains input bytes.
Do not modify them while you use the result.
Hunk lines contain borrowed input records with their original newlines.
The neutral encoder, not this adapter, adds missing-newline notices.

## Independent iterators

`Result.Edits()` returns reusable raw edits with zero-based, half-open ranges.
Comparison completes during `Diff`, so raw iteration cannot fail.
`Result.Hunks(ctx, diff.HunkOptions{})` returns reusable display hunks and errors.
Hunks contain their lines and an optional `Section` heading.
An error appears once with an empty hunk, then iteration stops.
Break the range loop to stop work immediately.
Both iterators run synchronously, without background work.

The adapter retains the native result and converts one complete hunk at a time.
Native code owns context grouping and function heuristics.
The adapter does not buffer the complete output.
Hunk lines remain borrowed until the next iteration.
Copy the lines and their content before retention.

## Raw changes and output filters

Native `IgnoreBlankLines` and `IgnoreRegex` options suppress matching output hunks.
They do not remove raw changes from `Edits`.
`Patch.Stats` and blame use those raw changes.
Thus, statistics can count lines that filtered output does not show.
If filters suppress all content changes, the encoder emits no content or content headers.
File metadata, such as a rename or mode change, can still appear.

## License considerations

The `go-xdiff` dependency is licensed under LGPL-2.1-or-later.
Review its LICENSE and NOTICE files before use or distribution.
Module isolation is not a license exemption.
Your use or distribution can create license obligations, including notice
and source requirements.
Get qualified legal advice for your application; this document does not
give legal certainty.

## Local development

The module replaces the root dependency with `../../..` for local tests.
No workspace file is required.
Run these commands from this directory:

```sh
GOPRIVATE=github.com/go-git/go-xdiff go mod tidy
GOPRIVATE=github.com/go-git/go-xdiff go test -race ./...
```

The integration test compares repeated-brace attribution with native Git.
It skips that comparison when Git is not available.
The Spinnaker fixture test checks all 421 lines with the original expected hashes.
See [Git's blame documentation](https://git-scm.com/docs/git-blame)
and [function context documentation](https://git-scm.com/docs/diff-context-options).

Benchmarks compare native calls with adapter calls on the same small input:

```sh
GOPRIVATE=github.com/go-git/go-xdiff go test -run '^$' -bench . -benchmem
```
