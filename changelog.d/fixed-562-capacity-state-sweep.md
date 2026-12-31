`buzzsaw serve` no longer keeps a capacity detector state file under
`<cachedir>/capacity/` forever for every repository ever requested. Files no
detector holds are removed once they have not been written for
`BUZZSAW_CAPACITY_STATE_RETENTION` (default 7d), except a state that records
an open capacity issue, which is kept so the issue is not filed twice.
