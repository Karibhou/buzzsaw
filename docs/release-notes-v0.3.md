# Buzzsaw v0.3 release notes (draft, not tagged)

- New `GET /v1/panel` on `buzzsaw serve`: one read-only document for the Hive
  dashboard CI panel (merge rate against the 250k pace line, cost per merged PR,
  queue p50 and p90, top minute sinks, recommendation cards with issue links).
- OpenAPI spec updated with the `Panel` schema.
- Hive dashboard panel (hivecommons/hive): opt-in, off by default, reads `serve`
  only. Deferred: opening a PR from the dashboard, merge-queue view, donor health.

This file is a draft. No release has been tagged.
