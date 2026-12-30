`unstick --help` and `loop --help` now list only the forges those commands
can run on. Before, both advertised `github, forgejo, gitea, gitlab` and then
failed on everything but `github`. An unsupported or unknown `--forge` is now
rejected as soon as the flags are parsed, with exit code 2 like any other
usage error (it was 1), and the message names the command that lacks support.
The list comes from one per-forge capability table in
`internal/mergeq/forges`, which `--pr-source` validation reads too.
