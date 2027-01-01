A supervised `buzzsaw loop --apply --watch` run whose guard state file exists
but does not parse no longer crash-loops. A zero-length or partial file, the
kind a node crash or power loss between the save's write and its rename can
leave, used to make every start exit 1 before `/healthz` or `/metrics` came
up, so the pod stayed in CrashLoopBackOff until a person moved the file by
hand. The run now moves the file aside to `<path>.corrupt-<UTC stamp>`,
keeping its content for diagnosis, logs one error line naming both paths and
starts from an empty state with `buzzsaw_loop_state_fresh_start` at 1, the
same visible guard reset a missing file causes. An unsupervised run still
exits 1 and leaves the file in place. The state save now syncs the temp file
before the rename and the directory after it, so a host crash no longer
leaves a truncated file behind, and `runbooks/loop.md` describes both cases.
