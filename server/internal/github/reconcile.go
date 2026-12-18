package github

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/mr-anvesh/forge/server/internal/credits"
	"github.com/mr-anvesh/forge/server/internal/telemetry"
)

// Reconcile holds independently of physical removal. Never bill from
// process exit or the acquisition request's workflow run alone.
func (p *Pilot) settle(ctx context.Context) error {
	rows, err := p.app.db.Query(ctx, `SELECT l.id,j.repository_id,j.run_id,j.attempt,j.job_id
 FROM pilot_runs p JOIN leases l ON l.id=p.lease_id JOIN open_holds h ON h.lease_id=l.id
 JOIN github_jobs j ON j.repository_id=l.repository_id AND j.runner_name=l.runner_name AND j.runner_id=p.runner_id
 WHERE l.set_id=$1 AND j.rest_confirmed AND j.arch=$2 AND j.completed_at>=j.started_at
 AND j.conclusion IN ('success','failure','cancelled','timed_out','neutral')
 AND EXISTS(SELECT 1 FROM github_requests x WHERE x.set_id=l.set_id AND x.runner_name=l.runner_name
 AND x.runner_id=p.runner_id AND x.run_id=j.run_id AND x.state IN ('running','completed'))`, p.set.ID, p.set.Arch)
	if err != nil {
		return err
	}
	type match struct {
		id  uuid.UUID
		job credits.Attempt
	}
	matches, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (match, error) {
		var m match
		err := row.Scan(&m.id, &m.job.Repository, &m.job.Run, &m.job.Number, &m.job.Job)
		return m, err
	})
	if err != nil {
		return err
	}
	for _, m := range matches {
		if err = p.transaction(ctx, func(tx pgx.Tx) error {
			_, err := credits.Settle(ctx, tx, m.id, m.job)
			return err
		}); err != nil {
			if errors.Is(err, credits.ErrUnconfirmed) {
				continue
			}
			return err
		}
		telemetry.Resolved(ctx, p.app.db, m.id)
	}
	var expired uuid.UUID
	err = p.app.db.QueryRow(ctx, `SELECT l.id FROM pilot_runs p JOIN leases l ON l.id=p.lease_id JOIN open_holds h ON h.lease_id=l.id
 WHERE l.set_id=$1 AND p.launch_intent_at IS NOT NULL AND l.reconcile_by<=now() LIMIT 1`, p.set.ID).Scan(&expired)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	err = p.transaction(ctx, func(tx pgx.Tx) error {
		_, err := credits.Release(ctx, tx, expired, "unknown")
		return err
	})
	if err == nil {
		telemetry.Resolved(ctx, p.app.db, expired)
	}
	return err
}

func (p *Pilot) reconcileRun(ctx context.Context) error {
	if err := p.deadlines(ctx); err != nil {
		return err
	}
	return errors.Join(p.settle(ctx), p.retire(ctx))
}

func (p *Pilot) deadlines(ctx context.Context) error {
	// Process deadlines even when the agent and the listener are offline.
	return p.transaction(ctx, func(tx pgx.Tx) error {
		r, err := p.state(ctx, tx)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if !r.withdrawn && r.stop() {
			return withdraw(ctx, tx, r)
		}
		return nil
	})
}

func (p *Pilot) retire(ctx context.Context) (result error) {
	defer func() { p.app.api.throttle(result) }()
	var lease uuid.UUID
	var name string
	var id int64
	var issued bool
	err := p.app.db.QueryRow(ctx, `SELECT l.id,l.runner_name,coalesce(p.runner_id,0),p.launch_intent_at IS NOT NULL
 FROM pilot_runs p JOIN leases l ON l.id=p.lease_id WHERE l.set_id=$1 AND l.removed_at IS NOT NULL
 AND p.retired_at IS NULL AND p.withdrawn_at IS NOT NULL ORDER BY p.withdrawn_at LIMIT 1`, p.set.ID).Scan(&lease, &name, &id, &issued)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if issued {
		client, err := p.app.reconcile(ctx, p.set)
		if err != nil {
			return err
		}
		ref, err := client.GetRunnerByName(ctx, name)
		if err != nil {
			return err
		}
		if ref != nil {
			if ref.Name != name || ref.RunnerScaleSetID != p.set.RemoteID || ref.ID <= 0 || (id != 0 && int64(ref.ID) != id) {
				return errConflict
			}
			if err = p.transaction(ctx, func(pgx.Tx) error { return nil }); err != nil {
				return err
			}
			if err = client.RemoveRunner(ctx, int64(ref.ID)); err != nil {
				return err
			}
		}
	}
	return p.transaction(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "UPDATE pilot_runs SET retired_at=now() WHERE lease_id=$1", lease); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE github_requests g SET grant_key=NULL FROM leases l
 WHERE l.id=$1 AND g.set_id=l.set_id AND g.request_id=l.request_id AND NOT EXISTS(SELECT FROM leases x WHERE x.set_id=l.set_id AND x.request_id=l.request_id AND x.removed_at IS NULL)`, lease)
		return err
	})
}
