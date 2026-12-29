The queue now pages when GitHub App installation token mints fail:
`BuzzsawTokenMintFailures` on `buzzsaw_token_mints_total{result="error"}`.
The counter already shipped, but no rule read it, so a mint endpoint
failing inside the 10 minute renewal window kept ticks succeeding on the
cached token (every other alert and `/healthz` green) until it expired,
and a credential break paged only through the generic tick error alert.
The new runbook section tells the transient shape from a rotated key or
suspended installation and uses `buzzsaw_token_expiry_seconds` to show how
long the cached token has left.
