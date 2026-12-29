CI now enforces the coverage policy that `codecov.yml` described but no
workflow ever ran: the test job measures total statement coverage from its
`coverage.out` profile and fails a pull request whose total drops below the
floor recorded in `.coverage-floor`, 60.9% (main's recorded 61.9% minus the
1% drop the old gate allowed). `codecov.yml` is deleted, so the gate needs
no external service; a pull request that raises coverage raises the floor
in the same change. The profile artifact upload and the job summary line
are unchanged.
