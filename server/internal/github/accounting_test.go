package github

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mr-anvesh/forge/server/internal/credits"
	"github.com/mr-anvesh/forge/server/internal/pricing"
	"github.com/mr-anvesh/forge/server/internal/scheduler"
)

func execSQL(t *testing.T, db *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := db.Exec(t.Context(), sql, args...); err != nil {
		t.Fatal(err)
	}
}
func checkSQL(t *testing.T, db *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	var ok bool
	if err := db.QueryRow(t.Context(), sql, args...).Scan(&ok); err != nil || !ok {
		t.Fatalf("%s: %v", sql, err)
	}
}

func funded(t *testing.T) (*App, *fakeRemote, Set) {
	t.Helper()
	a, remote := newTestApp(t)
	set := enableTestSet(t, a)
	execSQL(t, a.db, `
 INSERT INTO accounts(name) VALUES('Contributor');
 INSERT INTO memberships VALUES(2,1,'admin');
 UPDATE repositories SET concurrency_limit=2;
 INSERT INTO budgets VALUES(22,100000000,600,1000000);
 INSERT INTO pricing_versions VALUES('test','measured-v1','forge-linux-r2',
  '{"compile":100,"javascript":100,"compression":100,"memory":100,"disk":100,"crypto":100}');
 INSERT INTO devices(id,account_id,session_epoch,token_hash) VALUES('node',2,1,'paired');
 INSERT INTO calibrations(device_id,version,arch,driver,template,vcpu,memory_mib,disk_gib,concurrency,median_ns,measured_at,valid_until)
  SELECT 'node',id,'arm64','qemu','ubuntu-24.04-r1',2,4096,40,2,reference_ns,now(),now()+interval '1 day'
  FROM pricing_versions;
 UPDATE devices SET calibration_id=1;
 INSERT INTO device_sessions(device_id,session_epoch,last_seq,last_seen_at,inventory_revision,inventory_seq,heartbeat,inventory)
 VALUES('node',1,1,now(),1,1,
  '{"arch":"arm64","template":"ubuntu-24.04-r1","driver":"qemu","capacity":2}',
  '{"template":"ubuntu-24.04-r1","driver":"qemu","accepting":true,"slots":[{"slot":0,"stage":"ready","claim":null}],
    "limits":{"cpu":6,"memory_mib":12288,"disk_gib":140,"max_jobs":2}}');`)
	id := uuid.New()
	if err := credits.Grant(t.Context(), a.db, id, 99, 1, 30*pricing.Unit, "seed"); !errors.Is(err, credits.ErrForbidden) {
		t.Fatal(err)
	}
	for range 2 {
		if err := credits.Grant(t.Context(), a.db, id, 1, 1, 30*pricing.Unit, "seed"); err != nil {
			t.Fatal(err)
		}
	}
	if err := credits.Grant(t.Context(), a.db, id, 1, 1, 31*pricing.Unit, "seed"); !errors.Is(err, credits.ErrConflict) {
		t.Fatal(err)
	}
	slot, err := NewFundedSlot(a.db, []int64{set.ID}, "node", 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	a.grants = slot
	return a, remote, set
}

func candidate(slot int32) scheduler.Candidate {
	return scheduler.Candidate{Device: "node", Slot: slot, Leader: 1, Session: 1, Revision: 1, Calibration: 1}
}

func reserveRequest(ctx context.Context, db *pgxpool.Pool, set, id int64, c scheduler.Candidate) (bool, error) {
	var ok bool
	err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		// Match the listener's lock order before inserting a request FK.
		if _, err := tx.Exec(ctx, "SELECT id FROM scale_sets WHERE id=$1 FOR UPDATE", set); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO github_requests(set_id,request_id,scale_job_id,run_id,state)
    VALUES($1,$2,'scale-job',3001,'available') ON CONFLICT DO NOTHING`, set, id)
		if err != nil {
			return err
		}
		ok, err = scheduler.Reserve(ctx, tx, set, id, c)
		if err != nil || !ok {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE github_requests SET state='pending',grant_key='request-'||request_id
    WHERE set_id=$1 AND request_id=$2`, set, id)
		return err
	})
	return ok, err
}

