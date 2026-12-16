# Contributing to Buzzsaw

Thanks for helping cut CI minutes.

## Workflow

1. Fork or branch from `main`. Never commit directly to `main`.
2. Keep pull requests small and focused. Titles start with an emoji: feature, bug fix, docs, proposal, breaking, other.
3. Sign every commit with the Developer Certificate of Origin: `git commit -s`.
4. Run `make check` (build, gofmt, vet, tests) before pushing.
5. Add table-driven tests for new behavior. Use golden files under `testdata/` for output formats, and fake the GitHub client rather than calling the network.

## Conventions

- Go 1.24, standard library first.
- No magic numbers: name constants, and make tunables flags or environment variables with defaults.
- Estimates must be labeled `estimate` and measurements `measured` in all output.
- Do not use em or en dashes in code, docs or commit messages.

## Conduct

This project follows the [Code of Conduct](CODE_OF_CONDUCT.md).
