// Package pricing computes measured FCUs from immutable benchmark inputs.
// All amounts are microcredits. Keep ratios exact until the final rounding.
package pricing

import (
	"errors"
	"math/big"
	"time"
)

const (
	Suite         = "forge-linux-r2"
	Version       = "measured-v1"
	Unit    int64 = 1_000_000
)

type Medians map[string]int64

var weights = map[string]int64{
	"compile": 30, "javascript": 20, "compression": 15,
	"memory": 15, "disk": 10, "crypto": 10,
}

type Terms struct {
	Suite             string
	Reference, Device Medians
	RuntimeSeconds    int32
	CapPerMinute      int64
}

// Rate is the weighted sum of reference time / device time, in microcredits/min.
func (t Terms) Rate() (*big.Rat, error) {
	if t.Suite != Suite || len(t.Reference) != len(weights) || len(t.Device) != len(weights) {
		return nil, errors.New("incompatible benchmark suite")
	}
	rate := new(big.Rat)
	for component, percent := range weights {
		ref, measured := t.Reference[component], t.Device[component]
		if ref <= 0 || measured <= 0 {
			return nil, errors.New("missing or invalid benchmark median")
		}
		ratio := big.NewRat(ref, measured)
		rate.Add(rate, ratio.Mul(ratio, big.NewRat(percent*Unit, 100)))
	}
	return rate, nil
}

func (t Terms) Hold() (int64, error) {
	if t.RuntimeSeconds <= 0 || t.CapPerMinute <= 0 {
		return 0, errors.New("invalid pricing limits")
	}
	ceiling := new(big.Int).Mul(big.NewInt(int64(t.RuntimeSeconds)), big.NewInt(t.CapPerMinute))
	ceiling.Add(ceiling, big.NewInt(59)).Quo(ceiling, big.NewInt(60))
	if ceiling.BitLen() > 53 {
		return 0, errors.New("hold exceeds v1 offer limit")
	}
	return ceiling.Int64(), nil
}

// Charge uses only the confirmed execution interval, rounded up to seconds.
// A fractional microcredit rounds half up, once, after applying both caps.
func (t Terms) Charge(start, finish time.Time) (int64, error) {
	if start.IsZero() || finish.IsZero() || finish.Before(start) {
		return 0, errors.New("invalid execution interval")
	}
	hold, err := t.Hold()
	if err != nil {
		return 0, err
	}
	rate, err := t.Rate()
	if err != nil {
		return 0, err
	}
	capRate := big.NewRat(t.CapPerMinute, 1)
	if rate.Cmp(capRate) > 0 {
		rate = capRate
	}
	elapsed := min(finish.Sub(start), time.Duration(t.RuntimeSeconds)*time.Second)
	seconds := int64((elapsed + time.Second - 1) / time.Second)
	total := rate.Mul(rate, big.NewRat(seconds, 60))
	total.Add(total, big.NewRat(1, 2))
	return min(hold, new(big.Int).Quo(total.Num(), total.Denom()).Int64()), nil
}
