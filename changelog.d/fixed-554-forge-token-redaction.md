Forge API errors now redact the forge token the way GitHub errors already
did. The REST client the Forgejo, Gitea and GitLab adapters share replaces
the auth header value (and the credential alone, when a scheme qualifies
it as `token <cred>`) with `[redacted]` before an error body is quoted, so
a misbehaving endpoint that echoes what it was given can no longer push
the token into the loop and queue error output or the durable event log.
The redaction helper moved from `internal/ghrest` into the shared
`internal/redact` package, so the GitHub and forge clients keep one
contract.
Closes hivecommons/buzzsaw#554.
