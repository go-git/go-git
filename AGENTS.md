# AGENTS.md

This file provides guidance for AI agents and tools working inside the
go-git repository. It complements [AI_POLICY.md](AI_POLICY.md), which
governs human accountability expectations. Everything here is designed to
help an AI agent produce contributions that meet the project's quality bar
on the first attempt.

## Project Overview

go-git is a highly-capable Git implementation in pure Go. It exposes both
plumbing (low-level) and porcelain (high-level) APIs and is used in
production by a wide range of tools and services.

Key properties that must never regress:

- **Correctness** — behaviour must match the reference `git` implementation.
- **Compatibility** — public APIs evolve carefully; breaking changes require
  an RFC and target `main` (v6) only.
- **Testability** — every behavioural change needs tests.

## Repository Layout

```
plumbing/           # Low-level Git primitives
  format/           #   Object/pack/config format parsers
  object/           #   Git object types (commit, tree, blob, tag)
  protocol/         #   Git wire protocol
  transport/        #   Transport implementations (HTTP, SSH, git://)
  storer/           #   Storage interfaces
storage/
  filesystem/       # On-disk storage backend
  memory/           # In-memory storage backend
config/             # Git configuration types
internal/           # Internal helpers (not part of the public API)
_examples/          # Runnable usage examples
rfcs/               # RFCs for major changes
```

## Branches

| Branch          | Purpose                                      |
|-----------------|----------------------------------------------|
| `main`          | Active development — targets v6              |
| `releases/v5.x` | Maintenance — bug fixes and CVE patches only |

All new features and non-critical fixes target `main`. Backports to
`releases/v5.x` must be motivated by a bug or security issue, and agreed with a maintainer.

## Code Conventions

- **Go version**: stay within the range declared in `go.mod`.
- **Formatting and linting**: no warnings from `golangci-lint` (config: `.golangci.yaml`), which includes formatting checks.
- **Style**: idiomatic Go — no unnecessary abstractions, no premature
  generalization, no helper functions used only once.
- **Error handling**: return errors; do not panic in library code.
- **No global state**: the library strives to be safe to use from multiple
  goroutines via separate instances, all new code should aim to align with that goal.

## Commit Message Format

```
<package>: <subpackage>, <Summary>

<body>

[Fixes #<issue-number>]

<trailers>
```

Examples of title lines:

```
plumbing: transport, Add HTTP/2 support
storage: filesystem, Fix config.worktree overlay for linked worktrees
```

- The title names the package and subpackage that changed, followed by
  a capitalised, imperative summary without a trailing period. Keep it
  around 50 characters where the prefix allows.
- A blank line MUST separate the title from the body.
- Wrap the body at 72 characters.
- Reference issues in the body, not the title. When the change closes
  an issue, end the body with `Fixes #<issue-number>`.
- A blank line separates the body from trailers.

### Writing a Good Commit Message

A commit message is read by reviewers today and by whoever runs
`git blame` years from now. The diff already shows *what* changed; the
message should explain *why*.

- Start with the problem or the benefit: what was wrong, missing or
  costly, and in which situation it shows up.
- Then describe how the change addresses it, at the level of approach
  rather than a line-by-line restatement of the diff.
- State behaviour changes and compatibility consequences plainly,
  including who is affected.
- When the change follows upstream Git behaviour, say so and reference
  the Git documentation it relies on, or the Git source location when no
  documentation covers it.
- Write plain, concise prose in short paragraphs. Avoid filler such as
  "This commit ...". Use bullets only for genuinely parallel items.
- Put code identifiers, flags, file paths and commands in backticks.
- Only make claims that have been verified. If a later commit in the same
  pull request makes an earlier message untrue, fix that message before
  the pull request is merged.

### AI-Assisted Commits

All commits produced with AI assistance MUST include an `Assisted-by`
trailer naming the tool and, where known, the model, without an email
address:

```
plumbing: object, Fix delta offset decoding for large pack files

Pack offsets of 2 GiB or more are kept in the idx's 64-bit offset
table, with the 32-bit entry holding an index into it and its MSB
set. The decoder read that entry as the offset itself, so objects
past 2 GiB in a pack resolved to the wrong location.

Follow the index into the 64-bit table when the MSB is set, as Git
does when reading large offsets from the idx.

Assisted-by: Claude Sonnet 4.6
```

Adjust the name to match the tool and model actually used, or name only
the tool when the model is not known (e.g. `Assisted-by: GitHub Copilot`).

