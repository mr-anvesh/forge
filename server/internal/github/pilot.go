package github

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/mr-anvesh/forge/server/internal/credits"
	"github.com/mr-anvesh/forge/server/internal/protocol"
	"github.com/mr-anvesh/forge/server/internal/scheduler"
)

// Pilot pins the listener, allocator and authenticated gateway to one set
// and one numbered slot. No configuration means discovery only.
type Pilot struct {
	*DiscoverySlot
	app     *App
	set     Set
	device  string
	leader  int32
	wake    chan struct{}
	network *allocator
	id      uuid.UUID
}

func (a *App) StartPilot(ctx context.Context) (*Pilot, error) {
	p := &Pilot{app: a, device: a.cfg.PilotDevice, wake: make(chan struct{}, 1)}
	s := &p.set
	err := a.db.QueryRow(ctx, `SELECT s.id,s.github_id,r.github_id,r.full_name,r.installation_id,s.arch,e.epoch
 FROM scale_sets s JOIN repositories r ON r.github_id=s.repository_id
 JOIN memberships m ON m.account_id=r.account_id JOIN users u ON u.id=m.user_id
 CROSS JOIN allocator_epoch e JOIN devices d ON d.id=$2
 WHERE s.id=$1 AND s.retired_at IS NULL AND d.token_hash IS NOT NULL AND d.revoked_at IS NULL
 AND m.role='admin' AND u.github_id=$3 AND r.concurrency_limit=1
 AND NOT EXISTS (SELECT 1 FROM pilot_runs p JOIN leases l ON l.id=p.lease_id
 WHERE p.retired_at IS NULL AND (p.network OR l.set_id<>s.id OR p.device_id<>d.id))`, a.cfg.PilotSet, p.device, a.cfg.OperatorID).
		Scan(&s.ID, &s.RemoteID, &s.Repo.ID, &s.Repo.Name, &s.Repo.Installation, &s.Arch, &p.leader)
	if err != nil {
		return nil, errors.New("pilot requires one owned scale set, an enrolled device and no other active pilot")
	}
	p.DiscoverySlot, err = NewFundedSlot(a.db, []int64{s.ID}, p.device, 0, p.leader)
	if err != nil {
		return nil, err
	}
	a.grants = p
	return p, nil
}

const pilotCapacity = `SELECT EXISTS(
 SELECT 1 FROM devices d JOIN device_sessions ds ON ds.device_id=d.id AND ds.session_epoch=d.session_epoch
 JOIN calibrations c ON c.id=d.calibration_id JOIN allocator_epoch e ON e.epoch=$2
 JOIN scale_sets s ON s.id=$4 JOIN repositories r ON r.github_id=s.repository_id
 JOIN budgets b ON b.repository_id=r.github_id JOIN repository_spending sp ON sp.repository_id=r.github_id
 JOIN account_balances a ON a.id=r.account_id
 WHERE d.id=$1 AND NOT d.draining AND d.revoked_at IS NULL AND c.concurrency=1 AND c.arch=$3 AND c.valid_until>now()
 AND r.concurrency_limit=1 AND d.account_id=r.account_id
 AND least(a.balance-a.held,b.limit_microcredits-sp.spent-sp.held)>=ceil(b.runtime_seconds::numeric*b.cap_per_minute/60)
 AND b.runtime_seconds IS NOT NULL AND b.cap_per_minute IS NOT NULL
 AND ds.last_seen_at BETWEEN now()-interval '45 seconds' AND now() AND ds.inventory_seq=ds.last_seq
 AND ds.inventory->>'runner'='true' AND ds.inventory->>'accepting'='true'
 AND ds.inventory#>>'{limits,max_jobs}'='1' AND ds.inventory#>>'{limits,warm}' IN ('0','1')
 AND ds.heartbeat->>'capacity'='1' AND ds.heartbeat->>'arch'=c.arch
 AND ds.inventory->>'driver'=c.driver AND ds.inventory->>'template'=c.template
 AND NOT EXISTS(SELECT 1 FROM jsonb_array_elements(ds.inventory->'slots') item
 WHERE item->>'stage'<>'ready' OR item->>'claim' IS NOT NULL OR item->>'slot'<>'0')
 AND NOT EXISTS (SELECT 1 FROM pilot_runs WHERE retired_at IS NULL))`

