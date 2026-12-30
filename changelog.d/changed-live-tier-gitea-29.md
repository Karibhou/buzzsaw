The live conformance tier now runs against Gitea 29, the current release line
(v29.0.0, 2026-12-28), instead of Gitea 1.24, which no longer receives
security fixes. The image is pinned by tag and digest (29, measured from
Docker Hub on 2026-12-30), and the tested-version table in docs/forges.md
names the new line.
