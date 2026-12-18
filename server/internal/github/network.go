package github

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/mr-anvesh/forge/server/internal/protocol"
	"golang.org/x/sync/errgroup"
)

// Network publishes a dispatcher only for the elected allocator. A standby
// must fail the exchange instead of sending an empty cancellation snapshot.
type Network struct {
	app     *App
	current atomic.Pointer[allocator]
}

// An allocation term never changes epoch, even when its successor starts.
type allocator struct {
	fence
	app    *App
	ids    []int64
	serial chan struct{}
	wake   chan struct{}
}

func (a *App) StartNetwork(ctx context.Context) (*Network, error) {
	ids := a.cfg.NetworkSets
	var ok bool
	err := a.db.QueryRow(ctx, `SELECT count(*)=cardinality($1::bigint[]) AND NOT EXISTS(
 SELECT FROM pilot_runs p JOIN leases l ON l.id=p.lease_id WHERE NOT l.set_id=ANY($1)
 AND (p.retired_at IS NULL OR EXISTS(SELECT FROM open_holds WHERE lease_id=l.id)))
 FROM scale_sets s JOIN repositories r ON r.github_id=s.repository_id
 WHERE s.id=ANY($1) AND s.retired_at IS NULL AND EXISTS(SELECT FROM memberships m JOIN users u ON u.id=m.user_id
 WHERE m.account_id=r.account_id AND m.role='admin' AND u.github_id=$2)`, ids, a.cfg.OperatorID).Scan(&ok)
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 || !ok {
		return nil, errors.New("network requires owned scale sets and inclusion of all active or unsettled runs")
	}
	return &Network{app: a}, nil
}

func (a *App) newTerm(epoch int64) *allocator {
	return &allocator{
		fence: fence{allocator: int32(epoch)}, app: a, ids: a.cfg.NetworkSets,
		serial: make(chan struct{}, 1), wake: make(chan struct{}, 1),
	}
}

func (c *Network) Run(ctx context.Context) error {
	for delay := time.Second; ctx.Err() == nil; delay = min(delay*2, 15*time.Second) {
		err := c.app.own(ctx, 0, func(child context.Context, epoch int64) error {
			delay = time.Second
			n := c.app.newTerm(epoch)
			if err := n.adopt(child); err != nil {
				return err
			}
			c.app.network = n
			c.current.Store(n)
			defer c.current.Store(nil)
			group, work := errgroup.WithContext(child)
			group.Go(func() error { return c.app.Run(work) })
			group.Go(func() error { return n.run(work) })
			return group.Wait()
		})
		if ctx.Err() == nil && !errors.Is(err, errOwnership) {
			slog.Warn("network allocator reconnecting")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(jitter(delay)):
		}
	}
	return ctx.Err()
}

func (n *allocator) adopt(ctx context.Context) error {
	return pgx.BeginFunc(ctx, n.app.db, func(tx pgx.Tx) error {
		if err := n.check(ctx, tx); err != nil {
			return err
		}
		// Keep the original session, generation, VM and command. A reconnect
		// revalidates a surviving claim and never reissues a launch intent.
		_, err := tx.Exec(ctx, `UPDATE leases l SET leader_epoch=$1 FROM pilot_runs p
 WHERE p.lease_id=l.id AND p.retired_at IS NULL AND l.set_id=ANY($2)`, n.allocator, n.ids)
		return err
	})
}

func (n *allocator) notify() {
	select {
	case n.wake <- struct{}{}:
	default:
	}
}

func (n *allocator) run(ctx context.Context) error {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for ctx.Err() == nil {
		step, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := n.reconcile(step)
		cancel()
		if errors.Is(err, errOwnership) {
			return err
		}
		if err != nil && ctx.Err() == nil {
			slog.Warn("network reconciliation deferred", "epoch", n.allocator)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		case <-n.wake:
		}
	}
	return ctx.Err()
}

