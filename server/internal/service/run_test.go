package service

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/mr-anvesh/forge/server/internal/github"
	"github.com/mr-anvesh/forge/server/internal/testkit"
)

func TestFailureDrainsEveryWorker(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	events := make(chan github.Demand, 1)
	events <- github.Demand{SetID: 10, Assigned: 1}
	adapter := testkit.GitHub{Events: events}
	failure := errors.New("test listener stopped")
	var started sync.WaitGroup
	started.Add(4)
	drained := make(chan string, 4)
	workers := map[string]Worker{
		"listener": func(ctx context.Context) error {
			return adapter.Listen(ctx, func(d github.Demand) error {
				started.Wait()
				if d.Assigned != 1 {
					t.Error("missing event")
				}
				return failure
			})
		},
	}
	for _, name := range []string{"http", "allocator", "outbox", "recovery"} {
		workers[name] = func(ctx context.Context) error {
			started.Done()
			<-ctx.Done()
			drained <- name
			return ctx.Err()
		}
	}
	if err := Run(ctx, workers); !errors.Is(err, failure) {
		t.Fatalf("worker failure lost: %v", err)
	}
	if len(drained) != 4 {
		t.Fatalf("only %d workers drained", len(drained))
	}
}
