package github

import (
	"context"
	"errors"
	"math/rand/v2"
	"time"

	"github.com/jackc/pgx/v5"
)

var errOwnership = errors.New("worker no longer owns its lock")

// The connection is never returned to the application pool. Closing it
// releases the session lock even after an aborted transaction.
func (a *App) own(ctx context.Context, key int64, work func(context.Context, int64) error) error {
	conn, err := pgx.ConnectConfig(ctx, a.db.Config().ConnConfig)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	var acquired bool
	if err = conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1::bigint)", key).Scan(&acquired); err != nil {
		return err
	}
	if !acquired {
		return errOwnership
	}
	var epoch int64
	if key == 0 {
		err = conn.QueryRow(ctx, "UPDATE allocator_epoch SET epoch=epoch+1,owner_pid=pg_backend_pid() RETURNING epoch").Scan(&epoch)
	} else {
		err = conn.QueryRow(ctx, "UPDATE scale_sets SET listener_epoch=listener_epoch+1,listener_pid=pg_backend_pid(),observed_epoch=NULL,discover=false WHERE id=$1 RETURNING listener_epoch", key).Scan(&epoch)
	}
	if err != nil {
		return err
	}
	child, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer cancel()
		tick := time.NewTicker(2 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-child.Done():
				return
			case <-tick.C:
				check, stop := context.WithTimeout(child, 2*time.Second)
				var held bool
				err := conn.QueryRow(check, "SELECT owns_worker($1,pg_backend_pid())", key).Scan(&held)
				stop()
				if err != nil || !held {
					return
				}
			}
		}
	}()
	defer func() { cancel(); <-done }()
	return work(child, epoch)
}

type fence struct {
	allocator int32
	listener  int64
	set       int64
}

// Serialize takeover with writes, including resolutions and both JIT checks.
func (f fence) check(ctx context.Context, tx pgx.Tx) error {
	if f.allocator != 0 {
		tag, err := tx.Exec(ctx, "SELECT 1 FROM allocator_epoch WHERE epoch=$1 AND owns_worker(0,owner_pid) FOR SHARE", f.allocator)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return errOwnership
		}
	}
	if f.listener != 0 {
		tag, err := tx.Exec(ctx, "SELECT 1 FROM scale_sets WHERE id=$1 AND listener_epoch=$2 AND owns_worker(id,listener_pid) FOR UPDATE", f.set, f.listener)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return errOwnership
		}
	}
	return nil
}

func jitter(delay time.Duration) time.Duration {
	return delay/2 + rand.N(delay/2+1)
}