func (p *Pilot) Capacity(ctx context.Context, s Set) (int, error) {
	if s != p.set {
		return 0, nil
	}
	var ok bool
	err := p.app.db.QueryRow(ctx, pilotCapacity, p.device, p.leader, s.Arch, s.ID).Scan(&ok)
	if err != nil {
		return 0, err
	}
	if !ok {
		// Keep the existing in-flight grant counted, never advertise a second.
		owner, err := p.owner(ctx, p.db)
		if err != nil || owner != s.ID {
			return 0, err
		}
	}
	return 1, nil
}

func (p *Pilot) Reserve(ctx context.Context, tx pgx.Tx, s Set, request int64) (string, error) {
	if s != p.set {
		return "", nil
	}
	var ok bool
	if err := tx.QueryRow(ctx, pilotCapacity, p.device, p.leader, s.Arch, s.ID).Scan(&ok); err != nil || !ok {
		return "", err
	}
	key, err := p.DiscoverySlot.Reserve(ctx, tx, s, request)
	if err != nil || key == "" {
		return "", err
	}
	// Recheck capability under the device lock taken by scheduler.Reserve.
	tag, err := tx.Exec(ctx, `INSERT INTO pilot_runs(lease_id,device_id)
 SELECT l.id,l.device_id FROM leases l JOIN device_sessions ds
 ON ds.device_id=l.device_id AND ds.session_epoch=l.session_epoch
 WHERE l.set_id=$1 AND l.request_id=$2 AND ds.inventory->>'runner'='true'
 AND ds.inventory#>>'{limits,max_jobs}'='1' AND ds.inventory#>>'{limits,warm}' IN ('0','1')`, s.ID, request)
	if err == nil && tag.RowsAffected() != 1 {
		return "", errors.New("pilot inventory changed during reservation")
	}
	return key, err
}

func (p *Pilot) notify() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

func (p *Pilot) Run(ctx context.Context) error {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for ctx.Err() == nil {
		step, cancel := context.WithTimeout(ctx, 30*time.Second)
		if err := p.reconcileRun(step); err != nil && ctx.Err() == nil {
			slog.Warn("pilot reconciliation deferred", "set", p.set.ID)
		}
		cancel()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		case <-p.wake:
		}
	}
	return ctx.Err()
}

// The immutable offer and command ID serve as the transactional outbox.
// Always return the same binding after a lost response. Network offers
// also require authorization against the current assigned deficit.
type runState struct {
	id                                                               uuid.UUID
	offer                                                            *protocol.Offer
	command, runner, vm, state, stage, name                          string
	session                                                          int32
	valid, expired, startupExpired, registerExpired, hardExpired     bool
	launched, delivered, withdrawn, seen, absent, matched, accepting bool
	running, finished, uncertain, confirmed                          bool
}

func (p *Pilot) transaction(ctx context.Context, fn func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, p.app.db, func(tx pgx.Tx) error {
		if p.network != nil {
			if err := p.network.check(ctx, tx); err != nil {
				return err
			}
		}
		return fn(tx)
	})
}

