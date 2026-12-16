// Package testkit provides deterministic external dependencies for Go tests.
package testkit

import (
	"context"
	"sync"
	"time"

	"github.com/mr-anvesh/forge/server/internal/github"
)

type Clock struct {
	mu  sync.Mutex
	now time.Time
}

func NewClock(now time.Time) *Clock       { return &Clock{now: now} }
func (c *Clock) Now() time.Time           { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *Clock) Advance(by time.Duration) { c.mu.Lock(); defer c.mu.Unlock(); c.now = c.now.Add(by) }

type GitHub struct {
	Events      <-chan github.Demand
	AcquireFunc func(context.Context, int64, []int64) ([]int64, error)
	JITFunc     func(context.Context, int64, string) (github.Registration, error)
}

var _ github.Adapter = GitHub{}

func (g GitHub) Listen(ctx context.Context, onDemand func(github.Demand) error) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case d, ok := <-g.Events:
			if !ok {
				return nil
			}
			if err := onDemand(d); err != nil {
				return err
			}
		}
	}
}
func (g GitHub) Acquire(ctx context.Context, setID int64, ids []int64) ([]int64, error) {
	return g.AcquireFunc(ctx, setID, ids)
}
func (g GitHub) JIT(ctx context.Context, setID int64, name string) (github.Registration, error) {
	return g.JITFunc(ctx, setID, name)
}
