`make lint`, and so CI, now fails when a file holds an em or en dash. The
rule was written in `AGENTS.md` and `CONTRIBUTING.md` but nothing checked it,
and one violation was waiting in a changelog fragment for the next release
notes. The new `tools/checkdashes` prints the file and line of each dash.
