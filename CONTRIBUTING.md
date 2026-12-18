# Contributing Guidelines

The go-git project is [Apache 2.0 licensed](LICENSE) and accepts
contributions via GitHub pull requests. This document outlines some of the
conventions on development workflow, commit message formatting, contact points,
and other resources to make it easier to get your contribution accepted.

## Support Channels

The official support channels for users are:

- [StackOverflow go-git tag] for user questions.
- GitHub [Issues]* for bug reports and feature requests.

*Before opening a new issue or submitting a new pull request, it's helpful to
search the project - it's likely that another user has already reported the
issue you're facing, or it's a known issue that we're already aware of.

In addition to the channels above, contributors are also able to join the go-git [discord server].

## Licensing and Provenance

go-git is Apache-2.0 licensed. Upstream Git is GPL-2.0-only unless a file
is explicitly licensed otherwise, and its GPL code cannot be included in
go-git. The goal is behavioural compatibility through independent
implementation.

- Establish behaviour from specifications, Git's documentation and by
  running `git`. Read Git's source only when nothing else answers the
  question.
- Do not copy, port or translate code from Git or other incompatibly
  licensed projects, including libgit2, whose linking exception does not
  cover copying source. Renaming, restructuring or rewriting in another
  language does not change that.
- Git's documentation and its `t/` test suite are GPL-2.0 too. Write your
  own prose and tests. Values obtained by running `git`, such as object
  IDs, encoded objects and protocol responses, may be used as expected
  results, as long as the captured output does not reproduce incompatibly
  licensed material, such as Git's own sources shown through `git show`.
