# Contributing to Buzzsaw

Thanks for helping cut CI minutes.

## Workflow

1. Fork or branch from `main`. Never commit directly to `main`.
2. Keep pull requests small and focused. Titles start with an emoji: feature, bug fix, docs, proposal, breaking, other. The table below maps each category to its emoji.
3. Sign every commit with the Developer Certificate of Origin: `git commit -s`.
4. Run `make check` (build, gofmt, vet, duplication check, changelog fragment check, dash check, tests) before pushing.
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

- Go 1.27, standard library first.
- No magic numbers: name constants, and make tunables flags or environment variables with defaults.
- Estimates must be labeled `estimate` and measurements `measured` in all output.
- Do not use em or en dashes in code, docs or commit messages. `make lint`
  fails on one in any file git does not ignore; commit messages are not checked.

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
and remove the obsolete entries from `.dupl-baseline`. The check fails on a
baseline entry that no current match uses and prints it as
`stale baseline entry: <key>`, so a forgotten entry cannot later excuse the
same duplicate coming back. Fix any newly reported
matches by sharing the implementation where appropriate. Review baseline changes
alongside the source to make sure they only remove obsolete entries.

## Coverage floor

CI fails a pull request whose total statement coverage, measured from the
`coverage.out` profile the test step produces, drops below the floor
recorded in [`.coverage-floor`](.coverage-floor). The gate is
`go run ./tools/checkcoverage -profile coverage.out`; run it locally the
same way after `go test -coverprofile=coverage.out ./...`. Raise the floor
in the same pull request that raises coverage, and never lower it.

## CI on pull requests

CI runs on every pull request with the gates above: `make lint` (gofmt, vet,
duplication check, changelog fragment check, dash check), the tests with `-race` and the coverage floor (see
[`.github/workflows/ci.yml`](.github/workflows/ci.yml)). When a run fails,
fix the cause and push again.

A run that fails without a cause in the diff (a flaky or cut-off run) does
not need a re-push. The hive can ask GitHub to re-run only the failed jobs
of a finished, red run on the current head of an open pull request, at most
twice per run, counted by GitHub's own run attempt, so a third flake needs
a person. The request goes through the
[`ci-rerun-request.yml`](.github/workflows/ci-rerun-request.yml) workflow,
which starts only on the `hive.ci-rerun.v1` `repository_dispatch` event from
the default branch: a pull request, a comment or a label cannot start it.
Every input is checked by the pinned reusable workflow it calls in
[hivecommons/infra](https://github.com/hivecommons/infra/blob/445fd0316f4d0ac18f7897d16b0457c616ba9f1a/.github/workflows/reusable-ci-rerun-request.yml):
only the hive's App (`hivecommons-hive[bot]`) or a person with write access
may ask, the pull request must be open with the run on its current head, and
the job's own token carries only `actions: write` and
`pull-requests: read`, with no checkout and no secret.

To stop the workflow, set the repository variable `HIVE_CI_RERUN_REQUEST`
to `off`. Two more variables tune it: `HIVE_CI_RERUN_APP_LOGINS`
(comma-separated bot logins allowed to ask, default
`hivecommons-hive[bot]`) and `HIVE_CI_RERUN_MAX` (re-runs allowed per run,
default 2).

## Conduct

This project follows the [Code of Conduct](CODE_OF_CONDUCT.md).
