// Package scheduler ranks network demand and commits funded reservations.
package scheduler

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/mr-anvesh/forge/server/internal/credits"
	"github.com/mr-anvesh/forge/server/internal/pricing"
)

// A candidate is only a hint. Never refresh a leader's epoch on its behalf.
type Candidate struct {
	Device                string
	Slot, Leader, Session int32
	Revision, Calibration int64
	NetworkMode           bool
}

// Snapshot selects the current inventory for a preselected physical slot.
func Snapshot(ctx context.Context, tx pgx.Tx, device string, slot, leader int32) (Candidate, error) {
	c := Candidate{Device: device, Slot: slot, Leader: leader}
	err := tx.QueryRow(ctx, `SELECT d.session_epoch,s.inventory_revision,d.calibration_id
   FROM devices d JOIN device_sessions s ON s.device_id=d.id AND s.session_epoch=d.session_epoch
   WHERE d.id=$1 AND d.calibration_id IS NOT NULL AND NOT d.draining AND d.revoked_at IS NULL`, device).
		Scan(&c.Session, &c.Revision, &c.Calibration)
	return c, err
}

// Reserve locks the set, optional acquisition request, accounts and slot.
// A zero request is reserved for an already assigned network deficit.
// The caller commits the outbox in this transaction before contacting GitHub.
func Reserve(ctx context.Context, tx pgx.Tx, set, request int64, c Candidate) (bool, error) {
	if c.Slot < 0 || c.Slot >= 32 || c.Revision <= 0 {
		return false, nil
	}
	err := reserve(ctx, tx, set, request, c)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func reserve(ctx context.Context, tx pgx.Tx, set, request int64, c Candidate) error {
	var payer, contributor, repo int64
	var arch string
	err := tx.QueryRow(ctx, `SELECT r.account_id,d.account_id,r.github_id,s.arch
    FROM scale_sets s JOIN repositories r ON r.github_id=s.repository_id
    JOIN devices d ON d.id=$3
    JOIN allocator_epoch e ON e.epoch=$4
    WHERE s.id=$1 AND s.retired_at IS NULL
      AND d.account_id IS NOT NULL AND r.account_id>0
    AND ($2::bigint>0 OR $5) AND (NOT $5 OR owns_worker(0,e.owner_pid)) FOR SHARE OF e FOR UPDATE OF s`, set, request, c.Device, c.Leader, c.NetworkMode).Scan(&payer, &contributor, &repo, &arch)
	if err != nil {
		return err
	}
	if request != 0 {
		if err = tx.QueryRow(ctx, `SELECT request_id FROM github_requests WHERE set_id=$1 AND request_id=$2 AND state='available'
 AND grant_key IS NULL AND (NOT $3 OR available_until>clock_timestamp()) FOR UPDATE`, set, request, c.NetworkMode).Scan(&request); err != nil {
			return err
		}
	}
	if err = credits.LockAccounts(ctx, tx, payer, contributor); err != nil {
		return err
	}
	var concurrency, reconcileSeconds int32
	var terms pricing.Terms
	err = tx.QueryRow(ctx, `SELECT r.concurrency_limit,r.reconciliation_seconds,b.runtime_seconds,b.cap_per_minute
    FROM repositories r JOIN installations i ON i.github_id=r.installation_id
    JOIN budgets b ON b.repository_id=r.github_id
    WHERE r.github_id=$1 AND r.account_id=$2 AND NOT r.access_paused AND i.suspended_at IS NULL
      AND b.runtime_seconds IS NOT NULL AND b.cap_per_minute IS NOT NULL
    FOR UPDATE OF r,b FOR SHARE OF i`, repo, payer).Scan(&concurrency, &reconcileSeconds, &terms.RuntimeSeconds, &terms.CapPerMinute)
	if err != nil {
		return err
	}
	hold, err := terms.Hold()
	if err != nil {
		return err
	}

	var funded bool
	err = tx.QueryRow(ctx, `SELECT a.balance-a.held >= $3 AND b.limit_microcredits-p.spent-p.held >= $3
      AND (SELECT count(*) FROM leases WHERE repository_id=$2 AND removed_at IS NULL)<$4
    AND (SELECT count(*) FROM leases l JOIN credit_holds h ON h.lease_id=l.id WHERE h.payer=$1 AND l.removed_at IS NULL)
         <(SELECT concurrency_limit FROM accounts WHERE id=$1)
    FROM account_balances a, budgets b JOIN repository_spending p USING(repository_id)
    WHERE a.id=$1 AND b.repository_id=$2`, payer, repo, hold, concurrency).Scan(&funded)
	if err != nil {
		return err
	}
	if !funded {
		return pgx.ErrNoRows
	}

	// Serialize with reconnect, revocation, inventory sync and heartbeat. Check
	// the exact inventory/heartbeat pair, not just an old accepting snapshot.
	var path string
	err = tx.QueryRow(ctx, `SELECT p.suite,p.reference_ns,b.median_ns,
 coalesce((SELECT CASE WHEN v->>'stage'='ready' THEN 'warm' ELSE 'preparing' END
 FROM jsonb_array_elements(s.inventory->'slots') v WHERE (v->>'slot')::int=$7),'cold')
    FROM devices d JOIN device_sessions s ON s.device_id=d.id AND s.session_epoch=d.session_epoch
    JOIN calibrations b ON b.id=d.calibration_id JOIN pricing_versions p ON p.id=b.version
    WHERE d.id=$1 AND d.session_epoch=$2 AND s.inventory_revision=$3 AND s.inventory_seq=s.last_seq
      AND d.account_id=$4 AND d.calibration_id=$5 AND NOT d.draining AND d.revoked_at IS NULL AND d.token_hash IS NOT NULL
      AND s.last_seen_at BETWEEN clock_timestamp()-interval '45 seconds' AND clock_timestamp()
      AND (NOT $10 OR (s.inventory->>'runner'='true' AND
      (s.inventory#>>'{limits,ac_only}' IS DISTINCT FROM 'true' OR s.inventory->>'power'='ac')))
      AND s.inventory->>'accepting'='true' AND b.arch=$6 AND s.heartbeat->>'arch'=b.arch
      AND s.inventory->>'template'=b.template AND s.heartbeat->>'template'=b.template
      AND s.inventory->>'driver'=b.driver AND s.heartbeat->>'driver'=b.driver
      AND (s.inventory#>>'{limits,max_jobs}')::bigint=b.concurrency
      AND (s.heartbeat->>'capacity')::int BETWEEN $7+1 AND b.concurrency
      AND (s.inventory#>>'{limits,cpu}')::bigint >= b.vcpu*b.concurrency
      AND (s.inventory#>>'{limits,memory_mib}')::bigint >= (b.memory_mib+512)*b.concurrency
      AND (s.inventory#>>'{limits,disk_gib}')::bigint >= b.disk_gib*(1+b.concurrency)
      AND NOT EXISTS(SELECT 1 FROM jsonb_array_elements(s.inventory->'slots') v
        WHERE v->>'stage'='quarantined' OR ((v->>'slot')::int=$7
          AND ((v->>'stage'<>'ready' AND NOT ($10 AND v->>'stage' IN ('pending','starting','checking'))) OR v->>'claim' IS NOT NULL)))
      AND b.measured_at<=clock_timestamp() AND b.valid_until>clock_timestamp()
      AND p.model=$8 AND p.suite=$9
    FOR UPDATE OF d,s`, c.Device, c.Session, c.Revision, contributor, c.Calibration, arch, c.Slot, pricing.Version, pricing.Suite, c.NetworkMode).
		Scan(&terms.Suite, &terms.Reference, &terms.Device, &path)
	if err != nil {
		return err
	}
	if _, err = terms.Rate(); err != nil {
		return err
	}

	// The device lock serializes even creation of the first slot row. Check
	// occupancy in a separate statement to see a competing writer's commit.
	var occupied bool
	err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM leases WHERE device_id=$1 AND slot=$2 AND removed_at IS NULL)
    OR EXISTS(SELECT 1 FROM device_assignments WHERE device_id=$1 AND slot=$2)`, c.Device, c.Slot).Scan(&occupied)
	if err != nil {
		return err
	}
	if occupied {
		return pgx.ErrNoRows
	}
	var generation int32
	err = tx.QueryRow(ctx, `INSERT INTO device_slots(device_id,slot,generation) VALUES($1,$2,1)
   ON CONFLICT(device_id,slot) DO UPDATE SET generation=device_slots.generation+1
   RETURNING generation`, c.Device, c.Slot).Scan(&generation)
	if err != nil {
		return err
	}

	id := uuid.New()
	var now time.Time
	if err = tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&now); err != nil {
		return err
	}
	offer := now.Add(time.Minute)
	startup := offer.Add(5 * time.Minute)
	if c.NetworkMode {
		startup = offer.Add(90 * time.Second)
	}
	register := startup.Add(2 * time.Minute)
	runtime := register.Add(time.Duration(terms.RuntimeSeconds) * time.Second)
	_, err = tx.Exec(ctx, `INSERT INTO leases(id,set_id,request_id,repository_id,device_id,slot,generation,
    leader_epoch,session_epoch,inventory_revision,runner_name,reserved_at,offer_by,startup_by,register_by,runtime_by,reconcile_by,startup_path)
    VALUES($1,$2,nullif($3::bigint,0),$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18)`,
		id, set, request, repo, c.Device, c.Slot, generation, c.Leader, c.Session, c.Revision, "forge-"+id.String(),
		now, offer, startup, register, runtime, runtime.Add(time.Duration(reconcileSeconds)*time.Second), path)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO credit_holds(lease_id,calibration_id,payer,contributor,runtime_seconds,cap_per_minute,amount,policy,history_cutoff)
    VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, id, c.Calibration, payer, contributor, terms.RuntimeSeconds, terms.CapPerMinute, hold, pricing.Hybrid, now)
	return err
}

// ConfirmRemoved is an independent, idempotent cleanup acknowledgement.
// Only call after verifying absence of the exact VM or that no offer was sent.
// A delayed acknowledgement cannot close a later occupant of the slot.
func ConfirmRemoved(ctx context.Context, tx pgx.Tx, lease uuid.UUID) error {
	tag, err := tx.Exec(ctx, `UPDATE leases SET removed_at=coalesce(removed_at,clock_timestamp())
   WHERE id=$1 AND NOT EXISTS (SELECT 1 FROM device_assignments a WHERE a.device_id=leases.device_id
     AND a.slot=leases.slot AND a.offer->>'lease_id'=leases.id::text)`, lease)
	if err == nil && tag.RowsAffected() != 1 {
		return errors.New("unknown lease or active assignment")
	}
	return err
}
