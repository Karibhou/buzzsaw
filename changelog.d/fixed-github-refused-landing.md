The GitHub queue no longer treats every refused landing as a moved base. Only
a "not a fast forward" answer does that now; a refusal by branch protection or
a ruleset is reported as an error and the green build is kept, instead of being
thrown away and rebuilt without end.
