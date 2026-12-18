package github

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mr-anvesh/forge/server/internal/credits"
	"github.com/mr-anvesh/forge/server/internal/scheduler"
)

// Grants is the seam for the allocator. A poll may discover demand but only
// Reserve can convert a discovery slot to a funded, exclusive acquisition.
// Reserve must use the supplied transaction. A nil allocator means zero slots.
type Grants interface {
	Capacity(context.Context, Set) (int, error)
	Reserve(context.Context, pgx.Tx, Set, int64) (string, error)
	PollComplete(context.Context, Set) error
}

type stream struct {
	fence
	network     *allocator
	set         Set
	client      remote
	session     session
	db          *pgxpool.Pool
	grants      Grants
	listener    *listener.Listener
	onDemand    func(Demand) error
	capacity    int
	lastMessage *int
}

var _ Adapter = (*stream)(nil)

// The SDK acknowledges with a detached context after a successful callback.
// Limit that final HTTP exchange so a network outage cannot stall shutdown.
type boundedACK struct {
	session
	stream *stream
}

func (c boundedACK) DeleteMessage(ctx context.Context, id int) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := pgx.BeginFunc(ctx, c.stream.db, func(tx pgx.Tx) error { return c.stream.check(ctx, tx) }); err != nil {
		return err
	}
	return c.session.DeleteMessage(ctx, id)
}

func (s *stream) Listen(ctx context.Context, onDemand func(Demand) error) error {
	l, err := listener.New(boundedACK{s.session, s}, listener.Config{ScaleSetID: s.set.RemoteID})
	if err != nil {
		return err
	}
	s.listener = l
	s.onDemand = onDemand
	return l.Run(ctx, s)
}

