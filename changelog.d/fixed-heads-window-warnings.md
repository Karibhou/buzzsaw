Buzzsaw now logs one `WARN` per rejected value of `BUZZSAW_PUSH_BATTERY_MINUTES`
or `BUZZSAW_BATCH_WINDOW_MINUTES`. The warning names the variable, the value
and the default kept, so operators can see when heads attribution or the
batching simulation used the default window after a typo.
