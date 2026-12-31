The load-test manifests under `test/load/` now run supported upstream
lines and pin every third-party image by digest, and the weekly
`pin-check` watch reads them alongside the workflow files. The tier ran
`alpine:3.20`, a line out of security support since April 2026, and
Forgejo host and Actions runner images from the unmaintained 11 line,
all by mutable tag: whoever can move those tags controlled what runs in
the namespace `docs/results.md` tells a developer to create, with no
reviewed diff involved. The alpine runner pods move to 3.25, the Forgejo
host to 15 (the LTS line the live conformance tier tests) and the
Actions runners to 13, each pinned to the digest its tag pointed at
when the change was made (measured from the registries), so a moved or
repushed tag is surfaced by the weekly drift check instead of silently
followed. The check's host split no longer mistakes a bare reference
with a dotted tag, such as `alpine:3.25`, for a registry host, which
kept the resolve step from reading the alpine pin at all.
