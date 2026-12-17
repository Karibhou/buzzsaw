package stats

import "testing"

func TestPercentileRule(t *testing.T) {
	four := []float64{40, 10, 30, 20}
	tests := []struct {
		name string
		xs   []float64
		p    float64
		want float64
	}{
		{"p50 of 4 is the 3rd value", four, 0.5, 30},
		{"p90 of 4 is the 4th value", four, 0.9, 40},
		{"empty is zero", nil, 0.5, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Percentile(tc.xs, tc.p); got != tc.want {
				t.Fatalf("Percentile(%v, %v) = %v, want %v", tc.xs, tc.p, got, tc.want)
			}
		})
	}
}
