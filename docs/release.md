# Cutting a release

A buzzsaw release is a git tag `vX.Y.Z`. Pushing the tag builds the image
`ghcr.io/hivecommons/buzzsaw:vX.Y.Z` and opens the GitHub release with the
assembled notes. The fragments under `changelog.d/` are the raw material
for those notes; this document is the procedure that folds them in,
consumes them, and cuts the tag.

## When to cut a release

When a fix for a security finding lands on `main`, open a release PR as
soon as the fix merges. Use the version rules below to account for the
other changes already on `main`. For routine changes, open a release PR
when the oldest unconsumed changelog fragment reaches seven days on
`main`.

## Assemble the notes

1. Pick the version. The previous tag is `git tag --list 'v*' | sort -V |
   tail -1`; bump the minor for new capability and the patch for fixes
   only.

2. From the repository root, run:

   ```sh
   make changelog VERSION=v0.5.0
   ```

   The target runs `go run ./tools/assemble-changelog -version v0.5.0`,
   which groups every fragment in `changelog.d/` under Added, Changed and
   Fixed headings in `docs/release-notes-v0.5.md` (major.minor, the shape
   the existing notes files use) and deletes the fragments it folded in.
   It refuses to overwrite a notes file that already exists. A patch
   release (`vX.Y.Z` with `Z` above 0) gets its own notes file:
   `make changelog VERSION=v0.5.1` writes `docs/release-notes-v0.5.1.md`
   and leaves `docs/release-notes-v0.5.md` untouched.

3. Read the assembled notes before opening the PR. Fragments are written
   by the author of each change, so edit for flow, fix wording that reads
   badly in sequence, and add an intro line naming the release theme when
   one exists. `docs/release-notes-v0.4.md` shows the intended shape.

4. Open a PR with the new notes file and the deleted fragments. A release
   whose only changes are docs has no fragments to assemble (docs-only
   changes need none): write the notes file by hand instead, so the tag
   still has notes to attach.

## Cut the tag

After the notes PR merges, tag the merge commit on `main`:

```sh
git tag v0.5.0 <merge-commit>
git push origin v0.5.0
```

Pushing a `v*` tag triggers `.github/workflows/ci.yml`:

- the `publish-image` job builds and pushes `ghcr.io/hivecommons/buzzsaw`
  with the tag name, only after build, lint and tests pass on the tag;
- the `release` job creates the GitHub release for the tag. Its body is
  the notes file for that version (`docs/release-notes-vX.Y.md`, or
  `docs/release-notes-vX.Y.Z.md` for a patch release) when the notes PR
  landed before the tag. When it did not, the job reads the notes file
  from `main` in case the PR merged while the image was building, and
  only after that falls back to the same assembly run directly on the
  fragments in the tag (nothing is committed back). That fallback is the
  raw fragment list with filenames and no intro, so it is a stopgap, not
  the release page. The job fails when no notes exist at all, so a tag
  cut with no notes is visible instead of silent.

## Update the deploy pins

After the tagged image is published, update the image tags in
`deploy/buzzsaw-serve.yaml`, `deploy/buzzsaw-queue.yaml`, and
`deploy/buzzsaw-loop.yaml` in a follow-up PR. Update the image example and
review any version-specific guidance in `deploy/README.md` at the same
time.

## Notes merged after the tag

Tag only after the notes PR merges; that is the order above. When a tag
does go out first, the `sync-release-notes` job in
`.github/workflows/ci.yml` repairs the release page: on every push to
`main` it looks at the notes files that push added or changed, maps each
back to its tag (`go run ./tools/assemble-changelog -release-for
docs/release-notes-v0.5.md` prints `v0.5.0`), and runs `gh release edit
<tag> --notes-file <notes file>` when that release exists. A notes file
whose release does not exist yet is skipped; the release job picks it up
from `main` when the tag is cut.

To repair a release page by hand, for example one published before the
sync job existed, or after editing notes in a push the job did not see,
run with a token that can edit releases:

```sh
make release-notes-sync VERSION=v0.5.1
```

Check the result with `gh release view v0.5.1`: the body must match the
notes file on `main`, intro line included.

## Drift check

`make lint` runs `go run ./tools/assemble-changelog -check`, and CI runs
`make lint` on every PR. The check fails when a fragment is misnamed or
empty, and when a fragment that already existed at the latest `v*` tag is
still present, which means a release was cut without consuming it. Fix
that by assembling the notes for the next release as above. When CI runs
on a `v*` tag push, that tag is left out of the comparison, so a tag cut
before its notes PR does not report its own fragments as drift and the
`release` job can still assemble its body from them. The drift
comparison needs the release tags, so CI fetches them (`fetch-tags` on
the checkout step); without tags available the check skips the drift part
with a note and still validates fragment naming.