func TestConcurrentReservations(t *testing.T) {
	for _, tc := range []struct {
		name, setup string
		slot        int32
	}{
		{"account", "UPDATE budgets SET runtime_seconds=1200", 1},
		{"slot", "", 0},
		{"budget", "UPDATE budgets SET limit_microcredits=15000000", 1},
		{"concurrency", "UPDATE repositories SET concurrency_limit=1", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _, set := funded(t)
			if tc.setup != "" {
				execSQL(t, a.db, tc.setup)
			}
			// Independent set locks. The account case also uses separate budgets.
			if tc.name == "account" || tc.name == "slot" {
				execSQL(t, a.db, `INSERT INTO repositories(github_id,installation_id,account_id,concurrency_limit) VALUES(23,11,1,2);
     INSERT INTO budgets SELECT 23,limit_microcredits,runtime_seconds,cap_per_minute FROM budgets WHERE repository_id=22;
     INSERT INTO scale_sets(repository_id,arch,github_id) VALUES(23,'arm64',82)`)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			start := make(chan struct{})
			var wg sync.WaitGroup
			var results [2]bool
			for i := range 2 {
				wg.Go(func() {
					<-start
					target := set.ID
					if tc.name == "account" || tc.name == "slot" {
						target += int64(i)
					}
					ok, err := reserveRequest(ctx, a.db, target, int64(901+i), candidate(int32(i)*tc.slot))
					if err != nil {
						t.Error(err)
					}
					results[i] = ok
				})
			}
			close(start)
			wg.Wait()
			if results[0] == results[1] {
				t.Fatal(results)
			}
			checkSQL(t, a.db, "SELECT count(*)=1 FROM open_holds")
			checkSQL(t, a.db, "SELECT count(*)=1 FROM leases")
			if tc.name == "account" {
				checkSQL(t, a.db, "SELECT held=20000000 AND balance-held=10000000 FROM account_balances WHERE id=1")
			}
		})
	}
}

func TestFundedDiscovery(t *testing.T) {
	for _, mode := range []string{"decline", "lost response", "unfunded", "rollback"} {
		t.Run(mode, func(t *testing.T) {
			a, remote, set := funded(t)
			ctx := t.Context()
			if _, err := a.grants.Capacity(ctx, set); err != nil {
				t.Fatal(err)
			}
			checkSQL(t, a.db, "SELECT count(*)=0 FROM credit_holds")
			if mode == "unfunded" {
				execSQL(t, a.db, "UPDATE budgets SET limit_microcredits=1")
			}
			if mode == "rollback" {
				execSQL(t, a.db, "ALTER TABLE github_requests ADD CHECK(state<>'pending')")
			}
			calls := 0
			remote.next = &scriptedSession{messages: []*scaleset.RunnerScaleSetMessage{message(t, "available")}, acquire: func(ids []int64) ([]int64, error) {
				calls++
				checkSQL(t, a.db, `SELECT count(*)=1 FROM open_holds h JOIN leases l ON l.id=h.lease_id
    JOIN github_requests r USING(set_id,request_id) WHERE r.state='pending' AND h.amount=10000000`)
				if mode == "lost response" {
					return nil, io.ErrUnexpectedEOF
				}
				return nil, nil
			}}
			err := a.listenOnce(ctx, set)
			if mode == "rollback" {
				if err == nil || errors.Is(err, io.EOF) {
					t.Fatal(err)
				}
			} else if mode == "lost response" {
				if !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Fatal(err)
				}
				remote.next = &scriptedSession{messages: []*scaleset.RunnerScaleSetMessage{message(t, "available")}}
				if err = a.listenOnce(ctx, set); !errors.Is(err, io.EOF) {
					t.Fatal(err)
				}
			} else if !errors.Is(err, io.EOF) {
				t.Fatal(err)
			}
			switch mode {
			case "unfunded", "rollback":
				if calls != 0 {
					t.Fatal(calls)
				}
				checkSQL(t, a.db, "SELECT count(*)=0 FROM credit_holds")
				checkSQL(t, a.db, "SELECT count(*)=0 FROM leases")
			case "decline":
				if calls != 1 {
					t.Fatal(calls)
				}
				checkSQL(t, a.db, "SELECT count(*)=0 FROM open_holds")
				checkSQL(t, a.db, "SELECT count(*)=1 FROM leases WHERE removed_at IS NOT NULL")
				checkSQL(t, a.db, "SELECT count(*)=1 FROM ledger_transactions WHERE kind='no_start' AND amount=0")
			case "lost response":
				if calls != 1 {
					t.Fatal(calls)
				}
				checkSQL(t, a.db, "SELECT count(*)=1 FROM open_holds")
				checkSQL(t, a.db, "SELECT count(*)=1 FROM leases WHERE removed_at IS NULL")
			}
		})
	}
}

