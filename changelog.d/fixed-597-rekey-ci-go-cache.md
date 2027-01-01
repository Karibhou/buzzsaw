`build-test-lint` now keys its `actions/setup-go` cache on both `go.mod` and
`go.sum` via `cache-dependency-path`. This abandons the poisoned empty cache
entry left on `main` before #569 without requiring manual cache eviction, so
the next run compiles once, saves a populated build and module cache, and
restores it on subsequent runs.
