`buzzsaw queue run` now rejects a per-forge flag set for a forge that
ignores it, instead of accepting it silently: `-exclude-branches`,
`-allow-forks` and `-app-id` are GitHub only, and `-list-cache` and
`-git-merge` are Forgejo/Gitea only, so for example
`buzzsaw queue run -forge gitlab -git-merge` now exits with an error
naming the flag and the forges that honor it. Before, such a run exit 0
and the queue ran with the named option silently dropped, so a manifest
migrated from one forge to another changed admission or batching behavior
with no error, no warning and no log line. An unset flag keeps the forge
default everywhere, so existing invocations that pass no per-forge flag
are unaffected.
Closes hivecommons/buzzsaw#589.