func heldLease(t *testing.T, a *App, set Set) uuid.UUID {
	t.Helper()
	if ok, err := reserveRequest(t.Context(), a.db, set.ID, 901, candidate(0)); err != nil || !ok {
		t.Fatal(ok, err)
	}
	var lease uuid.UUID
	if err := a.db.QueryRow(t.Context(), "SELECT id FROM leases WHERE request_id=901").Scan(&lease); err != nil {
		t.Fatal(err)
	}
	return lease
}

func cleanupLease(t *testing.T, db *pgxpool.Pool, id uuid.UUID) {
	t.Helper()
	if err := pgx.BeginFunc(t.Context(), db, func(tx pgx.Tx) error { return scheduler.ConfirmRemoved(t.Context(), tx, id) }); err != nil {
		t.Fatal(err)
	}
}

func TestSettlement(t *testing.T) {
	for _, self := range []bool{false, true} {
		t.Run(map[bool]string{false: "transfer", true: "self"}[self], func(t *testing.T) {
			a, _, set := funded(t)
			ctx := t.Context()
			if self {
				execSQL(t, a.db, "UPDATE devices SET account_id=1")
			}
			lease := heldLease(t, a, set)
			// Changing the current policy cannot reprice a lease. Physical cleanup
			// may complete before the REST poll that confirms execution.
			cleanupLease(t, a.db, lease)
			execSQL(t, a.db, "UPDATE budgets SET runtime_seconds=1,cap_per_minute=1; UPDATE devices SET calibration_id=NULL")
			var name string
			if err := a.db.QueryRow(ctx, "SELECT runner_name FROM leases WHERE id=$1", lease).Scan(&name); err != nil {
				t.Fatal(err)
			}
			execSQL(t, a.db, "UPDATE github_requests SET state='completed',runner_id=44,runner_name=$1", name)
			start := time.Now().UTC().Truncate(time.Second)
			finish := start.Add(150 * time.Second)
			j := job{ID: 9007199254741019, RunID: 3001, Attempt: 2, Labels: []string{"forge-linux-arm64"}, Status: "completed",
				Conclusion: "failure", RunnerID: 44, RunnerName: name, Started: &start, Finished: &finish}
			key := credits.Attempt{Repository: 22, Run: 3001, Number: 2, Job: j.ID}
			record := func(j job, rest bool) {
				if err := recordJob(ctx, a.db, 22, j, rest); err != nil {
					t.Fatal(err)
				}
			}
			reject := func() {
				if _, err := credits.Settle(ctx, a.db, lease, key); !errors.Is(err, credits.ErrUnconfirmed) {
					t.Fatal(err)
				}
			}
			record(j, false)
			reject()
			other := j
			other.RunnerID++
			record(other, true)
			reject()
			record(j, true)
			other.Finished = &start
			record(other, false)
			var wg sync.WaitGroup
			var results [5]credits.Resolution
			for i := range results {
				wg.Go(func() {
					result, err := credits.Settle(ctx, a.db, lease, key)
					if err != nil {
						t.Error(err)
					}
					results[i] = result
				})
			}
			wg.Wait()
			// Replay on a new pool after a simulated lost commit acknowledgement.
			db, err := pgxpool.NewWithConfig(ctx, a.db.Config())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			got, err := credits.Settle(ctx, db, lease, key)
			if err != nil || got.Charged != 2500000 || got.Released != 7500000 {
				t.Fatal(got, err)
			}
			for _, r := range results {
				if r != got {
					t.Fatal(results)
				}
			}
			key.Number++
			if _, err := credits.Settle(ctx, db, lease, key); !errors.Is(err, credits.ErrConflict) {
				t.Fatal(err)
			}
			if _, err := credits.Release(ctx, db, lease, "host_failure"); !errors.Is(err, credits.ErrConflict) {
				t.Fatal(err)
			}
			checkSQL(t, db, "SELECT count(*)=1 FROM ledger_transactions WHERE kind='usage'")
			checkSQL(t, db, "SELECT held=0 AND spent=2500000 FROM repository_spending WHERE repository_id=22")
			if self {
				checkSQL(t, db, "SELECT balance=30000000 AND held=0 AND spent=2500000 AND earned=2500000 FROM account_balances WHERE id=1")
			} else {
				checkSQL(t, db, "SELECT balance=27500000 AND held=0 AND spent=2500000 FROM account_balances WHERE id=1")
				checkSQL(t, db, "SELECT balance=2500000 AND pending=0 AND earned=2500000 FROM account_balances WHERE id=2")
			}
			for range 2 {
				if err := credits.Reverse(ctx, db, got.ID, 1, "test correction"); err != nil {
					t.Fatal(err)
				}
			}
			checkSQL(t, db, "SELECT balance=30000000 FROM account_balances WHERE id=1")
			checkSQL(t, db, "SELECT spent=0 FROM repository_spending WHERE repository_id=22")
			checkSQL(t, db, "SELECT count(*)=6 AND sum(delta)=0 FROM postings")
			for _, sql := range []string{"DELETE FROM ledger_transactions", "UPDATE credit_holds SET amount=1", "UPDATE pricing_versions SET model='new'"} {
				if _, err := db.Exec(ctx, sql); err == nil {
					t.Fatal("mutable history", sql)
				}
			}
		})
	}
}

