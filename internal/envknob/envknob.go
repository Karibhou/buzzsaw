// Package envknob reads the BUZZSAW_* environment knobs that tune a running
// process. A knob set to a value that cannot be used, because it does not
// parse or it is below the knob's minimum, keeps its default and logs one
// WARN line per rejected value for the life of the process, so a typo'd
// value is visible in the log instead of silently running the default.
package envknob

import (
	"cmp"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hivecommons/buzzsaw/internal/oplog"
)

// reported is the set of knob values already warned about. A knob can be
// read on every refresh or every request, so a rejection is reported once
// per value, not once per read.
var reported sync.Map

// read resolves one knob: the environment value when parse accepts it and
// it is at least min, else def with one warning per rejected value. min is
// inclusive: 0 accepts zero, 1 requires a positive value.
func read[T cmp.Ordered](name string, def, min T, parse func(string) (T, error)) T {
	value := os.Getenv(name)
	if v, err := parse(value); err == nil && v >= min {
		return v
	}
	rejected(name, value, def)
	return def
}

// rejected warns that knob name holds a value that cannot be used, so def
// is kept instead. An unset knob reports nothing: there is no rejected
// value, and the same value is reported once per process.
func rejected(name, value string, def any) {
	if value == "" {
		return
	}
	if _, seen := reported.LoadOrStore(name+"="+value, struct{}{}); seen {
		return
	}
	oplog.Warnf("ignoring invalid %s=%q, keeping default %v", name, value, def)
}

// PositiveInt reads name as an integer that must be positive. Anything
// else, including zero, keeps def.
func PositiveInt(name string, def int) int { return read(name, def, 1, strconv.Atoi) }

// NonNegativeInt reads name as an integer that may be zero. A negative or
// unparseable value keeps def.
func NonNegativeInt(name string, def int) int { return read(name, def, 0, strconv.Atoi) }

// PositiveInt64 reads name as a 64-bit integer that must be positive.
func PositiveInt64(name string, def int64) int64 { return read(name, def, 1, parseInt64) }

// NonNegativeInt64 reads name as a 64-bit integer that may be zero. A
// negative or unparseable value keeps def.
func NonNegativeInt64(name string, def int64) int64 { return read(name, def, 0, parseInt64) }

// PositiveDuration reads name as a duration that must be positive.
func PositiveDuration(name string, def time.Duration) time.Duration {
	return read(name, def, time.Nanosecond, time.ParseDuration)
}

// DurationAtLeast reads name as a duration that must be at least min, for
// knobs whose floor is coarser than "positive".
func DurationAtLeast(name string, def, min time.Duration) time.Duration {
	return read(name, def, min, time.ParseDuration)
}

func parseInt64(s string) (int64, error) { return strconv.ParseInt(s, 10, 64) }

// Bool reads name as a switch: true, 1, yes or on turn it on, and false, 0,
// no or off turn it off, case-insensitive and ignoring surrounding space.
// A blank value keeps def silently; any other word keeps def and warns.
func Bool(name string, def bool) bool {
	value := os.Getenv(name)
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "true", "1", "yes", "on":
		return true
	case "false", "0", "no", "off":
		return false
	case "":
		return def
	}
	rejected(name, value, def)
	return def
}

// String reads name as free text with surrounding space trimmed. An unset
// or blank value keeps def; there is nothing to reject, so it never warns.
func String(name, def string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return def
}

// KillSwitch reports whether a kill switch is engaged: disableEnv set to
// anything but 0 or false (case-insensitive), or the file named by
// killFileEnv exists. It deliberately engages on any other value, including
// words Bool reads as off such as no: a safety stop errs on stopping.
func KillSwitch(disableEnv, killFileEnv string) bool {
	if v := strings.ToLower(os.Getenv(disableEnv)); v != "" && v != "0" && v != "false" {
		return true
	}
	if p := os.Getenv(killFileEnv); p != "" {
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return false
}
