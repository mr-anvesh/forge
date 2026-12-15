// Package service supervises long-lived workers. Register the listener,
// allocator, outbox and reconciler here as their implementations land.
package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
)

type Worker func(context.Context) error

// Run cancels siblings on unexpected exit and joins every worker before
// returning, so the caller may safely close the database afterwards.
func Run(parent context.Context, workers map[string]Worker) error {
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	var wg sync.WaitGroup
	for name, worker := range workers {
		wg.Go(func() {
			err := worker(ctx)
			if ctx.Err() == nil {
				if err == nil {
					err = errors.New("worker stopped unexpectedly")
				}
				cancel(fmt.Errorf("%s: %w", name, err))
			} else if err != nil && !errors.Is(err, context.Canceled) {
				// A shutdown error should be visible even after the parent canceled.
				// Capture it in the worker log rather than masking the initiating cause.
				slog.Error("worker shutdown failed", "worker", name, "error", err)
			}
		})
	}
	wg.Wait()
	if parent.Err() != nil {
		return nil
	}
	return context.Cause(ctx)
}
