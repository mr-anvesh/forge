package pricing

import (
	"errors"
	"math/big"
	"slices"
	"time"
)

const Hybrid = "hybrid-v1"

// Trace describes fixed work on the reference machine. Fraction is the
// percentage of reference time spent in the measured component.
type Trace struct {
	Component                  string
	Fraction, ReferenceSeconds int64
}

type Sample struct {
	Device   string
	Measured *big.Rat // exact micro-FCUs, before historical adjustment
}

// Calculation is the immutable settlement receipt. JSON encodes ratios as
// exact fractions, allowing replay without today's calibrations or model.
type Calculation struct {
	Model, Classification, Mode                string
	Seconds, Hold                              int64
	BenchmarkRate, WorkloadRate, AppliedRate   *big.Rat
	Measured, Historical, Confidence, Billable *big.Rat
	Samples, Devices                           int
	Debit                                      int64
}

func (t Terms) WorkloadRate(trace Trace) (*big.Rat, error) {
	general, err := t.Rate()
	if err != nil {
		return nil, err
	}
	return t.adjust(general, trace)
}

func (t Terms) adjust(general *big.Rat, trace Trace) (*big.Rat, error) {
	if trace.Component == "" || trace.Component == "general" {
		return general, nil
	}
	if trace.Fraction < 0 || trace.Fraction > 100 || weights[trace.Component] == 0 {
		return nil, errors.New("invalid reference trace")
	}
	// Amdahl's law. Device time for fixed work scales by device/reference.
	relative := big.NewRat(t.Device[trace.Component], t.Reference[trace.Component])
	f := big.NewRat(trace.Fraction, 100)
	relative.Mul(relative, f).Add(relative, big.NewRat(100-trace.Fraction, 100))
	return relative.Quo(big.NewRat(Unit, 1), relative), nil
}

func bounded(x *big.Rat, cap int64) *big.Rat {
	limit := big.NewRat(cap, 1)
	if x.Cmp(limit) > 0 {
		return limit
	}
	return new(big.Rat).Set(x)
}

// Blend rounds exactly once after bounding both estimates by the hold.
func Blend(measured, history, confidence *big.Rat, hold int64) (int64, error) {
	if hold <= 0 || measured == nil || history == nil || confidence == nil || measured.Sign() < 0 || history.Sign() < 0 || confidence.Sign() < 0 || confidence.Cmp(big.NewRat(1, 1)) > 0 {
		return 0, errors.New("invalid pricing inputs")
	}
	m := bounded(measured, hold)
	delta := new(big.Rat).Sub(bounded(history, hold), m)
	m.Add(m, delta.Mul(delta, confidence))
	m.Add(m, big.NewRat(1, 2))
	return new(big.Int).Quo(m.Num(), m.Denom()).Int64(), nil
}

func within(value, ref *big.Rat, percent int64) bool {
	diff := new(big.Rat).Sub(value, ref)
	diff.Abs(diff)
	return diff.Cmp(new(big.Rat).Mul(ref, big.NewRat(percent, 100))) <= 0
}

// Validate against independent reference work before enabling billing.
// Only the latest successful attempt per prior workflow run is supplied.
func (c *Calculation) history(trace Trace, samples []Sample) {
	devices := map[string]bool{}
	values := make([]*big.Rat, 0, len(samples))
	for _, s := range samples {
		if s.Device == "" || s.Measured == nil || s.Measured.Sign() <= 0 {
			continue
		}
		devices[s.Device] = true
		values = append(values, s.Measured)
	}
	c.Samples, c.Devices = len(values), len(devices)
	if c.Samples < 3 || trace.ReferenceSeconds <= 0 || trace.ReferenceSeconds > 86400 {
		return
	}
	slices.SortFunc(values, func(a, b *big.Rat) int { return a.Cmp(b) })
	mid := len(values) / 2
	median := new(big.Rat).Add(values[mid], values[(len(values)-1)/2])
	median.Quo(median, big.NewRat(2, 1))
	reference := big.NewRat(trace.ReferenceSeconds*Unit, 60)
	if !within(median, reference, 10) {
		return
	}
	stable := 0
	for _, v := range values {
		if within(v, median, 20) {
			stable++
		}
	}
	if stable*4 < len(values)*3 || !within(c.Measured, median, 50) {
		return
	}
	c.Historical = median
	if c.Devices < 2 {
		return
	}
	c.Mode = "validated"
	c.Confidence = big.NewRat(int64(min(c.Samples, 6)), 8)
}

func (t Terms) Calculate(model string, start, finish time.Time, conclusion string, trace Trace, samples []Sample) (Calculation, error) {
	var c Calculation
	if start.IsZero() || finish.IsZero() || finish.Before(start) || model != Version && model != Hybrid {
		return c, errors.New("invalid pricing interval or policy")
	}
	hold, err := t.Hold()
	if err != nil {
		return c, err
	}
	general, err := t.Rate()
	if err != nil {
		return c, err
	}
	if model == Version {
		trace = Trace{}
	}
	adjusted, err := t.adjust(general, trace)
	if err != nil {
		return c, err
	}
	seconds := int64((min(finish.Sub(start), time.Duration(t.RuntimeSeconds)*time.Second) + time.Second - 1) / time.Second)
	c = Calculation{Model: model, Classification: "general", Mode: "benchmark", Seconds: seconds, Hold: hold,
		BenchmarkRate: general, WorkloadRate: adjusted, Historical: new(big.Rat), Confidence: new(big.Rat)}
	minutes := big.NewRat(seconds, 60)
	c.Measured = new(big.Rat).Mul(minutes, adjusted)
	if trace.Component != "" {
		c.Classification = trace.Component
		c.Mode = "shadow"
		if conclusion == "success" && finish.Sub(start) <= time.Duration(t.RuntimeSeconds)*time.Second {
			c.history(trace, samples)
		}
	}
	c.AppliedRate = bounded(general, t.CapPerMinute)
	if c.Mode == "validated" {
		c.AppliedRate = bounded(adjusted, t.CapPerMinute)
	}
	c.Billable = new(big.Rat).Mul(minutes, c.AppliedRate)
	c.Debit, err = Blend(c.Billable, c.Historical, c.Confidence, hold)
	return c, err
}
