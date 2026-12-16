package github

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mr-anvesh/forge/server/internal/scheduler"
)

// DiscoverySlot rotates a single available slot among compatible Forge set IDs.
// Advertising capacity is not permission to acquire. The reservation callback
// must approve the specific request in the same transaction as the intent.
type DiscoverySlot struct {
	db      *pgxpool.Pool
	key     string
	sets    []int64
	reserve func(context.Context, pgx.Tx, Set, int64) (bool, error)
	mu      sync.Mutex
	index   int
}

func NewDiscoverySlot(db *pgxpool.Pool, key string, sets []int64, reserve func(context.Context, pgx.Tx, Set, int64) (bool, error)) (*DiscoverySlot, error) {
	if db == nil || key == "" || len(sets) == 0 || reserve == nil {
		return nil, errors.New("incomplete discovery slot")
	}
	return &DiscoverySlot{db: db, key: key, sets: slices.Clone(sets), reserve: reserve}, nil
}

func (g *DiscoverySlot) owner(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) (int64, error) {
	var owner int64
	err := q.QueryRow(ctx, `SELECT set_id FROM github_requests WHERE grant_key=$1 AND state NOT IN ('completed','declined')`, g.key).Scan(&owner)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return owner, err
}

func (g *DiscoverySlot) Capacity(ctx context.Context, s Set) (int, error) {
	owner, err := g.owner(ctx, g.db)
	if err != nil {
		return 0, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if owner == s.ID || (owner == 0 && g.sets[g.index] == s.ID) {
		return 1, nil
	}
	return 0, nil
}

func (g *DiscoverySlot) Reserve(ctx context.Context, tx pgx.Tx, s Set, request int64) (string, error) {
	// No lock is held across a remote call. The unique active grant index
	// also protects against competing transactions and survives process exit.
	owner, err := g.owner(ctx, tx)
	if err != nil || owner != 0 {
		return "", err
	}
	g.mu.Lock()
	current := g.sets[g.index]
	g.mu.Unlock()
	if current != s.ID {
		return "", nil
	}
	ok, err := g.reserve(ctx, tx, s, request)
	if err != nil || !ok {
		return "", err
	}
	return g.key, nil
}

func (g *DiscoverySlot) PollComplete(ctx context.Context, s Set) error {
	owner, err := g.owner(ctx, g.db)
	if err != nil {
		return err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if owner != 0 {
		if i := slices.Index(g.sets, owner); i >= 0 {
			g.index = i
		}
	} else if g.sets[g.index] == s.ID {
		g.index = (g.index + 1) % len(g.sets)
	}
	return nil
}

// NewFundedSlot is the single-slot integration for the pilot. Production
// listeners keep nil grants until they can deliver runners in Phase F.
func NewFundedSlot(db *pgxpool.Pool, sets []int64, device string, slot, leader int32) (*DiscoverySlot, error) {
	if device == "" || slot < 0 || slot >= 32 || leader <= 0 {
		return nil, errors.New("invalid allocator slot")
	}
	return NewDiscoverySlot(db, fmt.Sprintf("%s:%d", device, slot), sets,
		func(ctx context.Context, tx pgx.Tx, s Set, request int64) (bool, error) {
			// Refresh a stale inventory once. A busy slot or exhausted budget
			// remains available for consideration on a subsequent poll.
			var previous scheduler.Candidate
			for range 2 {
				c, err := scheduler.Snapshot(ctx, tx, device, slot, leader)
				if errors.Is(err, pgx.ErrNoRows) {
					return false, nil
				}
				if err != nil {
					return false, err
				}
				if c == previous {
					return false, nil
				}
				previous = c
				ok, err := scheduler.Reserve(ctx, tx, s.ID, request, c)
				if err != nil || ok {
					return ok, err
				}
			}
			return false, nil
		})
}
