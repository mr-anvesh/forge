package github

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/mr-anvesh/forge/server/internal/protocol"
	"github.com/mr-anvesh/forge/server/internal/scheduler"
)

// A single allocator sees every architecture. Refresh the common denominator
// and all shares after each committed slot, including after a conflict.
func (n *allocator) allocate(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case n.serial <- struct{}{}:
	}
	defer func() { <-n.serial }()
	for range 32 {
		for attempt := 0; ; attempt++ {
			var changed bool
			err := pgx.BeginTxFunc(ctx, n.app.db, pgx.TxOptions{IsoLevel: pgx.RepeatableRead}, func(tx pgx.Tx) error {
				if err := n.check(ctx, tx); err != nil {
					return err
				}
				var err error
				changed, err = n.step(ctx, tx)
				return err
			})
			if err == nil {
				if !changed {
					return nil
				}
				break
			}
			var pg *pgconn.PgError
			if attempt >= 2 || !(errors.Is(err, errRefresh) || errors.As(err, &pg) && (pg.Code == "40001" || pg.Code == "40P01" || pg.Code == "23505")) {
				return err
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(jitter(20 * time.Millisecond << attempt)):
			}
		}
	}
	return nil
}

var errRefresh = errors.New("refresh allocator inventory")

type deficit struct {
	missing int
	pending bool
}

// Count every execution exactly once, even if GitHub assigned it to a
// different acquisition request. Unknown launches remain covered until
// registration cleanup. Running jobs without a local match are never replayed.
func (n *allocator) balance(ctx context.Context, tx pgx.Tx) (map[int64]deficit, error) {
	rows, err := tx.Query(ctx, `
 SELECT id,assigned,running,available,listener_epoch FROM scale_sets WHERE id=ANY($1) AND observed_epoch=$2
 AND owns_worker(id,listener_pid) AND retired_at IS NULL ORDER BY id FOR UPDATE`, n.ids, n.allocator)
	if err != nil {
		return nil, err
	}
	type stat struct {
		Set                          int64
		Assigned, Running, Available int
		Listener                     int64
	}
	sets, err := pgx.CollectRows(rows, pgx.RowToStructByPos[stat])
	if err != nil {
		return nil, err
	}
	out := make(map[int64]deficit, len(sets))
	for _, set := range sets {
		rows, err := tx.Query(ctx, `
 SELECT l.id,p.offer,p.authorized_at IS NOT NULL,p.launch_intent_at IS NOT NULL,
 coalesce(g.state,''),EXISTS(SELECT FROM github_requests x WHERE x.set_id=l.set_id AND x.runner_id=p.runner_id
 AND x.runner_name=l.runner_name AND x.state='running'),
 EXISTS(SELECT FROM github_requests x WHERE x.set_id=l.set_id AND x.runner_id=p.runner_id
 AND x.runner_name=l.runner_name AND x.state='completed'), l.offer_by<=now() OR
 (g.state='available' AND (g.available_epoch IS DISTINCT FROM $2 OR g.available_until<=now())) IS TRUE
 FROM leases l JOIN pilot_runs p ON p.lease_id=l.id LEFT JOIN github_requests g USING(set_id,request_id)
 WHERE l.set_id=$1 AND p.retired_at IS NULL AND (p.withdrawn_at IS NULL OR p.launch_intent_at IS NOT NULL)
 ORDER BY p.launch_intent_at NULLS LAST,p.offered_at NULLS LAST,p.authorized_at NULLS LAST,l.reserved_at,l.id FOR UPDATE OF p`, set.Set, set.Listener)
		if err != nil {
			return nil, err
		}
		type binding struct {
			ID                         uuid.UUID
			Offer                      *protocol.Offer
			Authorized, Launched       bool
			State                      string
			Running, Finished, Expired bool
		}
		runs, err := pgx.CollectRows(rows, pgx.RowToStructByPos[binding])
		if err != nil {
			return nil, err
		}
		covered, matched := 0, 0
		for _, r := range runs {
			if r.Launched && !r.Finished {
				covered++
			}
			if r.Running {
				matched++
			}
		}
		pending := false
		need := scheduler.Uncovered(set.Assigned, covered+max(0, set.Running-matched))
		for _, r := range runs {
			if r.Launched {
				continue
			}
			if r.State == "completed" || r.State == "declined" || r.Authorized && need == 0 ||
				(r.Offer == nil && r.Expired) || (r.State == "available" && set.Available == 0) {
				if err := withdraw(ctx, tx, runState{id: r.ID, offer: r.Offer}); err != nil {
					return nil, err
				}
				continue
			}
			if need > 0 && (r.Authorized || r.State == "assigned" || r.State == "acquired" || r.State == "pending") {
				if !r.Authorized {
					if _, err := tx.Exec(ctx, "UPDATE pilot_runs SET authorized_at=now() WHERE lease_id=$1", r.ID); err != nil {
						return nil, err
					}
				}
				need--
			} else {
				pending = true
			}
		}
		out[set.Set] = deficit{missing: need, pending: pending}
	}
	return out, nil
}

