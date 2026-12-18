package scheduler

import (
	"math"
	"testing"
	"time"
)

func TestDominantShare(t *testing.T) {
	total := Resources{100, 200 * 1024, 1000}
	a := Demand{Repo: 1, Arch: "x64", Used: Resources{30, 20 * 1024, 40}}
	b := Demand{Repo: 2, Arch: "arm64", Used: Resources{10, 80 * 1024, 40}}
	slots := []Slot{{Arch: "arm64"}, {Arch: "x64"}}
	if got, _, ok := Choose(total, []Demand{b, a}, slots); !ok || got != a || got.Used.Share(total) != .30 {
		t.Fatal(got)
	}
	if got, _, ok := Choose(total, []Demand{a, b}, slots[:1]); !ok || got != b {
		t.Fatal(got)
	}
	b.Used = a.Used
	if got, _, _ := Choose(total, []Demand{b, a}, slots); got != a {
		t.Fatal(got)
	}
	a.Since = time.Unix(55, 0)
	if got, _, _ := Choose(total, []Demand{a, b}, slots); got != b {
		t.Fatal(got)
	}
	b.Blocked = "credits"
	if got, _, _ := Choose(total, []Demand{b, a}, slots); got != a {
		t.Fatal(got)
	}
	if _, _, ok := Choose(Resources{}, []Demand{a}, slots); ok {
		t.Fatal("zero denominator")
	}
}
func TestPlacement(t *testing.T) {
	s := Slot{Arch: "arm64", Signals: Signals{.9, .8, 1, .6, .5}}
	if math.Abs(s.Score()-.825) > 1e-12 {
		t.Fatal(s.Score())
	}
	other := s
	other.LastUsed = time.Now()
	if got, ok := Place(s.Arch, []Slot{other, s}); !ok || got != s {
		t.Fatal(got)
	}
	if Uncovered(5, 2+1) != 2 || Uncovered(1, 3) != 0 {
		t.Fatal("standby or surplus counted")
	}
}
