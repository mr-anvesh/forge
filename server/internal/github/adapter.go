// Package github owns App authentication, REST discovery and scale-set sessions.
package github

import "context"

// Demand is a scale set snapshot, never a count of delivered messages.
type Demand struct {
	SetID    int64
	Assigned int
}

type Registration struct {
	ID     int64
	Config string
}

type Adapter interface {
	Listen(context.Context, func(Demand) error) error
	Acquire(ctx context.Context, setID int64, requestIDs []int64) ([]int64, error)
	JIT(ctx context.Context, setID int64, runnerName string) (Registration, error)
}
