package scheduler

import (
	"cmp"
	"math"
	"time"
)

// Resources are vCPUs, MiB including VM overhead, and writable GiB.
type Resources struct{ CPU, Memory, Disk int64 }

func (r Resources) Share(total Resources) float64 {
	if total.CPU <= 0 || total.Memory <= 0 || total.Disk <= 0 {
		return math.Inf(1)
	}
	return max(float64(r.CPU)/float64(total.CPU), float64(r.Memory)/float64(total.Memory), float64(r.Disk)/float64(total.Disk))
}

type Demand struct {
	Repo, Set, Request int64
	Arch               string
	Since              time.Time
	Used               Resources
	Blocked            string
}

type Signals struct{ Reliability, Fit, Locality, Network, Fairness float64 }

func unit(v float64) float64 { return max(0, min(1, v)) }
func (s Signals) Score() float64 {
	return (.35*unit(s.Reliability) + .25*unit(s.Fit) + .20*unit(s.Locality) + .10*unit(s.Network) + .10*unit(s.Fairness))
}

type Slot struct {
	Candidate
	Arch string
	Signals
	LastUsed time.Time
}

func Place(arch string, slots []Slot) (Slot, bool) {
	var best Slot
	found := false
	for _, s := range slots {
		if s.Arch != arch {
			continue
		}
		if !found || cmp.Or(
			cmp.Compare(best.Score(), s.Score()),
			s.LastUsed.Compare(best.LastUsed),
			cmp.Compare(s.Device, best.Device),
			cmp.Compare(s.Slot, best.Slot),
		) < 0 {
			best, found = s, true
		}
	}
	return best, found
}

// Choose returns the oldest feasible architecture of the lowest-share
// repository. A constrained queue never blocks another architecture.
func Choose(total Resources, requests []Demand, slots []Slot) (Demand, Slot, bool) {
	var best Demand
	var placement Slot
	found := false
	for _, d := range requests {
		share := d.Used.Share(total)
		if d.Blocked != "" || math.IsInf(share, 1) {
			continue
		}
		slot, ok := Place(d.Arch, slots)
		if !ok {
			continue
		}
		if !found || cmp.Or(
			cmp.Compare(share, best.Used.Share(total)),
			d.Since.Compare(best.Since),
			cmp.Compare(d.Repo, best.Repo),
			cmp.Compare(d.Set, best.Set),
		) < 0 {
			best, placement, found = d, slot, true
		}
	}
	return best, placement, found
}

func Uncovered(assigned, live int) int { return max(0, assigned-live) }
