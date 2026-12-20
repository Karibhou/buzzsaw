package history

import (
	"testing"
	"time"
)

type envCase[T comparable] struct {
	name string
	env  string
	want T
}

// runEnvCases sets envName for each case and compares fn's result to want.
func runEnvCases[T comparable](t *testing.T, envName, fnName string, fn func() T, cases []envCase[T]) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(envName, tc.env)
			if got := fn(); got != tc.want {
				t.Fatalf("%s() = %v, want %v", fnName, got, tc.want)
			}
		})
	}
}

func TestRetentionFromEnv(t *testing.T) {
	runEnvCases(t, RetentionEnv, "RetentionFromEnv", RetentionFromEnv, []envCase[time.Duration]{
		{"unset", "", DefaultRetention},
		{"valid", "48h", 48 * time.Hour},
		{"exactly one bucket", "1h", time.Hour},
		{"below one bucket", "30m", DefaultRetention},
		{"negative", "-5h", DefaultRetention},
		{"unparseable", "soon", DefaultRetention},
	})
}

func TestMaxBucketsFromEnv(t *testing.T) {
	runEnvCases(t, MaxBucketsEnv, "MaxBucketsFromEnv", MaxBucketsFromEnv, []envCase[int]{
		{"unset", "", DefaultMaxBuckets},
		{"valid", "100", 100},
		{"zero", "0", DefaultMaxBuckets},
		{"negative", "-3", DefaultMaxBuckets},
		{"unparseable", "many", DefaultMaxBuckets},
	})
}
