package github

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/mr-anvesh/forge/server/internal/credits"
	"github.com/mr-anvesh/forge/server/internal/pricing"
	"github.com/mr-anvesh/forge/server/internal/scheduler"
)

type repoView struct {
	ID, Installation, Account, Limit, Budget, Runtime, Cap, Reconcile, Hold int64
	Name, Architectures                                                     string
	Paused, Pilot                                                           bool
}

const reposSQL = `SELECT r.github_id,r.installation_id,r.account_id,r.concurrency_limit,coalesce(b.limit_microcredits,0)/1000000,
 coalesce(b.runtime_seconds,600),coalesce(b.cap_per_minute,1000000),r.reconciliation_seconds,
 ceil(coalesce(b.runtime_seconds,600)::numeric*coalesce(b.cap_per_minute,1000000)/60)::bigint,r.full_name,
 coalesce((SELECT string_agg(arch,',' ORDER BY arch) FROM scale_sets WHERE repository_id=r.github_id AND retired_at IS NULL),''),
 r.access_paused OR i.suspended_at IS NOT NULL,
 EXISTS(SELECT FROM scale_sets WHERE id=$2 AND repository_id=r.github_id)
 FROM repositories r JOIN installations i ON i.github_id=r.installation_id
 LEFT JOIN budgets b ON b.repository_id=r.github_id WHERE r.github_id=ANY($1) ORDER BY r.full_name`

type nodeView struct {
	Diagnostic                                                                                            string
	ID, Name, State                                                                                       string
	Epoch                                                                                                 int
	Seen, Valid                                                                                           *time.Time
	Driver, Template, Arch, Power, CPU, Memory, Disk, Capacity, Warm, Ready, Preparing, Claimed, Retiring string
	Quarantine                                                                                            int
	Work                                                                                                  []string
	Draining, Revoked                                                                                     bool
}

const nodesSQL = `SELECT coalesce((SELECT code FROM runner_diagnostics WHERE device_id=d.id AND recorded_at>now()-interval '15 minutes'),''),d.id,coalesce(d.display_name,d.id),CASE WHEN d.revoked_at IS NOT NULL THEN 'Revoked' WHEN d.draining THEN 'Draining'
 WHEN s.last_seen_at IS NULL OR s.last_seen_at<now()-interval '45 seconds' THEN 'Offline'
 WHEN s.inventory->>'accepting'<>'true' THEN 'Paused' WHEN c.valid_until IS NULL OR c.valid_until<=now() THEN 'Calibration needed'
 WHEN s.inventory->>'runner' IS DISTINCT FROM 'true' THEN 'Standby only' ELSE 'Online' END,
 d.session_epoch,s.last_seen_at,c.valid_until,coalesce(s.inventory->>'driver','—'),coalesce(s.inventory->>'template','—'),
 coalesce(s.heartbeat->>'arch','—'),coalesce(s.inventory->>'power','—'),
 coalesce(s.inventory#>>'{limits,cpu}','—'),coalesce(s.inventory#>>'{limits,memory_mib}','—'),coalesce(s.inventory#>>'{limits,disk_gib}','—'),
 coalesce(s.heartbeat->>'capacity','0'),coalesce(s.inventory#>>'{limits,warm}','0'),coalesce(s.heartbeat->>'ready','0'),
 coalesce(s.heartbeat->>'preparing','0'),coalesce(s.heartbeat->>'claimed','0'),coalesce(s.heartbeat->>'retiring','0'),
 (SELECT count(*) FROM jsonb_array_elements(s.inventory->'slots') v WHERE v->>'stage'='quarantined'),
 ARRAY(SELECT id::text FROM leases WHERE device_id=d.id AND removed_at IS NULL ORDER BY slot),d.draining,d.revoked_at IS NOT NULL
 FROM devices d LEFT JOIN device_sessions s ON s.device_id=d.id AND s.session_epoch=d.session_epoch
 LEFT JOIN calibrations c ON c.id=d.calibration_id WHERE d.token_hash IS NOT NULL AND (d.account_id IS NULL OR EXISTS(
 SELECT FROM memberships m JOIN users u ON u.id=m.user_id WHERE m.account_id=d.account_id AND m.role='admin' AND u.github_id=$1))
 ORDER BY d.revoked_at NULLS FIRST,d.id`

type jobView struct {
	Repo, Arch, Wait                string
	Since                           *time.Time
	Queued, Assigned, Running, Live int
}

