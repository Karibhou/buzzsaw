GitHub release pages now carry the curated release notes even when a tag
is cut before its notes PR merges. The release job reads the notes file
from `main` before it falls back to assembling raw fragments, and a new
`sync-release-notes` job replaces a release body with its notes file
whenever a push to `main` adds or changes that file. `make
release-notes-sync VERSION=vX.Y.Z` does the same by hand, for release
pages published before this change such as v0.5.0 and v0.5.1.
