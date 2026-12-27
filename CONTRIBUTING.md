# Contributing to sshdeck-core

Thanks for helping! Bug reports, ideas, translations and pull requests are all
welcome. For larger changes, open an issue first so we can agree on the
approach before you spend time on it.

## Getting started

You need Go 1.26 or newer, bash and a C compiler for the race detector.

```sh
git clone https://github.com/holdemlab/sshdeck-core
cd sshdeck-core
make check    # what CI runs on a pull request
```

`make help` lists all tasks. The first `make lint` builds the pinned
golangci-lint into `bin/`. The tests need no network and never touch your own
`~/.ssh` or `~/.config`.

## Files shared with sshdeck

Part of this module is kept byte for byte identical to
[sshdeck](https://github.com/holdemlab/sshdeck) at `9c48b58` (v0.5.1 and a test
fix), apart from the import paths.
[testdata/provenance/verbatim.sha256](testdata/provenance/verbatim.sha256)
lists those files, and `TestProvenance` fails if one of them changes. Send a
change to such a file to sshdeck first; it comes here with the next sync.

## Guidelines

- **Tests.** New behaviour comes with tests, and a bug fix with a test that
  fails without it. Connection code is tested against `sshtest`, a real SSH
  server inside the test. Wait for a condition with a deadline, not with a
  fixed sleep.
- **API.** Every exported name has a doc comment. Keep the exported surface
  small: what is exported has to be supported.
- **No user interface.** The library imports no UI toolkit, and the caller
  chooses every file path. `internal/repocheck` checks the imports, and the
  paths in `session`.
- **Dependencies.** Prefer the standard library. A new dependency needs a
  reason in the pull request.
- **Messages** are written in English and wrapped in `i18n.T`; the Ukrainian
  translation goes into `i18n/uk.go`. A new message in `session` is also added
  to the list in `internal/repocheck`.
- **Security.** Passwords and passphrases never reach the disk or logs. Host
  keys are never accepted without asking. When in doubt, ask in the issue.

## Commits and pull requests

Small, focused pull requests are easiest to review. Pull requests are
squash-merged, so **the pull request title becomes the commit message**, and it
decides the next version. Write it in the
[Conventional Commits](https://www.conventionalcommits.org) form:

| Title | Release after the merge |
|---|---|
| `feat!: …`, `fix(session)!: …`, or a `BREAKING CHANGE:` footer | major |
| `feat: …` | minor |
| `fix: …`, `perf: …`, `revert: …` | patch |
| `docs`, `style`, `refactor`, `test`, `chore`, `ci`, `build`, or no type | none |

A scope is the package: `fix(tunnel): …`.

A change is **breaking** if code that compiles against the last release may
stop compiling or behave differently: a removed or changed exported name, a new
method in an exported interface, a changed file format of `config`. Mark it
with `!` and describe it in a `BREAKING CHANGE:` footer.

Before 1.0 a breaking change would release v1.0.0, so agree on it in an issue
first. From v2 on, Go also needs the new major version in the module path
(`…/sshdeck-core/v2`): change `go.mod` and the imports in the same pull
request.

## CI and releases

`.github/workflows/ci.yml` runs on every pull request and every push to
`master`:

| Job | What |
|---|---|
| `lint` | `make lint`: gofmt, vet, tidy, golangci-lint |
| `test` | `make test` with the race detector: Linux with the oldest supported and the newest Go (macOS is off for now: no free runners) |
| `cross` | `make cross`: builds for Android, Linux and macOS, and a separate module that uses the library |
| `vuln` | `make vuln`: govulncheck |
| `release` | only on `master`, after all the others |

`release` runs `scripts/auto-tag.sh`. It picks the next version from the
commits since the last tag and creates the tag and the GitHub release. Without
any tag yet it releases v0.1.0. A released version cannot be taken back: the Go
module proxy keeps it.

## License

By contributing, you agree that your contributions are licensed under the
[MIT License](LICENSE).