func TestReleaseDoesNotReallocateVM(t *testing.T) {
	a, _, set := funded(t)
	ctx := t.Context()
	lease := heldLease(t, a, set)
	if _, err := credits.Release(ctx, a.db, lease, "unknown"); !errors.Is(err, credits.ErrUnconfirmed) {
		t.Fatal(err)
	}
	for range 2 {
		result, err := credits.Release(ctx, a.db, lease, "host_failure")
		if err != nil || result.Released != 10*pricing.Unit || result.Charged != 0 {
			t.Fatal(result, err)
		}
	}
	checkSQL(t, a.db, "SELECT held=0 AND balance=30000000 FROM account_balances WHERE id=1")
	if ok, err := reserveRequest(ctx, a.db, set.ID, 902, candidate(0)); ok || err != nil {
		t.Fatal("reused ambiguous slot", err)
	}
	cleanupLease(t, a.db, lease)
	if ok, err := reserveRequest(ctx, a.db, set.ID, 902, candidate(0)); !ok || err != nil {
		t.Fatal("slot not freed", err)
	}
	cleanupLease(t, a.db, lease)
	checkSQL(t, a.db, "SELECT generation=2 AND removed_at IS NULL FROM leases WHERE request_id=902")
}

func TestReservationFences(t *testing.T) {
	a, _, set := funded(t)
	ctx := t.Context()
	for _, change := range []string{
		"UPDATE allocator_epoch SET epoch=2",
		"UPDATE devices SET session_epoch=2",
		"UPDATE device_sessions SET inventory_revision=2",
		"UPDATE device_sessions SET inventory_seq=2",
		"UPDATE devices SET revoked_at=now()",
		"UPDATE devices SET calibration_id=NULL",
		"UPDATE repositories SET access_paused=true",
		"UPDATE installations SET suspended_at=now()",
		"UPDATE device_sessions SET last_seen_at=now()-interval '1 minute'",
		`UPDATE device_sessions SET inventory=inventory||'{"accepting":false}'`,
		`UPDATE device_sessions SET inventory=inventory||'{"slots":[{"slot":0,"stage":"retiring"}]}'`,
		`UPDATE device_sessions SET inventory=inventory||'{"slots":[{"slot":1,"stage":"quarantined"}]}'`,
		`UPDATE device_sessions SET inventory=inventory||'{"slots":[{"slot":0,"stage":"ready","claim":{}}]}'`,
		`UPDATE device_sessions SET inventory=jsonb_set(inventory,'{limits,max_jobs}','1')`,
		`UPDATE device_sessions SET heartbeat=heartbeat||'{"template":"new"}'`,
		`UPDATE device_sessions SET heartbeat=heartbeat||'{"arch":"x64"}'`,
	} {
		tx, err := a.db.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(ctx, change); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(ctx, "INSERT INTO github_requests(set_id,request_id,scale_job_id,run_id,state) VALUES($1,901,'job',3001,'available')", set.ID); err != nil {
			t.Fatal(err)
		}
		ok, err := scheduler.Reserve(ctx, tx, set.ID, 901, candidate(0))
		if err != nil || ok {
			t.Error(change, ok, err)
		}
		if err = tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAcquisitionRequiresOpenHold(t *testing.T) {
	a, _, set := funded(t)
	ctx := t.Context()
	lease := heldLease(t, a, set)
	calls := 0
	s := stream{db: a.db, set: set, capacity: 1, session: &scriptedSession{acquire: func(ids []int64) ([]int64, error) { calls++; return ids, nil }}}
	if _, err := credits.Release(ctx, a.db, lease, "no_start"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Acquire(ctx, set.ID, []int64{901}); err == nil || calls != 0 {
		t.Fatal("acquired after release", err, calls)
	}
}

func TestUnknownOutcomeDeadline(t *testing.T) {
	a, _, set := funded(t)
	ctx := t.Context()
	lease := heldLease(t, a, set)
	// Advance through all deadlines without sleeping.
	execSQL(t, a.db, `UPDATE leases SET reserved_at=reserved_at-interval '1 day',
   offer_by=offer_by-interval '1 day',startup_by=startup_by-interval '1 day',
   register_by=register_by-interval '1 day',runtime_by=runtime_by-interval '1 day',
   reconcile_by=reconcile_by-interval '1 day'`)
	got, err := credits.Release(ctx, a.db, lease, "unknown")
	if err != nil || got.Charged != 0 || got.Released != 10*pricing.Unit {
		t.Fatal(got, err)
	}
	checkSQL(t, a.db, "SELECT removed_at IS NULL FROM leases WHERE id=$1", lease)
}

func TestHeldCreditsCannotBeReversed(t *testing.T) {
	a, _, set := funded(t)
	heldLease(t, a, set)
	var grant uuid.UUID
	if err := a.db.QueryRow(t.Context(), "SELECT id FROM ledger_transactions WHERE kind='grant'").Scan(&grant); err != nil {
		t.Fatal(err)
	}
	if err := credits.Reverse(t.Context(), a.db, grant, 1, "unavailable"); !errors.Is(err, credits.ErrInsufficient) {
		t.Fatal(err)
	}
	checkSQL(t, a.db, "SELECT balance-held=20000000 FROM account_balances WHERE id=1")
}