func (p *Pilot) state(ctx context.Context, tx pgx.Tx) (runState, error) {
	var r runState
	err := tx.QueryRow(ctx, `SELECT l.id,p.offer,p.command_id::text,l.runner_name,coalesce(p.vm,''),CASE WHEN g.state='completed' AND (p.launch_intent_at IS NULL OR s.assigned=0) THEN 'completed'
 WHEN $9 AND p.authorized_at IS NOT NULL THEN 'assigned'
 WHEN $9 AND g.state='assigned' THEN 'waiting' ELSE coalesce(g.state,'waiting') END,
 coalesce(v.slot->>'stage',''),coalesce(v.slot->>'vm',''),l.session_epoch,
 (l.leader_epoch=$3 AND e.epoch=$3 AND d.session_epoch=l.session_epoch AND dslt.generation=l.generation
 AND NOT d.draining AND d.revoked_at IS NULL AND d.token_hash IS NOT NULL AND d.calibration_id=h.calibration_id
 AND NOT repo.access_paused AND i.suspended_at IS NULL AND s.retired_at IS NULL
 AND d.account_id=h.contributor AND repo.account_id=h.payer
 AND EXISTS(SELECT 1 FROM memberships m JOIN users u ON u.id=m.user_id
 WHERE m.account_id=h.payer AND u.github_id=$8 AND m.role='admin')
 AND s.github_id=$4 AND repo.installation_id=$5 AND repo.full_name=$6 AND s.arch=$7
 AND l.removed_at IS NULL AND EXISTS(SELECT 1 FROM open_holds WHERE lease_id=l.id)) IS TRUE,
 now()>=l.offer_by, now()>=l.startup_by,(now()>=l.register_by AND p.started_at IS NULL),now()>=l.runtime_by,
 p.launch_intent_at IS NOT NULL,p.delivery_at IS NOT NULL,p.withdrawn_at IS NOT NULL,
 p.withdrawal_seen_at IS NOT NULL,
 NOT EXISTS(SELECT 1 FROM jsonb_array_elements(ds.inventory->'slots') item
 WHERE item->>'vm'=p.vm OR item->'claim'->>'lease_id'=l.id::text OR item->>'stage'='quarantined'),
 (v.slot->'claim'->>'lease_id'=l.id::text AND v.slot->'claim'->>'command_id'=p.command_id::text
 AND v.slot->'claim'->>'generation'=l.generation::text AND v.slot->'claim'->>'deadline'=floor(extract(epoch FROM l.runtime_by))::bigint::text
 AND (p.vm IS NULL OR v.slot->>'vm'=p.vm)) IS TRUE,
 (ds.last_seen_at BETWEEN now()-interval '45 seconds' AND now() AND ds.inventory->>'accepting'='true'
 AND ds.inventory->>'runner'='true' AND (ds.inventory#>>'{limits,max_jobs}')::bigint=c.concurrency
 AND ($9 OR (c.concurrency=1 AND ds.inventory#>>'{limits,warm}' IN ('0','1')))
 AND ds.heartbeat->>'arch'=c.arch AND c.arch=s.arch
 AND ds.inventory->>'driver'=c.driver AND ds.inventory->>'template'=c.template
 AND ds.heartbeat->>'driver'=c.driver AND ds.heartbeat->>'template'=c.template
 AND (ds.heartbeat->>'capacity')::int BETWEEN l.slot+1 AND c.concurrency AND c.valid_until>now()
 AND jsonb_array_length(ds.inventory->'slots')<=c.concurrency) IS TRUE,
 EXISTS(SELECT 1 FROM github_requests x WHERE x.set_id=l.set_id AND x.runner_name=l.runner_name
 AND x.runner_id=p.runner_id AND x.state='running'),
 EXISTS(SELECT 1 FROM github_requests x WHERE x.set_id=l.set_id AND x.runner_name=l.runner_name
 AND x.runner_id=p.runner_id AND x.state='completed'),
 (p.launch_intent_at IS NOT NULL AND p.delivery_at IS NULL AND p.launch_intent_at<now()-interval '30 seconds'),
 (NOT $9 OR (s.observed_epoch=$3 AND owns_worker(s.id,s.listener_pid) AND s.assigned>0)) IS TRUE
 FROM pilot_runs p JOIN leases l ON l.id=p.lease_id LEFT JOIN github_requests g USING(set_id,request_id)
 JOIN scale_sets s ON s.id=l.set_id JOIN repositories repo ON repo.github_id=l.repository_id
 JOIN installations i ON i.github_id=repo.installation_id JOIN credit_holds h ON h.lease_id=l.id
 JOIN calibrations c ON c.id=h.calibration_id JOIN devices d ON d.id=l.device_id
 JOIN device_slots dslt ON dslt.device_id=d.id AND dslt.slot=l.slot CROSS JOIN allocator_epoch e
 LEFT JOIN device_sessions ds ON ds.device_id=d.id AND ds.session_epoch=d.session_epoch
 LEFT JOIN LATERAL (SELECT item AS slot FROM jsonb_array_elements(ds.inventory->'slots') item WHERE item->>'slot'=l.slot::text) v ON true
 WHERE p.retired_at IS NULL AND l.set_id=$1 AND p.device_id=$2 AND l.device_id=p.device_id AND (CASE WHEN $9 THEN l.id=$10 ELSE l.slot=0 END)
 FOR UPDATE OF p`, p.set.ID, p.device, p.leader, p.set.RemoteID, p.set.Repo.Installation, p.set.Repo.Name, p.set.Arch, p.app.cfg.OperatorID, p.network != nil, p.id).
		Scan(&r.id, &r.offer, &r.command, &r.runner, &r.vm, &r.state, &r.stage, &r.name, &r.session, &r.valid, &r.expired, &r.startupExpired, &r.registerExpired, &r.hardExpired, &r.launched, &r.delivered, &r.withdrawn, &r.seen, &r.absent, &r.matched, &r.accepting, &r.running, &r.finished, &r.uncertain, &r.confirmed)
	return r, err
}