func (n *allocator) step(ctx context.Context, tx pgx.Tx) (bool, error) {
	deficits, err := n.balance(ctx, tx)
	if err != nil {
		return false, err
	}
	total, slots, err := scheduler.Inventory(ctx, tx, n.allocator)
	if err != nil {
		return false, err
	}
	rows, err := tx.Query(ctx, `
 WITH usage AS (
 SELECT l.repository_id,count(*) jobs,sum(c.vcpu) cpu,sum(c.memory_mib+512) memory,sum(c.disk_gib) disk
 FROM leases l JOIN credit_holds h ON h.lease_id=l.id JOIN calibrations c ON c.id=h.calibration_id
 WHERE l.removed_at IS NULL GROUP BY l.repository_id
 )
 SELECT r.github_id,s.id,s.arch,s.available>0 OR EXISTS(SELECT FROM github_jobs j WHERE j.repository_id=r.github_id
 AND j.arch=s.arch AND j.status='queued'),
 coalesce(u.cpu,0),coalesce(u.memory,0),coalesce(u.disk,0),
 coalesce(g.request_id,0),coalesce(s.waiting_since,g.first_seen,now()),
 CASE WHEN EXISTS(SELECT FROM leases old JOIN pilot_runs pr ON pr.lease_id=old.id
 WHERE old.set_id=s.id AND pr.launch_intent_at IS NOT NULL AND old.removed_at>s.stats_at
 AND NOT EXISTS(SELECT FROM github_requests x WHERE x.set_id=s.id AND x.state='completed'
 AND x.runner_name=old.runner_name AND x.runner_id=pr.runner_id))
 THEN 'waiting for fresh GitHub statistics'
 WHEN r.access_paused OR i.suspended_at IS NOT NULL OR NOT EXISTS(
 SELECT FROM memberships m JOIN users x ON x.id=m.user_id WHERE x.github_id=$3 AND m.account_id=r.account_id AND m.role='admin')
 THEN 'policy: access paused'
 WHEN coalesce(u.jobs,0)>=r.concurrency_limit OR
 (SELECT count(*) FROM leases l JOIN credit_holds h ON h.lease_id=l.id WHERE h.payer=r.account_id AND l.removed_at IS NULL)>=a.concurrency_limit
 THEN 'policy: concurrency limit'
 WHEN b.runtime_seconds IS NULL OR b.cap_per_minute IS NULL OR
 least(ab.balance-ab.held,b.limit_microcredits-sp.spent-sp.held,9007199254740991)<ceil(b.runtime_seconds::numeric*b.cap_per_minute/60)
 THEN 'credits: insufficient budget or balance' ELSE '' END
 FROM scale_sets s JOIN repositories r ON s.repository_id=r.github_id JOIN installations i ON i.github_id=r.installation_id
 JOIN accounts a ON a.id=r.account_id JOIN account_balances ab ON ab.id=a.id
 LEFT JOIN budgets b ON b.repository_id=r.github_id LEFT JOIN repository_spending sp ON sp.repository_id=r.github_id
 LEFT JOIN usage u ON u.repository_id=r.github_id
 LEFT JOIN LATERAL (SELECT request_id,first_seen FROM github_requests WHERE s.available>0 AND set_id=s.id AND state='available'
 AND grant_key IS NULL AND available_epoch=s.listener_epoch AND available_until>clock_timestamp() ORDER BY first_seen,request_id LIMIT 1) g ON true
 WHERE s.id=ANY($1) AND s.retired_at IS NULL AND s.observed_epoch=$2 AND owns_worker(s.id,s.listener_pid)
 ORDER BY s.id`, n.ids, n.allocator, n.app.cfg.OperatorID)
	if err != nil {
		return false, err
	}
	var requests []scheduler.Demand
	var idle, discover []int64
	for rows.Next() {
		var d scheduler.Demand
		var queued bool
		if err := rows.Scan(&d.Repo, &d.Set, &d.Arch, &queued, &d.Used.CPU, &d.Used.Memory, &d.Used.Disk, &d.Request, &d.Since, &d.Blocked); err != nil {
			rows.Close()
			return false, err
		}
		if _, ok := scheduler.Place(d.Arch, slots); !ok && d.Blocked == "" {
			d.Blocked = "capacity: no eligible " + d.Arch + " slot"
		}
		if deficits[d.Set].missing > 0 {
			d.Request = 0
		} else if deficits[d.Set].pending {
			d.Blocked = "waiting for GitHub acquisition"
		} else {
			if d.Blocked == "" {
				discover = append(discover, d.Set)
			}
			if !queued || (d.Request == 0 && d.Blocked == "") {
				idle = append(idle, d.Set)
				continue
			}
		}
		requests = append(requests, d)
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	d, s, ok := scheduler.Choose(total, requests, slots)
	if !ok {
		if _, err := tx.Exec(ctx, `UPDATE scale_sets SET discover=(id=ANY($1)) IS TRUE
 WHERE id=ANY($2) AND discover IS DISTINCT FROM ((id=ANY($1)) IS TRUE)`, discover, n.ids); err != nil {
			return false, err
		}
		if _, err := tx.Exec(ctx, "UPDATE scale_sets SET wait_reason=NULL,waiting_since=NULL WHERE id=ANY($1) AND waiting_since IS NOT NULL", idle); err != nil {
			return false, err
		}
		for _, q := range requests {
			if _, err := tx.Exec(ctx, "UPDATE scale_sets SET wait_reason=$2,waiting_since=coalesce(waiting_since,$3) WHERE id=$1 AND wait_reason IS DISTINCT FROM $2", q.Set, q.Blocked, q.Since); err != nil {
				return false, err
			}
		}
		return false, nil
	}
	funded, err := scheduler.Reserve(ctx, tx, d.Set, d.Request, s.Candidate)
	if err != nil {
		return false, err
	}
	if !funded {
		return false, errRefresh
	}
	evidence := map[string]any{
		"signals": s.Signals, "score": s.Score(), "last_used": s.LastUsed,
		"device": s.Device, "slot": s.Slot, "share": d.Used.Share(total),
		"used": d.Used, "total": total, "since": d.Since, "epoch": n.allocator,
	}
	var id uuid.UUID
	if err = tx.QueryRow(ctx, `UPDATE leases SET placement=$3 WHERE device_id=$1 AND slot=$2 AND removed_at IS NULL RETURNING id`, s.Device, s.Slot, evidence).Scan(&id); err != nil {
		return false, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO pilot_runs(lease_id,device_id,network,authorized_at) VALUES($1,$2,true,CASE WHEN $3 THEN now() END)`, id, s.Device, d.Request == 0); err != nil {
		return false, err
	}
	if d.Request != 0 {
		_, err = tx.Exec(ctx, "UPDATE github_requests SET grant_key=$3 WHERE set_id=$1 AND request_id=$2", d.Set, d.Request, id.String())
	}
	return true, err
}
