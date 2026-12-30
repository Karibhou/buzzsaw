`buzzsaw serve` now takes the backend flags, so the HTTP endpoints
(`/v1/measure`, `/v1/diagnose`, `/v1/panel`) serve a Tekton source:
`--adapter tekton` with `--kubeconfig` and `--namespace`, and
`--pr-source` with `--api-url` when the forge is not GitHub, configure
every request through the same code path the CLI uses. The backend is
chosen at startup, not per request, and serve refuses to start on an
unknown name or a non-GitHub PR source without its API root, so a
misconfiguration is a startup error rather than a panel that never
refreshes. `/v1/unstick` and `/v1/loop` still read the GitHub forge. See
`docs/design-adapter-boundary.md`.
