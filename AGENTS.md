# Agent instructions

Buzzsaw is a Go 1.27 project. See `CONTRIBUTING.md` for the full workflow.

## Build and test

- `make build` builds `bin/buzzsaw`.
- `make fmt` runs `gofmt -s -w .`.
- `make lint` checks gofmt, runs `go vet ./...`, the duplication check (`go run ./tools/checkdupl`), the changelog fragment check (`go run ./tools/assemble-changelog -check`) and the dash check (`go run ./tools/checkdashes`).
- `make test` runs `go test -p 2 ./...`.
- `make check` runs build, lint and test. Run it before pushing.

## Conventions

- Branch from `main`; never commit directly to it. Keep pull requests small.
- PR titles start with an emoji: feature, bug fix, docs, proposal, breaking, other. The "PR title emoji" section of `CONTRIBUTING.md` maps each category to its emoji.
- Sign every commit: `git commit -s`.
- Standard library first. Name constants instead of using magic numbers; make tunables flags or environment variables with defaults.
- Add table-driven tests for new behavior. Use golden files under `testdata/` for output formats, and fake the GitHub client rather than calling the network.
- Label estimates as `estimate` and measurements as `measured` in all output.
- Do not use em or en dashes in code, docs or commit messages. `make lint` checks the files, not the commit messages.
