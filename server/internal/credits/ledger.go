// Package credits owns funded holds and append-only, balanced transfers.
// Writers lock accounts in ascending order, then the repository, then any
// device/slot and lease. Read spending in a fresh READ COMMITTED statement
// after acquiring locks so a waiter sees the previous writer's commit.
package credits

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mr-anvesh/forge/server/internal/pricing"
)

var (
	ErrConflict     = errors.New("conflicting credit operation")
	ErrInsufficient = errors.New("insufficient available credits")
	ErrUnconfirmed  = errors.New("unconfirmed GitHub attempt or release")
	ErrForbidden    = errors.New("account administrator required")
)

func LockAccounts(ctx context.Context, tx pgx.Tx, a, b int64) error {
	tag, err := tx.Exec(ctx, "SELECT id FROM accounts WHERE id IN ($1,$2) ORDER BY id FOR UPDATE", a, b)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 || (a != b && tag.RowsAffected() != 2) {
		return pgx.ErrNoRows
	}
	return nil
}

func admin(ctx context.Context, tx pgx.Tx, actor, account int64) error {
	tag, err := tx.Exec(ctx, "SELECT 1 FROM memberships WHERE user_id=$1 AND account_id=$2 AND role='admin' FOR SHARE", actor, account)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrForbidden
	}
	return nil
}

// Grant uses the caller's stable operation ID for retry after a lost response.
func Grant(ctx context.Context, db *pgxpool.Pool, id uuid.UUID, actor, account, amount int64, reason string) error {
	if id == uuid.Nil || account <= 0 || amount <= 0 || reason == "" {
		return ErrConflict
	}
	return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		if err := LockAccounts(ctx, tx, 0, account); err != nil {
			return err
		}
		if err := admin(ctx, tx, actor, account); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO ledger_transactions(id,kind,debit,credit,amount,actor,reason)
    VALUES($1,'grant',0,$2,$3,$4,$5) ON CONFLICT(id) DO NOTHING`, id, account, amount, actor, reason)
		if err != nil || tag.RowsAffected() == 1 {
			return err
		}
		tag, err = tx.Exec(ctx, `SELECT 1 FROM ledger_transactions WHERE id=$1 AND kind='grant'
    AND credit=$2 AND amount=$3 AND actor=$4 AND reason=$5`, id, account, amount, actor, reason)
		if err == nil && tag.RowsAffected() == 0 {
			return ErrConflict
		}
		return err
	})
}

// Reverse compensates a grant or usage in full. Debiting a contributor
// requires their administrator too, and must not spend held funds.
func Reverse(ctx context.Context, db *pgxpool.Pool, original uuid.UUID, actor int64, reason string) error {
	return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		var debit, credit, amount int64
		var repo *int64
		if err := tx.QueryRow(ctx, `SELECT credit,debit,amount,repository_id FROM ledger_transactions
    WHERE id=$1 AND kind IN ('grant','usage')`, original).Scan(&debit, &credit, &amount, &repo); err != nil {
			return err
		}
		if err := LockAccounts(ctx, tx, debit, credit); err != nil {
			return err
		}
		if err := admin(ctx, tx, actor, debit); err != nil {
			return err
		}
		if credit != 0 && credit != debit {
			if err := admin(ctx, tx, actor, credit); err != nil {
				return err
			}
		}
		if repo != nil {
			if _, err := tx.Exec(ctx, "SELECT 1 FROM repositories WHERE github_id=$1 FOR UPDATE", *repo); err != nil {
				return err
			}
		}
		var reversed, available bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM ledger_transactions WHERE reverses=$1),
    balance-held >= $2 FROM account_balances WHERE id=$3`, original, amount, debit).Scan(&reversed, &available); err != nil {
			return err
		}
		if reversed {
			return nil
		}
		if debit != credit && !available {
			return ErrInsufficient
		}
		_, err := tx.Exec(ctx, `INSERT INTO ledger_transactions(id,kind,debit,credit,amount,reverses,actor,reason)
    VALUES(gen_random_uuid(),'reversal',$1,$2,$3,$4,$5,$6)`, debit, credit, amount, original, actor, reason)
		return err
	})
}

// Attempt identifies a REST job, including its matrix job and rerun.
type Attempt struct {
	Repository, Run, Job int64
	Number               int32
}

type Resolution struct {
	ID                uuid.UUID
	Kind              string
	Charged, Released int64
}

func Settle(ctx context.Context, db beginner, lease uuid.UUID, job Attempt) (Resolution, error) {
	return resolve(ctx, db, lease, "usage", &job)
}

