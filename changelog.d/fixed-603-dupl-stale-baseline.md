The duplication check (`go run ./tools/checkdupl`, part of `make lint`) now
fails when `.dupl-baseline` holds an entry that no current `dupl` match uses,
and lists each stale key. Before, such entries were ignored, so a baseline
left behind by a refactor could silently excuse the same duplicate if it came
back. The 7 stale entries on `main` are removed.
