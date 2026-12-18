package github

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"
)

func (a *App) pause(ctx context.Context, r Repository) {
	a.api.mu.Lock()
	delete(a.api.tokens, repoKey{r.Installation, r.ID})
	a.api.mu.Unlock()
	_, err := a.db.Exec(ctx, "UPDATE repositories SET access_paused=true WHERE github_id=$1 AND installation_id=$2", r.ID, r.Installation)
	if err != nil {
		slog.Error("could not persist GitHub pause", "repo", r.ID)
	}
	a.notify()
}

func (a *App) poll(ctx context.Context, r Repository) {
	cursor := 0
	for ctx.Err() == nil {
		scan, stop := context.WithTimeout(ctx, 45*time.Second)
		err := a.scan(scan, r, &cursor)
		stop()
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, errAccess) {
			a.pause(ctx, r)
			return
		}
		if err != nil {
			slog.Warn("GitHub inventory scan incomplete", "repo", r.ID)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Minute):
		}
	}
}

// Run owns exactly one listener per enabled set and one REST loop per
// repository in this process. Each listener elects an owner. A DB outage
// cancels active sessions until authoritative membership is available.
func (a *App) Run(ctx context.Context) error {
	type workerKey struct {
		repo Repository
		set  int64
	}
	type task struct {
		stop context.CancelFunc
		done chan struct{}
	}
	active := make(map[workerKey]task)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer func() {
		for _, t := range active {
			t.stop()
		}
	}()
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		sets, err := a.enabled(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			slog.Warn("GitHub discovery suspended while database is unavailable")
			sets = nil
		}
		wanted := make(map[workerKey]Set)
		for _, set := range sets {
			wanted[workerKey{repo: set.Repo}] = set
			wanted[workerKey{repo: set.Repo, set: set.ID}] = set
		}
		for k, t := range active {
			if _, ok := wanted[k]; !ok {
				t.stop()
				<-t.done
				delete(active, k)
			} else {
				select {
				case <-t.done:
					delete(active, k)
				default:
				}
			}
		}
		for key, set := range wanted {
			if _, ok := active[key]; ok {
				continue
			}
			child, cancel := context.WithCancel(ctx)
			t := task{cancel, make(chan struct{})}
			active[key] = t
			wg.Go(func() {
				defer close(t.done)
				defer cancel()
				if key.set == 0 {
					a.poll(child, key.repo)
				} else {
					a.listen(child, set)
				}
			})
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-a.wake:
		case <-ticker.C:
		}
	}
	return ctx.Err()
}
