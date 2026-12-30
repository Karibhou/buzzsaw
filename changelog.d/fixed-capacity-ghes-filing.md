Capacity issue filing now targets the API root of the deployment: on
`buzzsaw serve --capacity-file-issues`, `--api-url` (or `BUZZSAW_FORGE_URL`)
names the GitHub Enterprise root the filer calls, with the token resolved
for that host, so a GHES deployment can file its capacity issues at all
(previously the filer always called `api.github.com` and nothing at startup
said so). Filing also joins the process-wide GitHub rate budget `/metrics`
reports and retries transient transport errors and 5xx responses within a
tick, and a spent rate limit fails that tick at once (the next tick
retries) instead of stalling the panel refresh. The write side of the
GitHub REST contract (the merge queue forge, the capacity filer and the
workflow-dispatch trigger) now shares one transport in `internal/ghrest`,
so request headers, API version, error shape, retry policy, API root and
rate-budget participation have a single owner.
