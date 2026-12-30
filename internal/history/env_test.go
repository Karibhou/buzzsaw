package history

import (
	"fmt"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/testutil"
)

type envCase[T comparable] struct {
	name  string
	env   string
	want  T
	warns int
}

// runEnvCases sets envName for each case, compares fn's result to want and
// checks the warnings a rejected value logs.
func runEnvCases[T comparable](t *testing.T, envName, fnName string, fn func() T, cases []envCase[T]) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			log, restore := testutil.CaptureLog()
			defer restore()
			t.Setenv(envName, tc.env)
			if got := fn(); got != tc.want {
				t.Fatalf("%s() = %v, want %v", fnName, got, tc.want)
			}
			testutil.WantWarns(t, log, tc.warns, envName, tc.env, "keeping default "+fmt.Sprint(tc.want))
		})
	}
}

func TestRetentionFromEnv(t *testing.T) {
	runEnvCases(t, RetentionEnv, "RetentionFromEnv", RetentionFromEnv, []envCase[time.Duration]{
		{"unset", "", DefaultRetention, 0},
		{"valid", "48h", 48 * time.Hour, 0},
		{"exactly one bucket", "1h", time.Hour, 0},
		{"below one bucket", "30m", DefaultRetention, 1},
		{"negative", "-5h", DefaultRetention, 1},
		{"unparseable", "soon", DefaultRetention, 1},
	})
}

func TestMaxBucketsFromEnv(t *testing.T) {
	runEnvCases(t, MaxBucketsEnv, "MaxBucketsFromEnv", MaxBucketsFromEnv, []envCase[int]{
		{"unset", "", DefaultMaxBuckets, 0},
		{"valid", "100", 100, 0},
		{"zero", "0", DefaultMaxBuckets, 1},
		{"negative", "-3", DefaultMaxBuckets, 1},
		{"unparseable", "many", DefaultMaxBuckets, 1},
	})
}
