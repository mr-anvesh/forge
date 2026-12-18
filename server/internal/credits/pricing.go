package credits

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/mr-anvesh/forge/server/internal/pricing"
)

// The REST-confirmed attempt is already locked and linked to this lease.
// Never infer a matrix cell from queue order or the acquisition request.
func price(ctx context.Context, tx pgx.Tx, lease uuid.UUID, job Attempt, terms pricing.Terms, start, finish time.Time, outcome string) (int64, error) {
	var policy string
	var cutoff time.Time
	var environment []byte
	var traceID *int64
	var trace pricing.Trace
	err := tx.QueryRow(ctx, `
 SELECT h.policy,coalesce(h.history_cutoff,l.reserved_at),
 jsonb_build_array(c.version,c.arch,c.driver,c.template,c.vcpu,c.memory_mib,c.disk_gib,c.concurrency),
 w.id,coalesce(w.component,''),coalesce(w.fraction,0),coalesce(w.reference_seconds,0)
 FROM credit_holds h JOIN leases l ON l.id=h.lease_id JOIN calibrations c ON c.id=h.calibration_id
 JOIN github_jobs j ON j.repository_id=l.repository_id AND j.run_id=$2 AND j.attempt=$3 AND j.job_id=$4
 LEFT JOIN LATERAL (SELECT * FROM workload_traces t WHERE t.repository_id=j.repository_id
 AND t.workflow_name=j.workflow_name AND t.head_sha=j.head_sha AND t.job_name=j.job_name
 AND t.created_at<h.history_cutoff
 AND NOT EXISTS(SELECT FROM github_jobs sibling WHERE sibling.repository_id=j.repository_id
 AND sibling.run_id=j.run_id AND sibling.attempt=j.attempt AND sibling.job_id<>j.job_id AND sibling.job_name=j.job_name)
 ORDER BY t.created_at DESC,t.id DESC LIMIT 1) w ON true
 WHERE h.lease_id=$1`, lease, job.Run, job.Number, job.Job).Scan(&policy, &cutoff, &environment, &traceID, &trace.Component, &trace.Fraction, &trace.ReferenceSeconds)
	if err != nil {
		return 0, err
	}
	var samples []pricing.Sample
	// A trace ID fixes repository, revision, expanded job, variant and input
	// cohort. Reversals, other environments and related retries cannot train it.
	if traceID != nil && outcome == "success" {
		rows, err := tx.Query(ctx, `
 SELECT device_id,calculation FROM (
 SELECT DISTINCT ON (t.run_id) l.device_id,p.calculation,t.created_at,t.run_id
 FROM usage_prices p JOIN ledger_transactions t ON t.lease_id=p.lease_id
 JOIN leases l ON l.id=p.lease_id
 WHERE p.trace_id=$1 AND p.environment=$2 AND p.complete AND t.repository_id=$3
 AND t.run_id<>$4 AND t.created_at<$5 AND t.completed_at<$5 AND p.calculation->>'Model'=$6
 AND NOT EXISTS(SELECT FROM ledger_transactions r WHERE r.reverses=t.id AND r.created_at<$5)
 ORDER BY t.run_id,t.created_at DESC,t.id) recent ORDER BY created_at DESC,run_id LIMIT 31`,
			traceID, environment, job.Repository, job.Run, cutoff, policy)
		if err != nil {
			return 0, err
		}
		samples, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (pricing.Sample, error) {
			var s pricing.Sample
			var c pricing.Calculation
			err := row.Scan(&s.Device, &c)
			s.Measured = c.Measured
			return s, err
		})
		if err != nil {
			return 0, err
		}
	}
	calculation, err := terms.Calculate(policy, start, finish, outcome, trace, samples)
	if err != nil {
		return 0, err
	}
	complete := outcome == "success" && finish.After(start) && finish.Sub(start) <= time.Duration(terms.RuntimeSeconds)*time.Second
	_, err = tx.Exec(ctx, `INSERT INTO usage_prices(lease_id,trace_id,environment,calculation,complete)
 VALUES($1,$2,$3,$4,$5)`, lease, traceID, environment, calculation, complete)
	return calculation.Debit, err
}
