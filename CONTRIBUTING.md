# Contributing

## Setup

Tool versions live in `mise.toml`, except Go's, which mise reads from the
`toolchain` line in `go.mod`. The tasks, the git hooks and CI all run those
binaries through mise, so no other file pins a version. Install the tools, then
the git hook:

```bash
mise install
mise exec -- prek install -f
```

`-f` replaces a hook written by an older prek or by pre-commit. The hook calls
each tool through `mise exec --`, so it needs `mise` on `PATH`, not an activated
shell. For your own commands, the tools are on `PATH` only while mise is active
in your shell (`mise activate`, or mise's shims directory on `PATH`); without
that, prefix them with `mise exec --`.

Tasks live in `.mise/tasks/`. `mise tasks ls` lists them; `mise run <task>`
runs one from anywhere in the repository.

## Before opening a pull request

| Command | What it checks | Runs in CI |
| --- | --- | --- |
| `mise run lint` | every git hook on all files: golangci-lint, rumdl, shellcheck, jactionlint and the formatters | yes, `Lint` job |
| `mise run test` | `go test -race ./...` | yes |
| `mise run conditions` | every condition evaluated both true and false | yes |
| `mise run vuln` | govulncheck against the linked modules | yes |

`mise run lint` rewrites files: the formatters, and golangci-lint through
`issues.fix: true` in `.golangci.yml`, apply their changes in place. In CI a
rewritten file fails the job, and golangci-lint runs with `--fix=false` and only
reports. `mise run test` uses the race detector, which needs a C compiler.

`mise run conditions` is the coverage gate. Statement coverage is not enough
here: a compound condition such as `a && b` counts as covered after one
evaluation. A new branch needs tests that drive each of its conditions both
ways; the task names any condition that has not been.

## Changing dependencies

After any change to `go.mod`, regenerate the license notices that ship with
every release and commit the result:

```bash
mise run notices
```

CI fails when `THIRD_PARTY_NOTICES.md` does not match the module set.

After changing a version in `mise.toml`, or the `toolchain` line in `go.mod`,
run `mise lock` and commit `mise.lock` with it. CI installs with `--locked` and
fails on a version the lockfile does not list. Keep a `toolchain goX.Y.Z` line
in `go.mod`: mise reads it as Go's exact version. Without it, mise falls back to
the `go` directive only when that carries a patch level (`go X.Y.Z`). On
Renovate's branches, the `Renovate artifacts` workflow regenerates both files.

## Commit messages

Use [Conventional Commits](https://www.conventionalcommits.org/):
`fix: …`, `feat: …`, `refactor: …`, with an optional scope such as
`fix(config): …`. GoReleaser groups the release notes by these types and drops
`docs`, `test` and `chore` commits from them, so a behaviour change typed as
`chore` or `refactor` never reaches the changelog's fixes and features. Mark a
breaking change with `!` (`feat!: …`).

## Pull requests

`main` accepts changes only through pull requests with a linear history. The
`PR Lint` check runs MegaLinter's Prettier checks for YAML and JSON, and a
dependency review. The `Test` workflow's `Test` job runs the tests, `conditions`
and `vuln`, verifies the notices, and builds every release target; its `Lint`
job runs every git hook.

## Releasing

```bash
mise run snapshot # optional: build an unsigned release into dist/
mise run release
```

`mise run release` tags the next version and pushes the tag; the `Release`
workflow then builds, signs and publishes it. The task stops unless `main` is
clean and the same commit as `origin/main`, and it tags that commit: if HEAD
moves while svu picks the version, it stops instead.

[svu](https://github.com/caarlos0/svu) picks the version from the commits since
the last tag: `fix:` bumps the patch, `feat:` the minor, and a breaking change
(`feat!:`, `BREAKING CHANGE:`) the major. When no commit warrants a release, svu
returns the current tag and the task stops with "already exists".

A major version comes only from a commit marked breaking by hand: the shared
Renovate preset marks no update breaking, including dependency majors, and its
`test/check-commit-messages.mjs` fails on a `!` prefix. Go ignores a `v2` tag
unless the module path ends in `/v2`, so the task stops when svu picks a major
version the path does not match, and lists the commits marked breaking. Move the
module path, or push the right tag by hand.
