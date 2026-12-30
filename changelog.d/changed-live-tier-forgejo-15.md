The live conformance tier now runs against Forgejo 15, the long-term support
line, instead of Forgejo 11, which no longer receives security fixes. The
image is pinned by tag and digest (15.0.15, measured from the registry on
2026-12-30), and the tested-version table in docs/forges.md names the new
line. The adapter is unchanged; the Forgejo 11 testbed figures in the load
studies keep their version label because they were measured on that release.
