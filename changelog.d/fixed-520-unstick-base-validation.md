`serve` validated the `repo` query parameter on /v1/unstick and /v1/loop but
took `base` raw, and the GitHub adapter spliced it into the authenticated ref
lookup path unescaped, so a caller could steer the request off the intended
endpoint with dot segments or query and fragment metacharacters and read the
upstream error body that came back. `base` is now checked against a
branch-name pattern at the server boundary, and the adapter escapes the branch
and prefix values it splices into ref paths per segment, as the Forgejo
adapter already did, so the escaping also covers the values other callers
pass to the write paths.
