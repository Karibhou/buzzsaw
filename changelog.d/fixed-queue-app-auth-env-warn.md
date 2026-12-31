The queue's `BUZZSAW_APP_ID` and `BUZZSAW_APP_INSTALLATION_ID` knobs now go
through the shared environment reader: a value that does not parse as a
non-negative integer (a quoted id, a thousands separator, trailing
whitespace) logs one `WARN` line naming the variable, the rejected value and
the default kept, instead of silently turning App auth off. Defaults and the
token fallback order are unchanged.
Closes hivecommons/buzzsaw#563.
