- The `BUZZSAW_UNSTICK_*` and `BUZZSAW_LOOP_*` knobs now read through the
  shared `envknob` reader, so rejected values log the standard
  `ignoring invalid NAME="value", keeping default D` warning once per value
  instead of unstick's private warning format. `BUZZSAW_UNSTICK_ACK_OWNER`
  also trims surrounding whitespace via `envknob.String`. Accepted values are
  unchanged.
