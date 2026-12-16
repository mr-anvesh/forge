package pricing

import (
	"math"
	"math/big"
	"testing"
	"time"
)

func reference() Medians {
	return Medians{"compile": 100, "javascript": 100, "compression": 100, "memory": 100, "disk": 100, "crypto": 100}
}

func TestMeasured(t *testing.T) {
	terms := Terms{Suite, reference(), reference(), 600, Unit}
	start := time.Unix(100, 0)
	if hold, err := terms.Hold(); err != nil || hold != 10*Unit {
		t.Fatal(hold, err)
	}
	if rate, err := terms.Rate(); err != nil || rate.Cmp(big.NewRat(Unit, 1)) != 0 {
		t.Fatal(rate, err)
	}
	for elapsed, want := range map[time.Duration]int64{
		0: 0, time.Millisecond: 16667, 150 * time.Second: 2500000, 150*time.Second + 1: 2516667, time.Hour: 10 * Unit,
	} {
		if got, err := terms.Charge(start, start.Add(elapsed)); err != nil || got != want {
			t.Error(elapsed, got, err)
		}
	}
	for name, weight := range map[string]int64{"compile": 30, "javascript": 20, "compression": 15, "memory": 15, "disk": 10, "crypto": 10} {
		terms.Device[name] = 50
		if rate, err := terms.Rate(); err != nil || rate.Cmp(big.NewRat(Unit+weight*10000, 1)) != 0 {
			t.Fatal(name, rate, err)
		}
		terms.Device[name] = 100
	}
	terms.RuntimeSeconds = 1
	terms.CapPerMinute = 30
	if hold, err := terms.Hold(); err != nil || hold != 1 {
		t.Fatal(hold, err)
	}
	if n, err := terms.Charge(start, start.Add(time.Hour)); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	terms.CapPerMinute = math.MaxInt64
	if _, err := terms.Hold(); err == nil {
		t.Fatal("unsafe offer")
	}
}

func TestNoIntermediateRounding(t *testing.T) {
	terms := Terms{Suite, reference(), reference(), 3600, Unit}
	for k := range terms.Device {
		terms.Device[k] = 300
	}
	start := time.Now()
	if got, err := terms.Charge(start, start.Add(time.Hour)); err != nil || got != 20*Unit {
		t.Fatal(got, err)
	}
	if _, err := terms.Charge(start, start.Add(-time.Second)); err == nil {
		t.Fatal("negative elapsed time")
	}
	delete(terms.Device, "disk")
	if _, err := terms.Rate(); err == nil {
		t.Fatal("missing component")
	}
}
