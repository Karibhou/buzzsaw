# Run the repository checks

Use this before pushing a change.

1. Run `make fmt` to format Go files.
2. Run `make check` (build, then lint, then tests; lint is gofmt, vet, the duplication check, the
   changelog fragment check and the dash check).
3. Fix any failure and rerun until it passes.

A duplication check failure reports new matches against `.dupl-baseline`; see
the "Duplication check" section in `CONTRIBUTING.md` for what a new match
means and how to update the baseline.

A changelog fragment check failure means a `changelog.d/` fragment is misnamed,
empty, or left over from before the latest `v*` tag; see "Changelog fragments"
in `CONTRIBUTING.md`. A dash check failure means an em or en dash in a file git
does not ignore; replace it, per the no-dash rule in `AGENTS.md`.