const jobsSQL = `SELECT r.full_name,s.arch,CASE WHEN i.suspended_at IS NOT NULL OR r.access_paused THEN 'Access paused'
 WHEN s.wait_reason IS NOT NULL THEN s.wait_reason WHEN s.last_poll_at IS NULL THEN 'Awaiting first poll'
 WHEN s.assigned=0 AND s.observed_epoch=0 AND s.available>0 THEN 'Awaiting runner capacity' ELSE '' END,s.waiting_since,
 greatest(s.available,(SELECT count(*) FROM github_jobs j WHERE j.repository_id=r.github_id AND j.arch=s.arch AND j.status='queued')),
 s.assigned,s.running,(SELECT count(*) FROM leases l WHERE l.set_id=s.id AND l.removed_at IS NULL)
 FROM scale_sets s JOIN repositories r ON r.github_id=s.repository_id JOIN installations i ON i.github_id=r.installation_id
 WHERE r.github_id=ANY($1) AND s.retired_at IS NULL ORDER BY s.waiting_since NULLS LAST,r.full_name,s.arch`

type attemptView struct {
	Repo, Name, Arch, State, Lease string
	Run, Job, Attempt              int64
}

const attemptsSQL = `SELECT r.full_name,coalesce(j.job_name,'Job '||j.job_id),j.arch,coalesce(j.conclusion,j.status),
 coalesce(l.id::text,''),j.run_id,j.job_id,j.attempt FROM github_jobs j JOIN repositories r ON r.github_id=j.repository_id
 LEFT JOIN leases l ON l.repository_id=j.repository_id AND l.runner_name=j.runner_name AND EXISTS(
 SELECT FROM pilot_runs p WHERE p.lease_id=l.id AND p.runner_id=j.runner_id)
 WHERE j.repository_id=ANY($1) ORDER BY (j.status='completed'),j.checked_at DESC,j.job_id DESC LIMIT 100`

type runView struct {
	ID, Repo, Device, Path, State, Job string
	Run, JobID                         int64
	Reserved                           *time.Time
	Amount                             *int64
}

const runsSQL = `SELECT l.id::text,r.full_name,l.device_id,coalesce(l.startup_path,'unknown'),
 coalesce(t.kind,CASE WHEN p.withdrawn_at IS NOT NULL THEN 'Cleaning' WHEN p.started_at IS NOT NULL THEN 'Running'
 WHEN p.launch_intent_at IS NOT NULL THEN 'Registering' WHEN p.offered_at IS NOT NULL THEN 'Starting' ELSE 'Reserved' END),
 coalesce(j.job_name,'Awaiting assignment'),coalesce(j.run_id,0),coalesce(j.job_id,0),l.reserved_at,t.amount
 FROM leases l JOIN repositories r ON r.github_id=l.repository_id LEFT JOIN pilot_runs p ON p.lease_id=l.id
 LEFT JOIN ledger_transactions t ON t.lease_id=l.id LEFT JOIN github_jobs j ON j.repository_id=l.repository_id
 AND j.runner_name=l.runner_name AND ((j.run_id=t.run_id AND j.attempt=t.attempt AND j.job_id=t.job_id) OR (t.id IS NULL AND j.runner_id=p.runner_id))
 WHERE r.github_id=ANY($1) ORDER BY l.reserved_at DESC LIMIT 100`

type placement struct {
	Signals      scheduler.Signals
	Score, Share float64
	LastUsed     time.Time `json:"last_used"`
}
type leaseView struct {
	ID, Repo, Device, Arch, Path, Command, Runner, VM, Job, Workflow, SHA, Reason, Model, Version, Template, Driver string
	RepoID, Run, JobID, Attempt, RunnerID, Slot, Generation, Hold, Cap, Runtime                                     int64
	Reserved, Offered, Claimed, Registered, Started, Finished, Removed, Retired, Deadline, Cutoff, Resolved         *time.Time
	Amount                                                                                                          *int64
	Placement                                                                                                       *placement
	Price                                                                                                           *pricing.Calculation
	Trace                                                                                                           *int64
	Variant, Inputs                                                                                                 string
}