func (p *Pilot) offer(ctx context.Context, tx pgx.Tx, r *runState) error {
	o := protocol.Offer{CommandID: r.command, LeaseID: r.id.String(), LeaderEpoch: p.leader}
	o.Header = protocol.Header{V: 1, Type: "offer", DeviceID: p.device}
	o.SessionEpoch = r.session
	var expires, deadline time.Time
	err := tx.QueryRow(ctx, `SELECT l.slot,l.generation,l.offer_by,l.runtime_by,h.quote_id::text,h.amount,c.arch,c.template,c.vcpu,c.memory_mib,c.disk_gib
 FROM leases l JOIN open_holds h ON h.lease_id=l.id JOIN calibrations c ON c.id=h.calibration_id WHERE l.id=$1`, r.id).
		Scan(&o.Slot, &o.Generation, &expires, &deadline, &o.QuoteID, &o.MaxMicrocredits, &o.Arch, &o.Template, &o.VCPU, &o.MemoryMiB, &o.DiskGiB)
	if err != nil {
		return err
	}
	o.OfferExpiresAt = expires.UTC().Format(time.RFC3339)
	o.HardDeadline = deadline.UTC().Format(time.RFC3339)
	r.offer = &o
	_, err = tx.Exec(ctx, "UPDATE pilot_runs SET offer=$2,offered_at=now() WHERE lease_id=$1", r.id, o)
	return err
}

func withdraw(ctx context.Context, tx pgx.Tx, r runState) error {
	if !r.launched {
		reason := "no_start"
		if r.matched && r.accepting && (r.stage == "quarantined" || r.stage == "retiring") && r.state != "completed" {
			reason = "host_failure"
		}
		if _, err := credits.Release(ctx, tx, r.id, reason); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, "UPDATE pilot_runs SET withdrawn_at=coalesce(withdrawn_at,now()) WHERE lease_id=$1", r.id); err != nil {
		return err
	}
	if r.offer == nil {
		return scheduler.ConfirmRemoved(ctx, tx, r.id)
	}
	return nil
}

// Dispatch runs after a validated inventory update on the enrolled socket.
// A claimed ready VM is the agent's durable guest_ready receipt.
func (p *Pilot) Dispatch(ctx context.Context, device string, epoch int32) (*protocol.Offer, *protocol.Launch, error) {
	if device != p.device {
		return nil, nil, nil
	}
	r, ready, err := p.syncRun(ctx, device, epoch)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil || r.withdrawn {
		return nil, nil, err
	}
	if ready {
		launch, err := p.launch(ctx, r)
		if err != nil {
			return nil, nil, err
		}
		return r.offer, launch, nil
	}
	if r.offer != nil {
		r.offer.SessionEpoch = epoch
	}
	return r.offer, nil, nil
}

