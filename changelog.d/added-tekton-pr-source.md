`measure` and `diagnose` on the `tekton` adapter now read PR state from the
forge that hosts the repository instead of always from GitHub: pass
`--pr-source forgejo` or `--pr-source gitea` with `--api-url` (or
`BUZZSAW_FORGE_URL`) and a token from `FORGEJO_TOKEN` or `GITEA_TOKEN`
(`--token-env` overrides the variable), and merged PRs and changed files
come from that forge's v1 API. A Tekton deployment whose repository is not
on GitHub no longer needs `GH_TOKEN` at all; the GitHub default keeps the
old behaviour. Closed PR state and file lists are cached on disk the way the
GitHub adapter caches them, and the panel skips its GitHub-only enrichment
(issue links, queue landing comments) for a non-GitHub forge instead of
failing against a host that does not hold the repository. See
`docs/design-adapter-boundary.md`.
