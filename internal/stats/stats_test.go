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

func TestPercentileClampsIndexAndKeepsInput(t *testing.T) {
	xs := []float64{5, 1, 3}
	if got := Percentile(xs, 1.0); got != 5 {
		t.Fatalf("Percentile(p=1) = %v, want the largest value", got)
	}
	if xs[0] != 5 || xs[1] != 1 || xs[2] != 3 {
		t.Fatalf("Percentile modified its input: %v", xs)
	}
}

func TestSumMeanMedian(t *testing.T) {
	xs := []float64{1, 2, 3, 4}
	if got := Sum(xs); got != 10 {
		t.Fatalf("Sum = %v, want 10", got)
	}
	if got := Mean(xs); got != 2.5 {
		t.Fatalf("Mean = %v, want 2.5", got)
	}
	// Median is Percentile(p=0.5): index int(4*0.5)=2, the third value.
	if got := Median(xs); got != 3 {
		t.Fatalf("Median = %v, want 3", got)
	}
	for _, empty := range [][]float64{nil, {}} {
		if got := Mean(empty); got != 0 {
			t.Fatalf("Mean(empty) = %v, want 0", got)
		}
		if got := Median(empty); got != 0 {
			t.Fatalf("Median(empty) = %v, want 0", got)
		}
	}
}

func TestMaxOfNegativesAndEmpty(t *testing.T) {
	if got := Max(nil); got != 0 {
		t.Fatalf("Max(nil) = %v, want 0", got)
	}
	if got := Max([]float64{-5, -2, -9}); got != -2 {
		t.Fatalf("Max of negatives = %v, want -2", got)
	}
	if got := Max([]float64{-5, -2, -9, 0}); got != 0 {
		t.Fatalf("Max with zero = %v, want 0", got)
	}
}

func TestStdDevAndRound(t *testing.T) {
	if got := StdDev(nil); got != 0 {
		t.Fatalf("StdDev(nil) = %v, want 0", got)
	}
	// Population deviation of {2, 4} is 1.
	if got := StdDev([]float64{2, 4}); got != 1 {
		t.Fatalf("StdDev = %v, want 1", got)
	}
	if got := Round(2.675, 2); got != 2.68 {
		t.Fatalf("Round = %v, want 2.68", got)
	}
	if got := Round(-2.675, 2); got != -2.68 {
		t.Fatalf("Round = %v, want -2.68", got)
	}
	if got := Round(1234.5, 0); got != 1235 {
		t.Fatalf("Round to 0 decimals = %v, want 1235", got)
	}
}
