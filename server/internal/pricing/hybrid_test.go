package pricing

import (
	"encoding/json"
	"math/big"
	"testing"
	"time"
)

func TestHybridExamples(t *testing.T) {
	samples := make([]Sample, 6)
	for i := range samples {
		samples[i] = Sample{[]string{"a", "b"}[i%2], big.NewRat(10*Unit, 1)}
	}
	start := time.Unix(123, 0)
	for _, tc := range []struct{ minutes, speed, want int64 }{{10, 1, 10000000}, {5, 2, 10000000}, {6, 2, 10500000}} {
		terms := Terms{Suite, reference(), reference(), 1200, 2 * Unit}
		terms.Device["compile"] /= tc.speed
		c, err := terms.Calculate(Hybrid, start, start.Add(time.Duration(tc.minutes)*time.Minute), "success", Trace{"compile", 100, 600}, samples)
		if err != nil || c.Debit != tc.want || c.Confidence.Cmp(big.NewRat(3, 4)) != 0 {
			t.Fatal(tc, c, err)
		}
		raw, _ := json.Marshal(c)
		var saved Calculation
		if err := json.Unmarshal(raw, &saved); err != nil {
			t.Fatal(err)
		}
		got, err := Blend(new(big.Rat).Mul(saved.AppliedRate, big.NewRat(saved.Seconds, 60)), saved.Historical, saved.Confidence, saved.Hold)
		if err != nil || got != tc.want {
			t.Fatal("replay", got, err)
		}
	}
	if got, err := Blend(big.NewRat(12000000, 1), big.NewRat(10000000, 1), big.NewRat(3, 4), 5000000); err != nil || got != 5000000 {
		t.Fatal(got, err)
	}
}

func TestHybridFallback(t *testing.T) {
	terms := Terms{Suite, reference(), reference(), 600, 2 * Unit}
	terms.Device["compile"] = 50
	trace := Trace{"compile", 80, 600}
	if rate, err := terms.WorkloadRate(trace); err != nil || rate.Cmp(big.NewRat(5*Unit, 3)) != 0 {
		t.Fatal(rate, err)
	}
	a, b := Sample{"a", big.NewRat(10*Unit, 1)}, Sample{"b", big.NewRat(10*Unit, 1)}
	start := time.Unix(123, 0)
	for _, tc := range []struct {
		outcome string
		trace   Trace
		samples []Sample
	}{
		{"cancelled", trace, []Sample{a, b, a}}, {"timed_out", trace, []Sample{a, b, b}}, {"failure", trace, []Sample{a, b, a}},
		{"success", Trace{}, []Sample{a, b, a}}, {"success", trace, []Sample{a, b}}, {"success", trace, []Sample{a, a, a}},
		{"success", trace, []Sample{a, b, {"c", big.NewRat(60*Unit, 1)}}},
		{"success", Trace{"compile", 80, 300}, []Sample{a, b, a}},
	} {
		c, err := terms.Calculate(Hybrid, start, start.Add(6*time.Minute), tc.outcome, tc.trace, tc.samples)
		if err != nil || c.Confidence.Sign() != 0 || c.Debit != 7800000 {
			t.Fatal(tc, c, err)
		}
	}
}