## Git Behaviour Compliance

go-git tracks the reference `git` implementation. Before proposing any
change that affects Git semantics:

1. Verify the expected behaviour by running `git` locally.
2. Link to the behavioural references in the PR description: protocol
   or format spec, man page, technical documentation, or an upstream
   source location when nothing else covers it.
3. Add a test that would fail without the fix and passes with it.

AI tools frequently produce plausible-looking but subtly incorrect Git
semantics. Do not trust generated logic for protocol, pack format, or
ref handling without cross-checking against the spec or reference
implementation.

## Testing

- Bug fixes require a regression test that fails on `main` before the fix.
- New features require unit tests and, where applicable, integration tests.
- Use the in-memory filesystem (`fixtures.WithMemFS()`) for fast,
  hermetic tests; use real on-disk fixtures only when necessary.
- Tests that do not actually exercise the changed behaviour may be
  rejected during review, or deprioritised.
- **Prefer legible test code over comments.** Use descriptive names so
  that the flow of a test is self-evident. Reserve comments for genuine
  Git domain insight that cannot be expressed in code — never for narrating
  what the code obviously does (e.g. `// Create repository`).

### Running Tests

```bash
# All tests
make test

# Single package
go test ./plumbing/...

# With race detector
go test -race ./...
```

The `plumbing/transport/git` tests require a local `git daemon` and will
fail in environments without one — this is a known infrastructure
limitation and is not a signal that other changes are broken.

## Pull Requests

- Open an Issue before a PR for any non-trivial change.
- For substantial API or architectural changes, follow the
  [RFC process](rfcs/README.md) before writing code.
- One focused PR is better than a large omnibus change.
- The PR description must explain the _why_, not just the _what_.
- If AI assisted in producing the contribution, say so in the PR
  description (see [AI_POLICY.md](AI_POLICY.md)).

## Licensing

go-git is Apache-2.0. Upstream Git is GPL-2.0-only unless a file is
explicitly licensed otherwise, so its code cannot be used. Implement Git
behaviour independently. The full rules are in
[Licensing and Provenance](CONTRIBUTING.md#licensing-and-provenance).

- Work from specifications, Git's documentation and black-box tests
  against the `git` executable. Do not load Git's implementation files
  into context unless the behaviour cannot be established otherwise.
- Never port, translate or disguise incompatibly licensed code (Git,
  libgit2), and never ask a sub-agent or tool to do so.
- Do not translate Git's `t/` shell tests or copy Git's documentation.
  Expected values obtained by running `git`, such as object IDs, encoded
  objects and protocol responses, are fine as long as they do not
  reproduce incompatibly licensed material.
- Reuse permissively licensed code only after checking the license of
  each file, keep its required notices, and record its origin, version,
  license and modifications in the PR. Check the license of any new or
  updated dependency.
- If a task asks for a port or translation, say so and implement from
  functional requirements instead.
- If upstream implementation code is in your context, do not implement
  the corresponding change in that context. Write a behavioural
  specification instead, covering inputs, outputs, constraints and edge
  cases without implementation details, and implement from it in a
  fresh context.

| Unacceptable instruction                                         | Acceptable instruction                                                                       |
|------------------------------------------------------------------|----------------------------------------------------------------------------------------------|
| Port Git's `upload-pack.c` to Go.                                | Implement upload-pack behaviour from the protocol specification and interoperability tests.  |
| Translate Git's delta resolution function into idiomatic Go.     | Implement delta resolution from the pack format specification.                              |
| Convert Git's `tXXXX` shell tests into Go tests.                 | Write original compatibility tests covering the documented behaviour.                        |
| Apply the equivalent of this upstream patch to go-git.           | Establish the behaviour change in the upstream release and address it independently.         |
| Rewrite this C function so it looks different.                   | Describe the functional requirements and design a solution using go-git abstractions.        |

## What AI Agents Should Not Do

- **Do not** submit changes that cannot be explained line-by-line.
- **Do not** port or translate code from Git or other incompatibly
  licensed projects.
- **Do not** add features not present in the reference `git` implementation.
- **Do not** modify `releases/v5.x` unless the change is a bug fix or CVE
  patch that was first applied to `main`.
- **Do not** introduce global state, `init()` side effects, or `panic` in
  library code.
- **Do not** open multiple PRs in rapid succession.
- **Do not** apply review feedback by re-running the prompt — understand the
  feedback and respond to it directly.
