# Security Policy

## Reporting a vulnerability

Please do not open a public issue. Use GitHub private vulnerability reporting on this repository (Security tab, "Report a vulnerability").

We aim to acknowledge reports within 5 business days.

## Handling tokens

Buzzsaw reads a GitHub token from `GH_TOKEN` or `gh auth token`; the merge queue commands check `GITHUB_TOKEN` first (see `docs/forges.md`). It never writes the token to the cache, logs or output. `buzzsaw serve` binds to localhost by default and only needs read access (`actions:read`, `pull_requests:read`).

That read scope is enough for the default configuration. Enabling capacity issue filing (`--capacity-file-issues` or `BUZZSAW_CAPACITY_FILE_ISSUES=true`) adds an issue-writing path: the token then needs `issues:write` on the repository named by `--capacity-issue-repo` (default `hivecommons/hive`), or a separate `BUZZSAW_CAPACITY_TOKEN` with that scope. Filing is a dry run unless enabled. See `docs/capacity-detection.md` for the full behavior and settings.

## Published images

The `publish-image` job of the `ci` workflow publishes `ghcr.io/hivecommons/buzzsaw` with provenance and SBOM attestations (`docker buildx build --provenance=mode=max --sbom=true`), and scans the pushed image with trivy before finishing, failing on fixable critical CVEs. To verify a tag yourself, check its attestations and source revision with `docker buildx imagetools inspect ghcr.io/hivecommons/buzzsaw:<tag>`, and scan the digest it reports with `trivy image ghcr.io/hivecommons/buzzsaw@sha256:<digest>`.
