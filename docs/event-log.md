# Event log schema (`-events`)

`buzzsaw queue run`, `buzzsaw queue shadow`, `buzzsaw loop --watch` and `buzzsaw
unstick --loop` append one JSON object per line to the file named by `-events`
(`queue run` and `queue shadow` both default to `-`, stdout; the watch loops
log only when `-events` is given, and without the flag they record no trail at
all). The file is
the durable audit record of a mutating run: `queue report` summarises it, and a
kept trail is read by hand after an incident. This document is the field-level
reference for the line format, the closed set of event names and the variants.
The definitions it mirrors live in `internal/mergeq/obs/obs.go` (the `Event`
struct and the queue event names) and `cmd/buzzsaw/watch.go` (`round` and
`action`); the golden tests `TestEventLogDocGolden` and
`TestWatchEventNamesDocumented` fail when a field or event name is added or
renamed in the code without a matching row in this file.

The file is bounded and never loses its writer: it rotates at 512 MiB (two old
files kept; the queue's `-events-rotate-bytes` and `-events-rotate-keep` flags
set this, the watch loops ship the same defaults), and a failed write (disk
full, volume unmounted) does not stop the run or the log, later events are
still attempted. See "Event log health" in
[design-merge-queue.md](design-merge-queue.md) for the metrics and stderr
signals around the log. `queue report` reads the current file; a rotated file
can be fed to it by hand. A line the reader cannot parse is counted and named
in the report footer rather than skipped, so a trail truncated by a crashed
run cannot silently shorten the report.

## Line format

One line is one JSON object. Every field except `t` and `ev` carries
`omitempty`, so an empty field is absent rather than null or zero; in
particular an absent `ok` means the outcome was false, `false` itself never
appears on the wire.

| field | type | meaning |
|-------|------|---------|
| `t` | string | when the line was written, RFC 3339 in UTC. Always present; the writer sets it, a caller-supplied value is overwritten. |
| `variant` | string | which queue or watch loop wrote the line (see [Variants](#variants)). Set by the writer, never empty in practice. |
| `ev` | string | the event name, from the closed set in the next section. Always present. |
| `pr` | number | one PR number, on events about a single PR. |
| `prs` | array of numbers | the PR numbers of a batch, on events about a build. |
| `sha` | string | the commit the event is about: the temporary build sha, or on `moved` the sha that could not land. |
| `ref` | string | the temporary ref (branch) the event is about. |
| `ok` | boolean | the outcome. Absent means false. |
| `detail` | string | free-form context: a reason, a cause, a CI verdict, counters. |

## Event names

Two families share the schema so one reader serves every log.

Queue events, written by `queue run`, `queue shadow` and the integration lane:

| name | meaning | other fields |
|------|---------|--------------|
| `admit` | a PR was first seen admitted | `pr`, `sha` |
| `build` | a temporary commit's CI dispatch started a build; a dispatch that failed leaves no `build` line, because the ref is deleted and the batch rebuilt | `prs`, `sha`, `ref` |
| `conflict` | a member could not be merged onto the batch | `pr` (the member), `prs` (the batch), `ref` |
| `result` | the first non-pending CI verdict of a build | `prs`, `sha`, `ok` (true: green), `detail` (the verdict) |
| `land` | the base branch fast-forwarded to a build | `prs`, `sha` |
| `eject` | a PR was removed from the queue | `pr`, `detail` (the reason) |
| `cancel` | a build was deleted before it reported | `prs`, `sha`, `ref`, `detail` (why it was torn down: a failed CI dispatch with its error, a base that moved, members that changed, a bisect teardown; one folded line) |
| `moved` | a fast-forward was refused because the base had moved | `sha` |
| `stats` | periodic counters, one line per lane per minute | `detail` (`inflight=N builds=N landed=N ejected=N bisects=N invalidations=N moved=N`) |
| `comment` | the merge notice posted on a landed PR | `pr`, `ok` (false: the notice was lost), `detail` (the error, when lost) |
| `gate` | a review gate read failure made the queue fail open, once per report window rather than per tick | `detail` (the cause); `ok` is always false, so it is omitted |
| `tick` | a reconcile tick returned an error, once per report window rather than per tick | `detail` (the one-line cause); `ok` is always false, so it is omitted |

Watch events, written by `loop --watch` and `unstick --loop`:

| name | meaning | other fields |
|------|---------|--------------|
| `round` | one watch round completed | `ok` (the round succeeded), `detail` (`applied=N failed=M killed=true or false`, plus `; cause: <error>` on a failed round) |
| `action` | one planned action was applied, refused or failed | `pr`, `ok` (true only when applied), `detail` (`action status`, then `: detail` and `; warnings: ...` when present) |

## Variants

| variant | written by |
|---------|------------|
| `live` | `queue run` without lanes |
| `lane-0`, `lane-1`, and so on | `queue run -lanes N` or a `-tier`, one per lane |
| `integrate` | the integration lane of `queue run -integrate` |
| `B6D5f0.02` (generated from batch, depth and failure rate) | `queue shadow`, one per `-variants` entry |
| `loop` | `buzzsaw loop --watch` |
| `unstick` | `buzzsaw unstick --loop` |

`queue report` folds the log one variant at a time: `stats` lines are skipped,
`gate` events feed the "Gate fail-open" column, `tick` events feed the
"Tick errors" column, `comment` events with no `ok`
feed "Comments lost", and merges per hour, batch sizes, bisects (a red `result`
with more than one member) and time to merge (`admit` to `land`) p50 and p90
come from the rest.
