# Security Policy

## Reporting a vulnerability

Please do not open a public issue. Use GitHub private vulnerability reporting on this repository (Security tab, "Report a vulnerability").

We aim to acknowledge reports within 5 business days.

## Handling tokens

Buzzsaw reads a GitHub token from `GH_TOKEN` or `gh auth token`; the merge queue commands check `GITHUB_TOKEN` first (see `docs/forges.md`). It never writes the token to the cache, logs or output. `buzzsaw serve` binds to localhost by default and only needs read access (`actions:read`, `pull_requests:read`).

That read scope is enough for the default configuration. Enabling capacity issue filing (`--capacity-file-issues` or `BUZZSAW_CAPACITY_FILE_ISSUES=true`) adds an issue-writing path: the token then needs `issues:write` on the repository named by `--capacity-issue-repo` (default `hivecommons/hive`), or a separate `BUZZSAW_CAPACITY_TOKEN` with that scope. Filing is a dry run unless enabled. See `docs/capacity-detection.md` for the full behavior and settings.

## Published images

The `publish-image` job of the `ci` workflow publishes `ghcr.io/hivecommons/buzzsaw` with provenance and SBOM attestations (`docker buildx build --provenance=mode=max --sbom=true`), and scans the pushed image with trivy before finishing, failing on fixable high and critical CVEs. To verify a tag yourself, check its attestations and source revision with `docker buildx imagetools inspect ghcr.io/hivecommons/buzzsaw:<tag>`, and scan the digest it reports with `trivy image ghcr.io/hivecommons/buzzsaw@sha256:<digest>`.

## CI images

The third-party images the CI workflows run by direct reference (the live-test forge hosts, the trivy scanner and the kind node image) are pinned by digest, `name:tag@sha256:...` in `ci.yml` and `live.yml`, so whoever can move an upstream tag cannot change what runs on pull requests without the change appearing in a reviewed diff. In the `tekton-live` job, the Tekton release manifests are downloaded from the immutable `previous/` release paths and checked against the sha256 digests recorded in the workflow before anything reaches the cluster (#484), the kind cluster's node image is passed to `helm/kind-action` digest-pinned through its `node_image` input (#535), and the recipe the job applies runs its step image digest-pinned as well (`test/live/tekton.yaml`), so no third-party image the job runs is pulled by mutable tag. Dependabot's docker ecosystem covers only the `Dockerfile`; the scheduled `pin-check` workflow re-resolves every pin above, the workflow pins and the recipe's alike, and opens an issue when a pin no longer matches, so drift is surfaced rather than silently followed. The same weekly run also compares the live tier's pinned forge lines with the release lines each upstream still maintains (`tools/checkforgeversions`) and opens an issue when a tested line has fallen out of security maintenance, so a digest that keeps matching its tag on an unmaintained version is surfaced too. The load-test manifests under `test/load/` pin their third-party images (the forge host, the Actions runners, PostgreSQL and the alpine runner pods) the same way, and the same weekly `pin-check` run watches those pins: the tier is applied by hand into a throwaway namespace rather than by CI, but `docs/results.md` sends a developer at those manifests to reproduce the load results, so a moved upstream tag cannot change what that namespace runs without a reviewed diff either.
