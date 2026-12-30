The weekly `pin-check` run now also compares the forge versions the live
conformance tier pins with the release lines each upstream currently
maintains (Forgejo's latest and LTS lines, Gitea's current and previous
line, GitLab's maintained minors), and opens an issue when a tested line
has fallen out of security maintenance. The digest watch alone cannot see
that class of staleness: an end-of-life tag keeps matching its pinned
digest forever, so the tier could keep running host software no operator
should. The new `tools/checkforgeversions` performs the comparison and
fails loudly when an upstream cannot be read or a pin goes missing from
the workflows; pull requests that touch the pins or the tool run it
without filing.