const leaseSQL = `SELECT l.id::text,r.full_name,l.device_id,s.arch,coalesce(l.startup_path,'unknown'),coalesce(p.command_id::text,'—'),
 l.runner_name,coalesce(p.vm,'—'),coalesce(j.job_name,''),coalesce(j.workflow_name,''),coalesce(j.head_sha,''),
 coalesce(t.reason,'Awaiting resolution'),h.policy,c.version,c.template,c.driver,
 r.github_id,coalesce(j.run_id,0),coalesce(j.job_id,0),coalesce(j.attempt,0),coalesce(p.runner_id,j.runner_id,0),
 l.slot,l.generation,h.amount,h.cap_per_minute,h.runtime_seconds,l.reserved_at,p.offered_at,p.claimed_at,p.delivery_at,
 coalesce(t.started_at,j.started_at),coalesce(t.completed_at,j.completed_at),l.removed_at,p.retired_at,l.reconcile_by,
 coalesce(h.history_cutoff,l.reserved_at),t.created_at,t.amount,l.placement,u.calculation,u.trace_id,coalesce(w.variant,''),coalesce(w.inputs,'')
 FROM leases l JOIN repositories r ON r.github_id=l.repository_id JOIN scale_sets s ON s.id=l.set_id
 JOIN credit_holds h ON h.lease_id=l.id JOIN calibrations c ON c.id=h.calibration_id
 LEFT JOIN pilot_runs p ON p.lease_id=l.id LEFT JOIN ledger_transactions t ON t.lease_id=l.id
 LEFT JOIN github_jobs j ON j.repository_id=l.repository_id AND j.runner_name=l.runner_name AND ((j.run_id=t.run_id AND j.attempt=t.attempt AND j.job_id=t.job_id) OR (t.id IS NULL AND j.runner_id=p.runner_id))
 LEFT JOIN usage_prices u ON u.lease_id=l.id LEFT JOIN workload_traces w ON w.id=u.trace_id
 WHERE r.github_id=ANY($1) AND l.id=$2`

type entryView struct {
	ID, Lease, Kind, Reason, Reverses     string
	Created                               *time.Time
	Debit, Credit, Amount, Held, Released int64
}

const ledgerSQL = `SELECT t.id::text,coalesce(t.lease_id::text,''),t.kind,t.reason,coalesce(t.reverses::text,''),t.created_at,
 t.debit,t.credit,t.amount,coalesce(h.amount,0),coalesce(h.amount-t.amount,0)
 FROM ledger_transactions t LEFT JOIN credit_holds h ON h.lease_id=t.lease_id
 WHERE t.debit=$1 OR t.credit=$1 UNION ALL
 SELECT h.quote_id::text,h.lease_id::text,'hold','Awaiting settlement','',l.reserved_at,h.payer,h.contributor,0,h.amount,0
 FROM open_holds h JOIN leases l ON l.id=h.lease_id WHERE h.payer=$1 OR h.contributor=$1
 ORDER BY 6 DESC LIMIT 200`

func (a *App) trace(ctx context.Context, l leaseView, r *http.Request) error {
	f := r.PostForm
	component := f.Get("component")
	fraction, e1 := strconv.Atoi(f.Get("fraction"))
	seconds, e2 := strconv.Atoi(f.Get("seconds"))
	variant, inputs := strings.TrimSpace(f.Get("variant")), strings.TrimSpace(f.Get("inputs"))
	if e1 != nil || e2 != nil || fraction < 0 || fraction > 100 || seconds < 1 || seconds > 86400 || variant == "" || inputs == "" || len(variant) > 100 || len(inputs) > 100 || l.Reason != "success" || l.Job == "" || l.Workflow == "" || l.SHA == "" {
		return credits.ErrConflict
	}
	switch component {
	case "compile", "javascript", "compression", "memory", "disk", "crypto", "general":
	default:
		return credits.ErrConflict
	}
	var id int64
	return a.db.QueryRow(ctx, `INSERT INTO workload_traces(repository_id,workflow_name,head_sha,job_name,variant,inputs,component,fraction,reference_seconds,actor)
 SELECT r.github_id,$2,$3,$4,$5,$6,$7,$8,$9,u.id FROM repositories r JOIN memberships m ON m.account_id=r.account_id
 JOIN users u ON u.id=m.user_id JOIN installations i ON i.github_id=r.installation_id
 WHERE r.github_id=$1 AND m.role='admin' AND u.github_id=$10 AND NOT r.access_paused AND i.suspended_at IS NULL RETURNING id`,
		l.RepoID, l.Workflow, l.SHA, l.Job, variant, inputs, component, fraction, seconds, a.cfg.OperatorID).Scan(&id)
}