// Release requires positive no-start or host-failure evidence from the
// reconciler. An unknown outcome can only be released after its deadline.
// Neither operation makes a physical slot reusable.
func Release(ctx context.Context, db beginner, lease uuid.UUID, reason string) (Resolution, error) {
	switch reason {
	case "no_start", "host_failure", "unknown":
		return resolve(ctx, db, lease, reason, nil)
	default:
		return Resolution{}, ErrUnconfirmed
	}
}

type beginner interface {
	Begin(context.Context) (pgx.Tx, error)
}

func resolve(ctx context.Context, db beginner, lease uuid.UUID, kind string, job *Attempt) (Resolution, error) {
	var result Resolution
	err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		var payer, contributor, repo, held int64
		var terms pricing.Terms
		var model string
		err := tx.QueryRow(ctx, `SELECT h.payer,h.contributor,l.repository_id,h.amount,h.runtime_seconds,h.cap_per_minute,
       p.model,p.suite,p.reference_ns,c.median_ns
    FROM credit_holds h JOIN leases l ON l.id=h.lease_id JOIN calibrations c ON c.id=h.calibration_id
    JOIN pricing_versions p ON p.id=c.version WHERE h.lease_id=$1`, lease).
			Scan(&payer, &contributor, &repo, &held, &terms.RuntimeSeconds, &terms.CapPerMinute, &model, &terms.Suite, &terms.Reference, &terms.Device)
		if err != nil {
			return err
		}
		if err = LockAccounts(ctx, tx, payer, contributor); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, "SELECT 1 FROM repositories WHERE github_id=$1 FOR UPDATE", repo); err != nil {
			return err
		}
		var expired bool
		if err = tx.QueryRow(ctx, "SELECT clock_timestamp()>=reconcile_by FROM leases WHERE id=$1 FOR UPDATE", lease).Scan(&expired); err != nil {
			return err
		}

		var prior Attempt
		err = tx.QueryRow(ctx, `SELECT id,kind,amount,coalesce(repository_id,0),coalesce(run_id,0),coalesce(attempt,0),coalesce(job_id,0)
     FROM ledger_transactions WHERE lease_id=$1`, lease).Scan(&result.ID, &result.Kind, &result.Charged, &prior.Repository, &prior.Run, &prior.Number, &prior.Job)
		if err == nil {
			if result.Kind != kind || (job != nil && prior != *job) {
				return ErrConflict
			}
			result.Released = held - result.Charged
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if kind == "unknown" && !expired {
			return ErrUnconfirmed
		}
		result = Resolution{ID: uuid.New(), Kind: kind, Released: held}
		if job == nil {
			_, err = tx.Exec(ctx, `INSERT INTO ledger_transactions(id,kind,lease_id,debit,credit,amount,reason)
    VALUES($1,$2,$3,$4,$5,0,$2)`, result.ID, kind, lease, payer, contributor)
			return err
		}
		if model != pricing.Version || job.Repository != repo {
			return ErrUnconfirmed
		}
		// Match the runner GitHub actually assigned. The request that funded
		// discovery need not be the request that ultimately used this runner.
		var start, finish time.Time
		var conclusion string
		err = tx.QueryRow(ctx, `SELECT j.started_at,j.completed_at,j.conclusion
   FROM leases l JOIN scale_sets s ON s.id=l.set_id
   JOIN github_jobs j ON j.repository_id=l.repository_id AND j.arch=s.arch AND j.runner_name=l.runner_name
   WHERE l.id=$1 AND j.run_id=$2 AND j.attempt=$3 AND j.job_id=$4 AND j.status='completed'
     AND j.rest_confirmed AND j.started_at IS NOT NULL AND j.completed_at IS NOT NULL
     AND j.conclusion IN ('success','failure','cancelled','timed_out','neutral')
     AND EXISTS(SELECT 1 FROM github_requests r WHERE r.set_id=l.set_id AND r.run_id=j.run_id
       AND r.runner_name=l.runner_name AND r.runner_id=j.runner_id AND r.state IN ('running','completed'))
   FOR SHARE OF j`, lease, job.Run, job.Number, job.Job).Scan(&start, &finish, &conclusion)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrUnconfirmed
		}
		if err != nil {
			return err
		}
		charge, err := price(ctx, tx, lease, *job, terms, start, finish, conclusion)
		if err != nil {
			return err
		}
		result.Charged = min(held, charge)
		result.Released = held - result.Charged
		_, err = tx.Exec(ctx, `INSERT INTO ledger_transactions(id,kind,lease_id,debit,credit,amount,reason,
    repository_id,run_id,attempt,job_id,started_at,completed_at)
    VALUES($1,'usage',$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
			result.ID, lease, payer, contributor, result.Charged, conclusion, repo, job.Run, job.Number, job.Job, start, finish)
		return err
	})
	if err != nil {
		return Resolution{}, err
	}
	return result, nil
}
