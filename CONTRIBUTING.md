# Contributing to Buzzsaw

Thanks for helping cut CI minutes.

## Workflow

1. Fork or branch from `main`. Never commit directly to `main`.
2. Keep pull requests small and focused. Titles start with an emoji: feature, bug fix, docs, proposal, breaking, other. The table below maps each category to its emoji.
3. Sign every commit with the Developer Certificate of Origin: `git commit -s`.
4. Run `make check` (build, gofmt, vet, duplication check, tests) before pushing.
5. Add table-driven tests for new behavior. Use golden files under `testdata/` for output formats, and fake the GitHub client rather than calling the network.

## PR title emoji

The title's leading emoji names the change's category. Use the emoji for
the category the pull request belongs to:

| Category | Emoji |
| --- | --- |
| feature | ✨ sparkles |
| bug fix | 🐛 bug |
| docs | 📖 book |
| proposal | 📝 memo |
| breaking | ⚠️ warning |
| other | 🌱 seedling |

Any other leading emoji (for example ♻️ for a pure refactor) signals
`other`. This table is this repository's own convention; no CI check
enforces it. The unstick profiles do not take their text from here: the
`hive` profile lists the emojis hive's `PR Type` gate accepts (a leading
📝 fails that gate, which asks for 📖 on proposals), and the `default`
profile defers to the target repository's own convention.

## Conventions

- Go 1.24, standard library first.
- No magic numbers: name constants, and make tunables flags or environment variables with defaults.
- Estimates must be labeled `estimate` and measurements `measured` in all output.
- Do not use em or en dashes in code, docs or commit messages.

## Changelog fragments

Every user-visible change ships a changelog fragment: one Markdown file per
change under `changelog.d/` at the repository root, named
`<category>-<slug>.md`. The categories in use are `added`, `changed` and
`fixed`; pick the one that matches the change, and keep the slug short and
descriptive (`fixed-memo-cache-cap.md`).

The fragment body is prose, wrapped to the same width as the rest of the
documentation: say what changed and why an operator cares, following the
style of the existing fragments. Docs-only changes need no fragment.

Fragments are consumed at release time: `make changelog VERSION=vX.Y.Z`
folds every fragment into `docs/release-notes-vX.Y.md` (a patch release
gets its own `docs/release-notes-vX.Y.Z.md`) and deletes the consumed
files, and `make lint` fails when a fragment is misnamed, empty, or still
present from before the latest `v*` tag. The full procedure, including
what a `v*` tag triggers, is in [`docs/release.md`](docs/release.md).

## OpenAPI document

`docs/openapi.json` is generated, not hand-written: the server merges the
hand-written `docs/openapi.base.json` with `docs/recommendation-schema.json`
(`internal/server.Spec()`), serves the merged document at `GET /openapi.json`,
and `buzzsaw serve --print-openapi` prints it without starting a server.

`TestOpenAPIGolden` in `internal/server` compares the checked-in file against
the generated document on every test run, so `make test` and CI fail when a PR
edits either source file without regenerating the output. Regenerate it with
`UPDATE_GOLDEN=1 go test ./internal/server` and commit the updated
`docs/openapi.json` as part of the same change.

## Duplication check

`make lint` runs the pinned `dupl` tool on Go files, including tests, with a
30 AST token threshold. It reports new matches with their file and line ranges.
`.dupl-baseline` records existing matches by file path and source hash so
unrelated line shifts do not invalidate them.

When removing an existing duplicate, run `go run ./tools/checkdupl -print-baseline`
and remove the obsolete entries from `.dupl-baseline`. Fix any newly reported
matches by sharing the implementation where appropriate. Review baseline changes
alongside the source to make sure they only remove obsolete entries.

## Coverage floor

CI fails a pull request whose total statement coverage, measured from the
`coverage.out` profile the test step produces, drops below the floor
recorded in [`.coverage-floor`](.coverage-floor). The gate is
`go run ./tools/checkcoverage -profile coverage.out`; run it locally the
same way after `go test -coverprofile=coverage.out ./...`. Raise the floor
in the same pull request that raises coverage, and never lower it.

## Conduct

This project follows the [Code of Conduct](CODE_OF_CONDUCT.md).
