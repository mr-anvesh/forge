// Package service supervises long-lived workers. Register the listener,
// allocator, outbox and reconciler here as their implementations land.
package service

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

type Worker func(context.Context) error

// Run cancels siblings on unexpected exit and joins every worker before
// returning, so the caller may safely close the database afterwards.
func Run(parent context.Context, workers map[string]Worker) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	failures := make(chan error, len(workers))
	var wg sync.WaitGroup
	for name, worker := range workers {
		wg.Go(func() {
			err := worker(ctx)
			if ctx.Err() != nil && (err == nil || errors.Is(err, ctx.Err())) {
				return
			}
			if err == nil {
				err = errors.New("worker stopped unexpectedly")
			}
			failures <- fmt.Errorf("%s: %w", name, err)
			cancel()
		})
	}
	wg.Wait()
	close(failures)
	var result error
	for err := range failures {
		result = errors.Join(result, err)
	}
	return result
}
