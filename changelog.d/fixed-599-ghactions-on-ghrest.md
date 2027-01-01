The `measure`, `diagnose` and `serve` read path now sends its GitHub calls
through `internal/ghrest`, the one owner of the GitHub REST contract,
instead of a second hand-rolled client. Error bodies GitHub returns on that
path are now redacted of the token before they reach logs and diagnostics,
and errors carry the HTTP status `ghrest.Status` reads. The read path now
uses the shared policy: 3 attempts on a transport error or 5xx (was 5), a
30s request timeout (was 60s) and 2s of rate-limit slack (was 1s). A spent
rate limit is still waited out (up to 15 minutes) and retried within the
call, and the `BUZZSAW_RATE_FLOOR` pre-call wait is unchanged.