- Code from permissively licensed sources (for example the Go standard
  library, JGit, or the BSD-licensed files in Git's `reftable/`) may be
  reused if its license is compatible with Apache-2.0 and all of its
  conditions are met. Check the license of each file you reuse, not just
  the project or directory, and keep the required copyright, license and
  NOTICE text. When the source is Apache-2.0, also mark the files you
  modify, as its section 4 requires.
- When reusing third-party material, state in the PR its origin, version
  or commit, license, and what you changed.
- Check the license of every new or bumped dependency.
- Cite the references you relied on in the PR. Citing an upstream source
  location is fine, pasting upstream code is not.
- If you are unsure, ask before submitting.

## AI-Assisted Contributions

If you use AI tools as part of your contribution workflow, please read the
[AI Contribution Policy](AI_POLICY.md) before opening a PR.

## Sustainability

The majority of the work on go-git comes from **individual contributors** volunteering
their own time. This limits the amount of capacity available for activities like backporting
bug fixes and security patches (including CVE-related dependency bumps) to `v5`, triaging issues, and expanding test coverage.

If your company relies on go-git, please consider contributing engineering hours to
help sustain the project. Some high-impact areas where help is especially welcome:

- **Testing** — expanding integration and regression test suites, especially tests that verify alignment with upstream git behaviour.
- **Reviewing PRs** — testing implementations locally and providing constructive feedback.
- **Backporting** — porting eligible bug fixes and CVE-related dependency bumps from `v6` back to the `v5` branch, in line with the documented branch policy.
- **Documentation** — improving examples, compatibility docs, and migration guides.
- **Issue triage** — reproducing bug reports and labelling issues.

Please reach out via [discord server] in case you want to support with any of the above.

## How to Contribute

### RFC Process for Major Changes

For substantial changes to go-git's public APIs, architecture, process, or functionality, please consider using our [RFC (Request for Comments) process](rfcs/README.md). This includes:

- New public APIs or significant changes to existing APIs
- Changes to storage interfaces or backends
- New plumbing or porcelain operations
- The processes around merging PRs or releasing changes
- Changes that would require migration guides for users

The RFC process helps ensure that major changes are well-designed and have community consensus before implementation begins.

### Pull Requests

Pull Requests (PRs) are the main and exclusive way to contribute to the official go-git project.
In order for a PR to be accepted it needs to pass a list of requirements:

- You should be able to run the same operation using `git`. We don't accept features that are not implemented in the official git implementation.
- The expected behavior must match the [official git implementation].
- The actual behavior must be correctly explained with natural language and providing a minimum working example in Go that reproduces it.
- All PRs must be written in idiomatic Go and pass [golangci-lint] with no warnings (this includes formatting checks).
- They should in general include tests, and those shall pass.
- If the PR is a bug fix, it has to include tests that cover the regression.
- If the PR is a new feature, it has to come with a suite of unit tests that cover the new functionality.
- In any case, all the PRs have to pass the personal evaluation of at least one of the maintainers of go-git.

## Code Review Checklist

When reviewing code (whether you're a human reviewer or using AI tools to assist), please verify:

### Resource Management

- **Repository cleanup**: All `Repository` instances must have `defer func() { _ = repo.Close() }()` after creation.
- **Storage cleanup**: All `Storage` instances must have `defer func() { _ = storage.Close() }()` after creation, **except** when passed to repository creation functions (`Init`, `Open`, `PlainInit`, etc.) where the repository takes ownership.
- **File handles**: All file `Open()` calls must have `defer func() { _ = f.Close() }()`.

### Licensing

- **Provenance**: No code, comments or tests that look ported or translated from Git or other incompatibly licensed sources. Similar code is not proof of copying, since protocols and formats constrain implementations, so ask the author when in doubt.
- **Attribution**: Copied permissively licensed code keeps its notice, and new or bumped dependencies have compatible licenses.

For detailed review guidelines, see [.github/copilot-instructions.md](.github/copilot-instructions.md).

### Branches

The development branch is `main`, where all development takes place.
All new features and bug fixes should target it. This was formerly known
as `v6-exp` or `v6-transport`. This branch contains all the changes for
`v6` - the next major release.
From time to time this branch will contain breaking changes, as the API
for `v6` is being refined.

The `releases/v5.x` branch is the branch for changes to the `v5` version,
which is now in maintenance mode. To avoid having to divert efforts from `v6`,
we will only be accepting bug fixes or CVE related dependency bumps for the
`v5` release.

Bug fixes that also impact `main` should be fixed there first, and then backported to `v5`.

### Developer Certificate of Origin

go-git requires all commits to be signed off with a [Developer Certificate of Origin (DCO)](https://developercertificate.org/) sign-off. This is a lightweight way for contributors to certify that they wrote, or have the right to submit, the code being contributed.

The sign-off is a single line added to the end of each commit message:

```
Signed-off-by: Jane Smith <jane.smith@example.com>
```

Git makes this easy — pass `-s` (or `--signoff`) when committing:

```sh
git commit -s
```

To sign off commits you have already made:

```sh
git commit --amend --signoff --no-edit  # amend the last commit
git rebase --signoff HEAD~N             # sign off the last N commits
```

DCO sign-off is verified automatically on every pull request. PRs with unsigned commits will not be merged.

### Format of the commit message

Every commit message has a title, a body and trailers, each separated by
a blank line:

```
<package>: <subpackage>, <Summary>

<body>

[Fixes #<issue-number>]

<trailers>
```

For example:

```
plumbing: packp, Skip argument validations for unknown capabilities

Unknown capabilities were validated like known ones that take no
argument, so a server advertising one with a value, such as
`oldref=HEAD:refs/heads/v2`, made decoding the whole capability list
fail with `ErrArguments`.

Apply the argument checks to known capabilities only, and for unknown
ones reject just empty arguments.

Fixes #<issue-number>

Signed-off-by: Jane Smith <jane.smith@example.com>
```

- The title names the package and subpackage that changed, followed by
  a capitalised, imperative summary without a trailing period. Keep it
  around 50 characters where the prefix allows.
- A blank line MUST separate the title from the body.
- Wrap the body at 72 characters.
- Reference issues in the body, not the title. When the change closes
  an issue, end the body with `Fixes #<issue-number>`.
- A blank line separates the body from trailers.

### Writing a good commit message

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

[discord server]: https://discord.gg/8hrxYEVPE5
[StackOverflow go-git tag]: https://stackoverflow.com/questions/tagged/go-git
[Issues]: https://github.com/go-git/go-git/issues
[official git implementation]: https://github.com/git/git
[golangci-lint]: https://github.com/golangci/golangci-lint