func (p *Pilot) syncRun(ctx context.Context, device string, epoch int32) (runState, bool, error) {
	var ready bool
	var r runState
	err := p.transaction(ctx, func(tx pgx.Tx) error {
		var err error
		r, err = p.state(ctx, tx)
		if err != nil {
			return err
		}
		var current bool
		if err = tx.QueryRow(ctx, "SELECT session_epoch=$2 AND revoked_at IS NULL FROM devices WHERE id=$1", device, epoch).Scan(&current); err != nil {
			return err
		}
		if !current {
			return protocol.ErrInvalid
		}
		if r.withdrawn {
			// First send an empty snapshot. Only a subsequent inventory may
			// acknowledge removal, including when a claim response was lost.
			if r.seen && r.absent {
				return scheduler.ConfirmRemoved(ctx, tx, r.id)
			}
			_, err = tx.Exec(ctx, "UPDATE pilot_runs SET withdrawal_seen_at=now() WHERE lease_id=$1", r.id)
			return err
		}
		if r.stop() || (r.offer != nil && !r.launched && (!r.accepting || r.vm != "" && !r.matched)) ||
			(r.matched && (r.stage == "retiring" || r.stage == "quarantined")) || (r.launched && !r.matched) {
			r.withdrawn = true
			return withdraw(ctx, tx, r)
		}
		if r.offer == nil {
			if r.confirmed && r.valid && r.accepting && r.state == "assigned" && !r.expired && (r.stage == "" || r.stage == "ready" || p.network != nil && (r.stage == "pending" || r.stage == "starting" || r.stage == "checking")) {
				return p.offer(ctx, tx, &r)
			}
			return nil
		}
		if !r.matched {
			if r.expired {
				r.withdrawn = true
				return withdraw(ctx, tx, r)
			}
			return nil
		}
		if r.vm == "" {
			r.vm = r.name
			if _, err = tx.Exec(ctx, "UPDATE pilot_runs SET vm=$2,claimed_at=now() WHERE lease_id=$1", r.id, r.vm); err != nil {
				return err
			}
		}
		if r.stage == "running" && r.delivered {
			_, err = tx.Exec(ctx, "UPDATE pilot_runs SET started_at=coalesce(started_at,now()) WHERE lease_id=$1", r.id)
			return err
		}
		ready = r.confirmed && r.stage == "ready" && !r.launched && r.state == "assigned"
		return nil
	})
	return r, ready, err
}

func (r runState) stop() bool {
	if r.launched {
		// A different request can run on the registered runner.
		return r.hardExpired || r.finished || r.uncertain || (!r.running && (r.registerExpired || r.state == "completed"))
	}
	return !r.valid || r.state == "completed" || r.startupExpired || (r.expired && r.offer == nil)
}

// Validate access outside row locks. Recheck the exact binding on both
// sides of the non-repeatable GitHub call. A failed write is ambiguous.
func (p *Pilot) launch(ctx context.Context, r runState) (*protocol.Launch, error) {
	client, err := p.app.reconcile(ctx, p.set)
	if err != nil {
		return nil, err
	}
	record := func(id int64) error {
		return p.transaction(ctx, func(tx pgx.Tx) error {
			current, err := p.state(ctx, tx)
			if err != nil {
				return err
			}
			if current.id != r.id || !current.confirmed || !current.valid || current.withdrawn || current.vm != r.vm || !current.matched ||
				!current.accepting || current.stage != "ready" || current.state != "assigned" || current.startupExpired ||
				current.launched != (id != 0) || current.delivered {
				return errConflict
			}
			if id == 0 {
				_, err = tx.Exec(ctx, "UPDATE pilot_runs SET launch_intent_at=clock_timestamp() WHERE lease_id=$1", r.id)
			} else {
				_, err = tx.Exec(ctx, "UPDATE pilot_runs SET delivery_at=clock_timestamp(),runner_id=$2 WHERE lease_id=$1", r.id, id)
			}
			return err
		})
	}
	if err = record(0); err != nil {
		return nil, err
	}
	adapter := stream{set: p.set, client: client}
	reg, err := adapter.JIT(ctx, p.set.ID, r.runner)
	if err != nil {
		p.app.api.throttle(err)
		return nil, errors.New("runner registration uncertain")
	}
	if err = record(reg.ID); err != nil {
		return nil, err
	}
	slog.Info("launch delivery authorized", "lease_id", r.id, "command_id", r.command, "runner_id", reg.ID)
	return &protocol.Launch{CommandID: r.command, VM: r.vm, Config: reg.Config}, nil
}