func (s *stream) Acquire(ctx context.Context, setID int64, ids []int64) ([]int64, error) {
	if s.set.ID != setID || len(ids) > s.capacity || len(ids) == 0 {
		return nil, errAccess
	}
	// Capacity is only a discovery hint. Require a committed intent even
	// for callers using the adapter directly.
	var pending int
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM github_requests r
  JOIN leases l USING(set_id,request_id) JOIN open_holds h ON h.lease_id=l.id
  JOIN allocator_epoch e ON e.epoch=l.leader_epoch
  WHERE r.set_id=$1 AND r.request_id=ANY($2) AND r.state='pending' AND r.grant_key IS NOT NULL
    AND l.removed_at IS NULL AND l.offer_by>clock_timestamp()`, setID, ids).Scan(&pending); err != nil {
		return nil, err
	}
	if pending != len(ids) {
		return nil, errors.New("acquisition requires current funded leases")
	}
	if err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error { return s.check(ctx, tx) }); err != nil {
		return nil, err
	}
	call, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return s.session.AcquireJobs(call, ids)
}

// JIT is deliberately not called by discovery. Phase F invokes it after
// rechecking the funded lease and guest readiness.
func (s *stream) JIT(ctx context.Context, setID int64, name string) (Registration, error) {
	if setID != s.set.ID || name == "" {
		return Registration{}, errAccess
	}
	result, err := s.client.GenerateJitRunnerConfig(ctx, &scaleset.RunnerScaleSetJitRunnerSetting{Name: name, WorkFolder: "_work"}, s.set.RemoteID)
	if err != nil {
		return Registration{}, err
	}
	if result == nil || result.EncodedJITConfig == "" || result.Runner == nil || result.Runner.ID <= 0 ||
		result.Runner.Name != name || result.Runner.RunnerScaleSetID != s.set.RemoteID {
		return Registration{}, errors.New("invalid runner registration")
	}
	return Registration{ID: int64(result.Runner.ID), Config: result.EncodedJITConfig}, nil
}

// The SDK calls Scale once at session creation, on idle polls, and before
// each acknowledgement. Returning an error leaves the message unacknowledged.
func (s *stream) Scale(ctx context.Context, m *scaleset.RunnerScaleSetMessage) error {
	ids, err := s.observe(ctx, m)
	if err != nil {
		return err
	}
	if s.network != nil {
		ids, err = s.network.intents(ctx, s)
		if err != nil {
			return err
		}
		// An intent may have been funded on a different listener's pass
		// while this session was in a long poll.
		s.capacity = max(s.capacity, len(ids))
		s.network.notify()
	}
	if len(ids) > 0 {
		// A transport failure leaves the intent pending across restarts.
		// Only subsequent GitHub evidence can release its grant.
		got, err := s.Acquire(ctx, s.set.ID, ids)
		if err != nil {
			return err
		}
		if err = s.resolve(ctx, ids, got); err != nil {
			return err
		}
	}
	if m != nil && m.Statistics != nil && s.onDemand != nil {
		if err = s.onDemand(Demand{SetID: s.set.ID, Assigned: m.Statistics.TotalAssignedJobs}); err != nil {
			return err
		}
	}
	if s.network != nil && slices.Contains(s.network.ids, s.set.ID) {
		// One discovery hint beyond existing commitments. A poll grants no
		// execution rights and cannot spend funds.
		err := s.db.QueryRow(ctx, `SELECT least(2147483647,assigned::bigint+greatest(discover::int,
 (SELECT count(*) FROM leases l JOIN pilot_runs p ON p.lease_id=l.id
 WHERE l.set_id=s.id AND p.authorized_at IS NULL AND p.withdrawn_at IS NULL AND l.removed_at IS NULL)))
 FROM scale_sets s WHERE s.id=$1`, s.set.ID).Scan(&s.capacity)
		if err != nil {
			return err
		}
		s.listener.SetMaxRunners(s.capacity)
	} else if s.grants != nil {
		if s.capacity > 0 && (m == nil || m.MessageID != listener.InitialMessageID) {
			if err = s.grants.PollComplete(ctx, s.set); err != nil {
				return err
			}
		}
		n, err := s.grants.Capacity(ctx, s.set)
		if err != nil {
			return err
		}
		if n < 0 || n > 1<<31-1 {
			return errors.New("invalid capacity")
		}
		s.capacity = n
		s.listener.SetMaxRunners(n)
	}
	return nil
}

func (s *stream) observe(ctx context.Context, m *scaleset.RunnerScaleSetMessage) ([]int64, error) {
	var intent []int64
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if err := s.check(ctx, tx); err != nil {
			return err
		}
		var assigned int
		err := tx.QueryRow(ctx, `SELECT s.assigned FROM scale_sets s JOIN repositories r ON s.repository_id=r.github_id
     JOIN installations i ON r.installation_id=i.github_id
     WHERE s.id=$1 AND s.github_id=$2 AND s.retired_at IS NULL AND NOT r.access_paused
       AND i.suspended_at IS NULL AND r.github_id=$3 AND i.github_id=$4 FOR UPDATE OF s`,
			s.set.ID, s.set.RemoteID, s.set.Repo.ID, s.set.Repo.Installation).Scan(&assigned)
		if errors.Is(err, pgx.ErrNoRows) {
			return errAccess
		}
		if err != nil {
			return err
		}
		stale := m != nil && s.lastMessage != nil && m.MessageID <= *s.lastMessage
		if stale || m == nil || m.Statistics == nil {
			if _, err = tx.Exec(ctx, "UPDATE scale_sets SET last_poll_at=now() WHERE id=$1", s.set.ID); err != nil {
				return err
			}
			if m == nil {
				return nil
			}
		} else {
			assigned = m.Statistics.TotalAssignedJobs
			if _, err = tx.Exec(ctx, `UPDATE scale_sets SET last_poll_at=now(),waiting_since=CASE WHEN $2>assigned OR $4>available THEN coalesce(waiting_since,now()) ELSE waiting_since END,
 assigned=$2,running=$3,available=$4,observed_epoch=$5,stats_at=now() WHERE id=$1`, s.set.ID, assigned, m.Statistics.TotalRunningJobs, m.Statistics.TotalAvailableJobs, s.allocator); err != nil {
				return err
			}
		}
		// Apply terminal events before attempting to reserve any available work.
		save := func(b scaleset.JobMessageBase, state string, runner int, name, result string) error {
			if b.RunnerRequestID <= 0 {
				return errors.New("missing runner request ID")
			}
			owner, repo, _ := strings.Cut(s.set.Repo.Name, "/")
			if (b.OwnerName != "" && !strings.EqualFold(b.OwnerName, owner)) ||
				(b.RepositoryName != "" && !strings.EqualFold(b.RepositoryName, repo) &&
					!strings.EqualFold(b.RepositoryName, s.set.Repo.Name)) {
				return errAccess
			}
			_, err := tx.Exec(ctx, `INSERT INTO github_requests(set_id,request_id,scale_job_id,run_id,state,runner_id,runner_name,result)
     VALUES($1,$2,$3,$4,$5,nullif($6::bigint,0),nullif($7,''),nullif($8,''))
     ON CONFLICT(set_id,request_id) DO UPDATE SET state=excluded.state,updated_at=now(),
       runner_id=coalesce(excluded.runner_id,github_requests.runner_id),
       runner_name=coalesce(excluded.runner_name,github_requests.runner_name),result=excluded.result
     WHERE github_requests.scale_job_id=excluded.scale_job_id AND github_requests.run_id=excluded.run_id AND github_requests.state<>'completed' AND
       (excluded.state='completed' OR excluded.state='running'
        OR (excluded.state='assigned' AND github_requests.state<>'running'))`,
				s.set.ID, b.RunnerRequestID, b.JobID, b.WorkflowRunID, state, runner, name, result)
			return err
		}
		for _, e := range m.JobCompletedMessages {
			if e != nil {
				if err := save(e.JobMessageBase, "completed", e.RunnerID, e.RunnerName, e.Result); err != nil {
					return err
				}
			}
		}
		for _, e := range m.JobStartedMessages {
			if e != nil {
				if err := save(e.JobMessageBase, "running", e.RunnerID, e.RunnerName, ""); err != nil {
					return err
				}
			}
		}
		for _, e := range m.JobAssignedMessages {
			if e != nil {
				if err := save(e.JobMessageBase, "assigned", 0, "", ""); err != nil {
					return err
				}
			}
		}
		if stale && s.network != nil {
			return nil
		}
		for _, e := range m.JobAvailableMessages {
			if e == nil {
				continue
			}
			if err := save(e.JobMessageBase, "available", 0, "", ""); err != nil {
				return err
			}
			if len(e.RequestLabels) > 0 && architecture(e.RequestLabels) != s.set.Arch {
				continue
			}
			if s.network != nil {
				_, err := tx.Exec(ctx, `UPDATE github_requests SET available_epoch=$5,available_until=now()+interval '1 minute'
 WHERE set_id=$1 AND request_id=$2 AND state='available' AND scale_job_id=$3 AND run_id=$4`, s.set.ID, e.RunnerRequestID, e.JobID, e.WorkflowRunID, s.fence.listener)
				if err != nil {
					return err
				}
				continue
			}
			if s.grants == nil || len(intent)+assigned >= s.capacity {
				continue
			}
			var state string
			err = tx.QueryRow(ctx, "SELECT state FROM github_requests WHERE set_id=$1 AND request_id=$2", s.set.ID, e.RunnerRequestID).Scan(&state)
			if err != nil {
				return err
			}
			if state != "available" {
				continue
			}
			grant, err := s.grants.Reserve(ctx, tx, s.set, e.RunnerRequestID)
			if err != nil {
				return err
			}
			if grant == "" {
				continue
			}
			_, err = tx.Exec(ctx, "UPDATE github_requests SET state='pending',grant_key=$3 WHERE set_id=$1 AND request_id=$2", s.set.ID, e.RunnerRequestID, grant)
			if err != nil {
				return err
			}
			intent = append(intent, e.RunnerRequestID)
		}
		return nil
	})
	if err == nil && m != nil && (s.lastMessage == nil || m.MessageID > *s.lastMessage) {
		id := m.MessageID
		s.lastMessage = &id
	}
	return intent, err
}

func (s *stream) resolve(ctx context.Context, requested, got []int64) error {
	accepted := make(map[int64]bool, len(requested))
	for _, id := range requested {
		accepted[id] = false
	}
	for _, id := range got {
		if used, ok := accepted[id]; !ok || used {
			return errors.New("unexpected acquisition result")
		}
		accepted[id] = true
	}
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if err := s.check(ctx, tx); err != nil {
			return err
		}
		for _, id := range requested {
			_, err := tx.Exec(ctx, `UPDATE github_requests SET acquire_result=$3,updated_at=now(),
    state=CASE WHEN state<>'pending' THEN state WHEN $3 THEN 'acquired' ELSE 'declined' END
    WHERE set_id=$1 AND request_id=$2`, s.set.ID, id, accepted[id])
			if err != nil {
				return err
			}
			if !accepted[id] {
				// A definite decline before dispatch has neither a VM nor billable
				// work. An ambiguous network response never enters this transaction.
				var lease uuid.UUID
				err = tx.QueryRow(ctx, `SELECT l.id FROM leases l JOIN github_requests r USING(set_id,request_id)
      WHERE l.set_id=$1 AND l.request_id=$2 AND r.state='declined' AND l.removed_at IS NULL`, s.set.ID, id).Scan(&lease)
				if errors.Is(err, pgx.ErrNoRows) {
					continue
				}
				if err != nil {
					return err
				}
				if _, err = credits.Release(ctx, tx, lease, "no_start"); err != nil {
					return err
				}
				if _, err = tx.Exec(ctx, "UPDATE pilot_runs SET withdrawn_at=now(),retired_at=now() WHERE lease_id=$1 AND offer IS NULL", lease); err != nil {
					return err
				}
				if err = scheduler.ConfirmRemoved(ctx, tx, lease); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func (a *App) listenOnce(ctx context.Context, set Set) error {
	return a.own(ctx, set.ID, func(ctx context.Context, epoch int64) error {
		return a.listenSession(ctx, set, epoch)
	})
}

func (a *App) listenSession(ctx context.Context, set Set, epoch int64) error {
	client, err := a.reconcile(ctx, set)
	if err != nil {
		return err
	}
	opening, cancel := context.WithTimeout(ctx, 30*time.Second)
	c, err := client.open(opening, set.RemoteID)
	cancel()
	if err != nil {
		return err
	}
	defer func() {
		closing, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if err := c.Close(closing); err != nil {
			slog.Warn("scale set session cleanup failed", "set", set.ID)
		}
	}()
	stream := stream{set: set, client: client, session: c, db: a.db, grants: a.grants, network: a.network, fence: fence{set: set.ID, listener: epoch}}
	if a.network != nil {
		stream.allocator = a.network.allocator
	}
	if p, ok := a.grants.(*Pilot); ok && p.set.ID == set.ID {
		return stream.Listen(ctx, func(Demand) error { p.notify(); return nil })
	}
	return stream.Listen(ctx, nil)
}

func (a *App) listen(ctx context.Context, set Set) {
	for delay := time.Second; ctx.Err() == nil; delay = min(2*delay, time.Minute) {
		started := time.Now()
		err := a.listenOnce(ctx, set)
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, errAccess) || errors.Is(err, errConflict) {
			a.pause(ctx, set.Repo)
			return
		}
		if time.Since(started) > time.Minute {
			delay = time.Second
		}
		wait := jitter(delay)
		var rate *scaleset.RateLimitError
		if errors.As(err, &rate) {
			a.api.throttle(err)
			wait = max(time.Minute, rate.RetryAfter) + jitter(time.Second)
		}
		slog.Warn("scale set listener reconnecting", "set", set.ID, "delay", wait, "cause", fmt.Sprintf("%T", err))
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}
