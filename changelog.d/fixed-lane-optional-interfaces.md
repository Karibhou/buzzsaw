A queue run with more than one lane (`queue run -lanes 2` or a tier) dropped
the optional host readings inside its lane wrapper: each lane queue saw
neither the branch listing, nor the retry counters, nor the request budget
the adapter and its recorder reported. Orphaned `lane-N` temporary branches
from a crashed run were never deleted at start, lane snapshots carried no
`forge_rate_*` or retry series, and the rate budget alert could not fire for
lanes. The lane wrapper now forwards every optional forge interface, and a
test fails when a wrapper drops one again.
