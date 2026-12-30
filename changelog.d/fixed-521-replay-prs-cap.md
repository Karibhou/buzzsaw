The `replay_prs` query parameter of the unauthenticated `/v1/diagnose` and
`/v1/panel` routes is now capped at 400, twice the default of 200, and
rejected with the same 400 error shape the `max_pages` cap returns. Every
replayed PR costs one `PullRequestFiles` call on the server token, so an
unbounded value let one request replay as many merged PRs as the run window
held, pinning the request for its full 9 minute timeout and draining the
shared GitHub rate budget every other consumer of the token depends on. The
OpenAPI document records the maximum (#521).
