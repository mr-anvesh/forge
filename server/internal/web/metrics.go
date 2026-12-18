package web

import (
	"context"
	"crypto/subtle"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// A single database snapshot keeps the gauges mutually consistent. Metric
// names and types are fixed; no device, repository or runner labels.
const metricsSQL = `WITH active AS (
 SELECT s.* FROM devices d JOIN device_sessions s ON s.device_id=d.id AND s.session_epoch=d.session_epoch
 WHERE d.token_hash IS NOT NULL AND d.revoked_at IS NULL AND s.last_seen_at BETWEEN now()-interval '45 seconds' AND now()
), usage AS (
 SELECT count(*) FILTER(WHERE kind='host_failure') failures,count(*) FILTER(WHERE kind IN ('host_failure','usage')) outcomes,
 max(extract(epoch FROM created_at-completed_at)) FILTER(WHERE kind='usage') lag FROM ledger_transactions
 WHERE created_at>now()-interval '24 hours'
), launch AS (
 SELECT count(*) FILTER(WHERE l.startup_path='warm' AND p.claimed_at IS NOT NULL) warm,
 count(*) FILTER(WHERE l.startup_path='cold' AND p.claimed_at IS NOT NULL) cold,
 count(*) FILTER(WHERE p.launch_intent_at IS NOT NULL AND p.retired_at IS NULL
 AND (l.removed_at IS NOT NULL OR l.runtime_by<now() OR (p.delivery_at IS NULL AND p.launch_intent_at<now()-interval '30 seconds'))) orphans,
 percentile_cont(0.95) WITHIN GROUP(ORDER BY extract(epoch FROM p.started_at-l.reserved_at))
 FILTER(WHERE l.startup_path='cold' AND p.started_at>now()-interval '24 hours') startup
 FROM leases l JOIN pilot_runs p ON p.lease_id=l.id
)
SELECT k,v FROM usage,launch,LATERAL (VALUES
 ('queue_age_seconds',coalesce((SELECT max(extract(epoch FROM now()-waiting_since)) FROM scale_sets WHERE retired_at IS NULL),0)::text),
 ('warm_hits_total',warm::text),('on_demand_starts_total',cold::text),
 ('refill_seconds_sum',coalesce((SELECT sum(refill_seconds) FROM device_sessions),0)::text),
 ('refill_seconds_count',coalesce((SELECT sum(refill_count) FROM device_sessions),0)::text),
 ('vm_memory_growth_bytes',coalesce((SELECT sum((inventory#>>'{growth,memory_bytes}')::bigint) FROM active),0)::text),
 ('vm_disk_growth_bytes',coalesce((SELECT sum((inventory#>>'{growth,disk_bytes}')::bigint) FROM active),0)::text),
 ('vm_samples',coalesce((SELECT sum((inventory#>>'{growth,samples}')::int) FROM active),0)::text),
 ('quarantined_slots',(SELECT count(*) FROM active,jsonb_array_elements(inventory->'slots') v WHERE v->>'stage'='quarantined')::text),
 ('interruption_ratio',coalesce(failures::numeric/nullif(outcomes,0),0)::text),
 ('orphan_runners',orphans::text),('cold_start_p95_seconds',coalesce(startup,0)::text),
 ('settlement_lag_seconds',greatest(0,lag)::text),
 ('overdue_holds',(SELECT count(*) FROM open_holds h JOIN leases l ON l.id=h.lease_id WHERE l.reconcile_by<now())::text),
 ('ledger_balance_microcredits',coalesce((SELECT sum(delta) FROM postings),0)::text)
) m(k,v)`

func Metrics(db *pgxpool.Pool, token string) Register {
	return func(mux *http.ServeMux) {
		if token == "" {
			return
		}
		mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
				http.Error(w, "Unauthorized", 401)
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
			defer cancel()
			rows, err := db.Query(ctx, metricsSQL)
			if err != nil {
				http.Error(w, "Metrics unavailable", 503)
				return
			}
			defer rows.Close()
			var body strings.Builder
			for rows.Next() {
				var name, value string
				if err := rows.Scan(&name, &value); err != nil {
					http.Error(w, "Metrics unavailable", 503)
					return
				}
				kind := "gauge"
				if strings.HasSuffix(name, "_total") || strings.HasPrefix(name, "refill_seconds_") {
					kind = "counter"
				}
				fmt.Fprintf(&body, "# TYPE forge_%s %s\nforge_%s %s\n", name, kind, name, value)
			}
			if rows.Err() != nil {
				http.Error(w, "Metrics unavailable", 503)
				return
			}
			w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
			_, _ = w.Write([]byte(body.String()))
		})
	}
}
