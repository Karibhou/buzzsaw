The `--pr-source` help of `measure`, `diagnose` and `serve`, and the
`-forge` synopsis in `buzzsaw queue`'s usage, now derive from the
per-forge capability table in `internal/mergeq/forges` that the `--forge`
help and the unstick, loop and PR source validation already read, so every
forge list a user sees comes from that one table. Before, both were
hand-maintained beside the registry and could advertise forges the
commands reject, the drift #507 named.
