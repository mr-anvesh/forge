package scheduler

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/mr-anvesh/forge/server/internal/pricing"
)

// Use the same snapshot for occupied and vacant capacity. A stale device
// contributes no supply. Its outstanding leases still count toward usage.
func Inventory(ctx context.Context, tx pgx.Tx, leader int32) (Resources, []Slot, error) {
	rows, err := tx.Query(ctx, `
 WITH nodes AS (
 SELECT d.id,d.session_epoch,s.inventory_revision,s.round_trip_ms,c.id calibration,c.arch,
 (s.heartbeat->>'capacity')::int capacity,s.inventory,c.vcpu,c.memory_mib+512 memory,c.disk_gib,
 p.reference_ns,c.median_ns
 FROM devices d JOIN device_sessions s ON s.device_id=d.id AND s.session_epoch=d.session_epoch
 JOIN calibrations c ON c.id=d.calibration_id JOIN pricing_versions p ON p.id=c.version
 WHERE NOT d.draining AND d.revoked_at IS NULL AND d.token_hash IS NOT NULL AND d.account_id IS NOT NULL
 AND s.last_seen_at BETWEEN now()-interval '45 seconds' AND now() AND s.inventory_seq=s.last_seq AND s.inventory_revision>0
 AND s.inventory->>'runner'='true' AND s.inventory->>'accepting'='true'
 AND (s.inventory#>>'{limits,ac_only}' IS DISTINCT FROM 'true' OR s.inventory->>'power'='ac')
 AND s.heartbeat->>'arch'=c.arch AND s.inventory->>'template'=c.template AND s.heartbeat->>'template'=c.template
 AND s.inventory->>'driver'=c.driver AND s.heartbeat->>'driver'=c.driver
 AND c.concurrency<=8 AND c.measured_at<=now() AND c.valid_until>now() AND p.model=$1 AND p.suite=$2
 AND (s.heartbeat->>'capacity')::int BETWEEN 1 AND c.concurrency
 AND (s.inventory#>>'{limits,max_jobs}')::bigint=c.concurrency
 AND (s.inventory#>>'{limits,cpu}')::bigint>=c.vcpu*c.concurrency
 AND (s.inventory#>>'{limits,memory_mib}')::bigint>=(c.memory_mib+512)*c.concurrency
 AND (s.inventory#>>'{limits,disk_gib}')::bigint>=c.disk_gib*(1+c.concurrency)
 AND NOT EXISTS(SELECT FROM jsonb_array_elements(s.inventory->'slots') v WHERE v->>'stage'='quarantined'
   OR (v->>'slot')::int >= (s.heartbeat->>'capacity')::int)
 ), history AS (
 SELECT l.device_id,max(l.reserved_at) last_used,
 count(*) FILTER(WHERE t.kind='host_failure') failures,
 count(*) FILTER(WHERE t.kind IN ('usage','host_failure')) outcomes,
 avg(extract(epoch FROM p.started_at-p.delivery_at)) startup,
 sum(extract(epoch FROM least(coalesce(l.removed_at,now()),now())-greatest(l.reserved_at,now()-interval '1 hour')))
 FILTER(WHERE l.removed_at IS NULL OR l.removed_at>now()-interval '1 hour') service,
 count(*) FILTER(WHERE l.removed_at IS NULL) busy,
 bool_or(l.removed_at IS NULL AND p.started_at IS NULL) booting,
 max(p.withdrawn_at) FILTER(WHERE t.kind IN ('no_start','host_failure') AND p.offered_at IS NOT NULL) failed_at
 FROM leases l LEFT JOIN pilot_runs p ON p.lease_id=l.id LEFT JOIN ledger_transactions t ON t.lease_id=l.id
 WHERE l.removed_at IS NULL OR l.removed_at>now()-interval '30 days' GROUP BY l.device_id
 )
 SELECT n.id,n.session_epoch,n.inventory_revision,n.calibration,n.arch,n.capacity,n.vcpu,n.memory,n.disk_gib,
 n.reference_ns,n.median_ns,k,coalesce(v->>'stage','vacant'),h.last_used,
 coalesce(1-h.failures::float8/nullif(h.outcomes,0),0.5),coalesce(h.startup::float8,-1),coalesce(n.round_trip_ms,-1),
 coalesce(h.service::float8,0),coalesce(h.busy,0),
 (v->>'claim' IS NULL AND l.id IS NULL AND a.slot IS NULL AND (v->>'stage'='ready' OR NOT coalesce(h.booting,false)) IS TRUE
 AND (h.failed_at IS NULL OR h.failed_at<now()-interval '15 seconds'*power(2,least(h.failures,4))))
 FROM nodes n CROSS JOIN LATERAL generate_series(0,n.capacity-1) k
 LEFT JOIN LATERAL jsonb_array_elements(n.inventory->'slots') v ON (v->>'slot')::int=k
 LEFT JOIN history h ON h.device_id=n.id LEFT JOIN leases l ON l.device_id=n.id AND l.slot=k AND l.removed_at IS NULL
 LEFT JOIN device_assignments a ON a.device_id=n.id AND a.slot=k`, pricing.Version, pricing.Suite)
	if err != nil {
		return Resources{}, nil, err
	}
	defer rows.Close()
	var total Resources
	var slots []Slot
	for rows.Next() {
		var s Slot
		var capacity, busy int64
		var size Resources
		var stage string
		var last *time.Time
		var startup, latency, service float64
		var eligible bool
		terms := pricing.Terms{Suite: pricing.Suite}
		if err := rows.Scan(&s.Device, &s.Session, &s.Revision, &s.Calibration, &s.Arch, &capacity, &size.CPU, &size.Memory, &size.Disk,
			&terms.Reference, &terms.Device, &s.Slot, &stage, &last, &s.Reliability, &startup, &latency, &service, &busy, &eligible); err != nil {
			return total, nil, err
		}
		if _, err := terms.Rate(); err != nil {
			continue
		}
		total.CPU += size.CPU
		total.Memory += size.Memory
		total.Disk += size.Disk
		if !eligible {
			continue
		}
		switch stage {
		case "ready":
			s.Locality = 1
		case "pending", "starting", "checking":
			s.Locality = .5
		case "vacant":
		default:
			continue
		}
		if last != nil {
			s.LastUsed = *last
		}
		s.Leader = leader
		s.NetworkMode = true
		// All slots have the same shape. Pack into the smallest residual
		// capacity. Recent service is measured in slot-seconds over one hour.
		s.Fit = 1 / float64(max(1, capacity-busy))
		s.Fairness = unit(1 - service/(3600*float64(capacity)))
		// A 100 ms round trip receives a neutral rating. Blend in the
		// observed time from delivery to runner startup when available.
		s.Network = .5
		if latency >= 0 {
			s.Network = 100 / (100 + latency)
		}
		if startup >= 0 {
			s.Network = (s.Network + unit(1-startup/90)) / 2
		}
		slots = append(slots, s)
	}
	return total, slots, rows.Err()
}
