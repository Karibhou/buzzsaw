CI's total statement coverage sat at 81.2% (measured, ci.yml run 52765030876),
below the 85% bar the org audit set. Tests now cover the least-measured
packages: the `queueload` testbed against an in-memory Forgejo host (4.2%
before), the `forgetest` conformance suite and its host-mock helpers, the
`fake` forge's mock surface and error branches, the shared `testutil`
fixtures, and the small helpers in `stats`, `ci`, `forge` and `review`.
Total coverage measured from the same profile shape is now above the bar, and
`.coverage-floor` rises with it, from 60.9% to 85.0%, so a pull request can
no longer land below the bar the audit set.
