package envknob

import (
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/testutil"
)

// knobCase is one reader case: setting env to val must resolve to want and
// log warns rejection warnings naming def as the default kept.
type knobCase struct {
	sub   string
	env   string
	val   string
	def   string
	want  any
	warns int
	read  func() any
}

// TestReadersKeepDefaultAndWarnOnRejectedValues covers every reader's
// resolution: a value the reader accepts stands, anything else keeps the
// default with one warning per rejected value.
func TestReadersKeepDefaultAndWarnOnRejectedValues(t *testing.T) {
	const posInt = "BUZZSAW_TEST_ENVKNOB_POS_INT"
	const nonNegInt = "BUZZSAW_TEST_ENVKNOB_NON_NEG_INT"
	const posInt64 = "BUZZSAW_TEST_ENVKNOB_POS_INT64"
	const posDur = "BUZZSAW_TEST_ENVKNOB_POS_DUR"
	const atLeast = "BUZZSAW_TEST_ENVKNOB_AT_LEAST"
	defDur := 10 * time.Minute
	retention := 7 * 24 * time.Hour
	tests := []knobCase{
		{"positive int accepts", posInt, "12", "7", 12, 0, func() any { return PositiveInt(posInt, 7) }},
		{"positive int rejects zero", posInt, "0", "7", 7, 1, func() any { return PositiveInt(posInt, 7) }},
		{"positive int rejects garbage", posInt, "many", "7", 7, 1, func() any { return PositiveInt(posInt, 7) }},
		{"non negative int accepts zero", nonNegInt, "0", "7", 0, 0, func() any { return NonNegativeInt(nonNegInt, 7) }},
		{"non negative int rejects negative", nonNegInt, "-3", "7", 7, 1, func() any { return NonNegativeInt(nonNegInt, 7) }},
		{"non negative int rejects garbage", nonNegInt, "abc", "7", 7, 1, func() any { return NonNegativeInt(nonNegInt, 7) }},
		{"int64 accepts", posInt64, "1048576", "512", int64(1048576), 0, func() any { return PositiveInt64(posInt64, 512) }},
		{"int64 rejects overflow", posInt64, "99999999999999999999", "512", int64(512), 1, func() any { return PositiveInt64(posInt64, 512) }},
		{"int64 rejects zero", posInt64, "0", "512", int64(512), 1, func() any { return PositiveInt64(posInt64, 512) }},
		{"non negative int64 accepts zero", posInt64, "0", "0", int64(0), 0, func() any { return NonNegativeInt64(posInt64, 0) }},
		{"non negative int64 rejects thousands separator", posInt64, "12,345", "0", int64(0), 1, func() any { return NonNegativeInt64(posInt64, 0) }},
		{"non negative int64 rejects negative", posInt64, "-5", "0", int64(0), 1, func() any { return NonNegativeInt64(posInt64, 0) }},
		{"duration accepts", posDur, "45s", defDur.String(), 45 * time.Second, 0, func() any { return PositiveDuration(posDur, defDur) }},
		{"duration rejects zero", posDur, "0s", defDur.String(), defDur, 1, func() any { return PositiveDuration(posDur, defDur) }},
		{"duration rejects garbage", posDur, "soon", defDur.String(), defDur, 1, func() any { return PositiveDuration(posDur, defDur) }},
		{"at least accepts the minimum", atLeast, "1h", retention.String(), time.Hour, 0, func() any { return DurationAtLeast(atLeast, retention, time.Hour) }},
		{"at least rejects below the minimum", atLeast, "30m", retention.String(), retention, 1, func() any { return DurationAtLeast(atLeast, retention, time.Hour) }},
		{"unset keeps the default silently", posInt, "", "7", 7, 0, func() any { return PositiveInt(posInt, 7) }},
	}
	for _, tt := range tests {
		t.Run(tt.sub, func(t *testing.T) {
			log, restore := testutil.CaptureLog()
			defer restore()
			t.Setenv(tt.env, tt.val)
			if got := tt.read(); got != tt.want {
				t.Fatalf("%s=%q resolved to %v, want %v", tt.env, tt.val, got, tt.want)
			}
			testutil.WantWarns(t, log, tt.warns, tt.env, tt.val, "keeping default "+tt.def)
		})
	}
}

// A knob read on every refresh reports each rejected value once for the
// life of the process, a second rejected value is a second warning, and an
// unset knob reports nothing.
func TestWarnsOncePerValuePerProcess(t *testing.T) {
	const name = "BUZZSAW_TEST_ENVKNOB_ONCE"
	log, restore := testutil.CaptureLog()
	defer restore()
	t.Setenv(name, "bogus")
	for range 3 {
		if got := PositiveInt(name, 7); got != 7 {
			t.Fatalf("PositiveInt(%q) = %d, want 7", "bogus", got)
		}
	}
	testutil.WantWarns(t, log, 1, name, "bogus", "keeping default 7")
	t.Setenv(name, "nope")
	if got := PositiveInt(name, 7); got != 7 {
		t.Fatalf("PositiveInt(%q) = %d, want 7", "nope", got)
	}
	testutil.WantWarns(t, log, 2, name, "nope", "keeping default 7")
	t.Setenv(name, "")
	if got := PositiveInt(name, 7); got != 7 {
		t.Fatal("unset knob must keep the default")
	}
	testutil.WantWarns(t, log, 2, name, "nope", "keeping default 7")
}

// The warning is one WARN line naming the variable, the rejected value and
// the default kept.
func TestWarningNamesVariableValueAndDefault(t *testing.T) {
	const name = "BUZZSAW_TEST_ENVKNOB_MESSAGE"
	log, restore := testutil.CaptureLog()
	defer restore()
	t.Setenv(name, "2h")
	if got := PositiveInt(name, 300); got != 300 {
		t.Fatalf("PositiveInt(%q) = %d, want 300", "2h", got)
	}
	// The text handler quotes the whole message and escapes the quotes the
	// warning puts around the value, so the buffer holds NAME=\"2h\": assert
	// the raw value, not the quoted form, to stay independent of that.
	testutil.WantWarns(t, log, 1, "level=WARN", "ignoring invalid "+name, "2h", "keeping default 300")
}