// Reuse the same launch and settlement path as the pilot, scoped by the
// immutable lease ID instead of assuming a singleton device or slot.
func (n *allocator) runs(ctx context.Context, device string) ([]*Pilot, error) {
	rows, err := n.app.db.Query(ctx, `
 SELECT s.id,s.github_id,r.github_id,r.full_name,r.installation_id,s.arch,p.device_id,l.id
 FROM pilot_runs p JOIN leases l ON l.id=p.lease_id JOIN scale_sets s ON s.id=l.set_id
 JOIN repositories r ON r.github_id=s.repository_id
 WHERE s.id=ANY($1) AND ($2='' OR p.device_id=$2)
 AND (p.retired_at IS NULL OR ($2='' AND EXISTS(SELECT FROM open_holds WHERE lease_id=l.id)))
 ORDER BY s.id,l.slot,l.reserved_at`, n.ids, device)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (*Pilot, error) {
		p := &Pilot{app: n.app, leader: n.allocator, network: n}
		s := &p.set
		err := row.Scan(&s.ID, &s.RemoteID, &s.Repo.ID, &s.Repo.Name, &s.Repo.Installation, &s.Arch, &p.device, &p.id)
		return p, err
	})
}

func (n *allocator) reconcile(ctx context.Context) error {
	runs, err := n.runs(ctx, "")
	if err != nil {
		return err
	}
	sets := make(map[int64]*Pilot)
	for _, p := range runs {
		if err := p.deadlines(ctx); err != nil {
			return err
		}
		sets[p.set.ID] = p
	}
	result := n.allocate(ctx)
	if errors.Is(result, errOwnership) {
		return result
	}
	for _, p := range sets {
		result = errors.Join(result, p.settle(ctx), p.retire(ctx))
	}
	return result
}

// Inventory and heartbeat must match before the device is schedulable.
func (c *Network) InventoryChanged() {
	if n := c.current.Load(); n != nil {
		n.notify()
	}
}

func (c *Network) Dispatch(ctx context.Context, device string, epoch int32) ([]protocol.Offer, *protocol.Launch, error) {
	n := c.current.Load()
	if n == nil {
		return nil, nil, errOwnership
	}
	return n.dispatch(ctx, device, epoch)
}

func (n *allocator) dispatch(ctx context.Context, device string, epoch int32) ([]protocol.Offer, *protocol.Launch, error) {
	runs, err := n.runs(ctx, device)
	if err != nil {
		return nil, nil, err
	}
	offers := make([]protocol.Offer, 0, len(runs))
	var ready *Pilot
	var state runState
	for _, p := range runs {
		r, launchable, err := p.syncRun(ctx, device, epoch)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		if r.withdrawn || r.offer == nil {
			continue
		}
		r.offer.SessionEpoch = epoch
		r.offer.LeaderEpoch = n.allocator
		offers = append(offers, *r.offer)
		if launchable && ready == nil {
			ready, state = p, r
		}
	}
	if err := pgx.BeginFunc(ctx, n.app.db, func(tx pgx.Tx) error { return n.check(ctx, tx) }); err != nil {
		return nil, nil, err
	}
	if ready == nil {
		return offers, nil, nil
	}
	launch, err := ready.launch(ctx, state)
	return offers, launch, err
}

// Reserve for the entire network first. Only the owning listener may
// consume its committed intents, once, before the SDK acknowledges the poll.
func (n *allocator) intents(ctx context.Context, s *stream) ([]int64, error) {
	if !slices.Contains(n.ids, s.set.ID) {
		return nil, nil
	}
	if err := n.allocate(ctx); err != nil {
		return nil, err
	}
	var ids []int64
	err := pgx.BeginFunc(ctx, n.app.db, func(tx pgx.Tx) error {
		if err := s.check(ctx, tx); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `UPDATE github_requests g SET state='pending',updated_at=now()
 FROM leases l JOIN pilot_runs p ON p.lease_id=l.id JOIN open_holds h ON h.lease_id=l.id
 WHERE g.set_id=$1 AND g.set_id=l.set_id AND l.request_id=g.request_id AND l.leader_epoch=$2
 AND g.state='available' AND g.grant_key IS NOT NULL AND g.available_until>now() AND g.available_epoch=$3
 AND l.removed_at IS NULL AND l.offer_by>now() AND p.withdrawn_at IS NULL AND p.authorized_at IS NULL
 RETURNING g.request_id`, s.set.ID, n.allocator, s.fence.listener)
		if err != nil {
			return err
		}
		ids, err = pgx.CollectRows(rows, pgx.RowTo[int64])
		return err
	})
	return ids, err
}
