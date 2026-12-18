package github

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/jackc/pgx/v5"
)

func networkFixture(t *testing.T) (*App, *fakeRemote, Set) {
	t.Helper()
	a, remote, set := funded(t)
	a.grants = nil
	a.cfg.NetworkSets = []int64{set.ID}
	execSQL(t, a.db, `UPDATE device_sessions SET inventory=inventory||'{"runner":true}';`)
	if _, err := a.StartNetwork(t.Context()); err != nil {
		t.Fatal(err)
	}
	return a, remote, set
}

func elected(t *testing.T, a *App, work func(*allocator)) {
	t.Helper()
	err := a.own(t.Context(), 0, func(ctx context.Context, epoch int64) error {
		n := a.newTerm(epoch)
		if err := n.adopt(ctx); err != nil {
			return err
		}
		a.network = n
		work(n)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestNetworkFundedAcquisition(t *testing.T) {
	a, remote, set := networkFixture(t)
	ctx := t.Context()
	elected(t, a, func(n *allocator) {
		available := message(t, "available")
		calls := 0
		assigned := &scaleset.RunnerScaleSetMessage{MessageID: 8, Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1},
			JobAssignedMessages: []*scaleset.JobAssigned{{JobMessageBase: available.JobAvailableMessages[0].JobMessageBase}}}
		session := &scriptedSession{messages: []*scaleset.RunnerScaleSetMessage{available, available, assigned, assigned}, acquire: func(ids []int64) ([]int64, error) {
			calls++
			checkSQL(t, a.db, "SELECT count(*)=1 FROM open_holds h JOIN pilot_runs p USING(lease_id) WHERE p.authorized_at IS NULL")
			return ids, nil
		}}
		remote.next = session
		if err := a.listenOnce(ctx, set); !errors.Is(err, io.EOF) {
			t.Fatal(err)
		}
		if calls != 1 || len(session.polls) < 2 || session.polls[1] != 1 {
			t.Fatal("lost funded capacity or reacquired work", calls, session.polls)
		}
		checkSQL(t, a.db, "SELECT count(*)=1 FROM leases WHERE request_id=901 AND placement->>'score' IS NOT NULL")
		checkSQL(t, a.db, "SELECT count(*)=1 FROM pilot_runs WHERE authorized_at IS NOT NULL")
	})
}

func TestNetworkMatrixAndTakeover(t *testing.T) {
	a, _, set := networkFixture(t)
	ctx := t.Context()
	execSQL(t, a.db, `
 INSERT INTO repositories(github_id,installation_id,account_id,concurrency_limit,full_name) VALUES(23,11,1,2,'test/second');
 INSERT INTO budgets VALUES(23,100000000,600,1000000);
 INSERT INTO scale_sets(repository_id,arch,github_id) VALUES(23,'arm64',81),(23,'x64',82);
 INSERT INTO devices(id,account_id,session_epoch,token_hash) VALUES('second',2,1,'other');
 INSERT INTO calibrations(device_id,version,arch,driver,template,vcpu,memory_mib,disk_gib,concurrency,median_ns,measured_at,valid_until)
 SELECT 'second',version,arch,driver,template,vcpu,memory_mib,disk_gib,concurrency,median_ns,measured_at,valid_until FROM calibrations;
 UPDATE devices SET calibration_id=2 WHERE id='second';
 INSERT INTO device_sessions(device_id,session_epoch,last_seq,last_seen_at,inventory_revision,inventory_seq,heartbeat,inventory)
 SELECT 'second',1,1,now(),1,1,heartbeat,inventory FROM device_sessions;`)
	a.cfg.NetworkSets = []int64{set.ID, 2, 3}
	var previous *allocator
	elected(t, a, func(n *allocator) {
		previous = n
		if err := a.own(ctx, 0, func(context.Context, int64) error { t.Fatal("duplicate owner"); return nil }); !errors.Is(err, errOwnership) {
			t.Fatal(err)
		}
		var listen func(int) error
		listen = func(i int) error {
			if i == len(n.ids) {
				if err := n.allocate(ctx); err != nil {
					return err
				}
				checkSQL(t, a.db, "SELECT count(*)=2 AND count(DISTINCT repository_id)=2 AND count(DISTINCT device_id)=2 FROM leases WHERE request_id IS NULL")
				checkSQL(t, a.db, "SELECT wait_reason LIKE 'capacity:%x64%' FROM scale_sets WHERE id=3")
				for _, device := range []string{"node", "second"} {
					offers, launch, err := n.dispatch(ctx, device, 1)
					if err != nil || len(offers) != 1 || launch != nil {
						t.Fatalf("offer %v %v", offers, err)
					}
				}
				execSQL(t, a.db, "UPDATE device_sessions SET last_seen_at=now()-interval '1 minute' WHERE device_id='second'")
				return n.reconcile(ctx)
			}
			return a.own(ctx, n.ids[i], func(ctx context.Context, epoch int64) error {
				execSQL(t, a.db, "UPDATE scale_sets SET observed_epoch=$1,assigned=2 WHERE id=$2", n.allocator, n.ids[i])
				return listen(i + 1)
			})
		}
		if err := listen(0); err != nil {
			t.Fatal(err)
		}
	})
	if err := previous.allocate(ctx); !errors.Is(err, errOwnership) {
		t.Fatal("lost lock accepted", err)
	}
	elected(t, a, func(n *allocator) {
		if n.allocator <= previous.allocator {
			t.Fatal("epoch not advanced")
		}
		if _, _, err := previous.dispatch(ctx, "node", 1); !errors.Is(err, errOwnership) {
			t.Fatal("stale dispatch", err)
		}
		checkSQL(t, a.db, "SELECT count(*)=2 FROM leases WHERE removed_at IS NULL AND leader_epoch=$1", n.allocator)
	})
}

func TestNetworkListenerFencing(t *testing.T) {
	a, _, set := networkFixture(t)
	var old fence
	err := a.own(t.Context(), set.ID, func(ctx context.Context, epoch int64) error {
		old = fence{set: set.ID, listener: epoch}
		return pgx.BeginFunc(ctx, a.db, func(tx pgx.Tx) error { return old.check(ctx, tx) })
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := pgx.BeginFunc(t.Context(), a.db, func(tx pgx.Tx) error { return old.check(t.Context(), tx) }); !errors.Is(err, errOwnership) {
		t.Fatal(err)
	}
}

func TestNetworkBusyRestartAndDelayedCompletion(t *testing.T) {
	a, remote, set := networkFixture(t)
	ctx := t.Context()
	calls := 0
	var runner, command string
	remote.jit = func(name string) (*scaleset.RunnerScaleSetJitRunnerConfig, error) {
		calls++
		runner = name
		return &scaleset.RunnerScaleSetJitRunnerConfig{EncodedJITConfig: "cHJpdmF0ZQ==", Runner: &scaleset.RunnerReference{Name: name, ID: 44, RunnerScaleSetID: set.RemoteID}}, nil
	}
	elected(t, a, func(n *allocator) {
		err := a.own(ctx, set.ID, func(ctx context.Context, epoch int64) error {
			execSQL(t, a.db, "UPDATE scale_sets SET observed_epoch=$1,assigned=1", n.allocator)
			if err := n.allocate(ctx); err != nil {
				return err
			}
			offers, _, err := n.dispatch(ctx, "node", 1)
			if err != nil || len(offers) != 1 {
				t.Fatal(offers, err)
			}
			o := offers[0]
			command = o.CommandID
			deadline, _ := time.Parse(time.RFC3339, o.HardDeadline)
			execSQL(t, a.db, `UPDATE device_sessions SET inventory=jsonb_set(inventory,'{slots}',$1)`,
				fmt.Sprintf(`[{"slot":0,"stage":"ready","vm":"busy-vm","claim":{"command_id":"%s","lease_id":"%s","generation":%d,"deadline":%d}}]`, o.CommandID, o.LeaseID, o.Generation, deadline.Unix()))
			_, launch, err := n.dispatch(ctx, "node", 1)
			if err != nil || launch == nil || launch.CommandID != command {
				t.Fatal("missing launch", err)
			}
			execSQL(t, a.db, `UPDATE device_sessions SET inventory=jsonb_set(inventory,'{slots,0,stage}','"running"')`)
			if _, _, err := n.dispatch(ctx, "node", 1); err != nil {
				return err
			}
			started := message(t, "available").JobAvailableMessages[0]
			execSQL(t, a.db, `INSERT INTO github_requests(set_id,request_id,scale_job_id,run_id,state,runner_id,runner_name)
 VALUES(1,901,$1,3001,'running',44,$2)`, started.JobID, runner)
			execSQL(t, a.db, `UPDATE device_sessions SET last_seen_at=now()-interval '2 minutes';UPDATE scale_sets SET running=1`)
			return n.reconcile(ctx)
		})
		if err != nil {
			t.Fatal(err)
		}
	})
	elected(t, a, func(n *allocator) {
		execSQL(t, a.db, `UPDATE devices SET session_epoch=2;
 INSERT INTO device_sessions(device_id,session_epoch,last_seq,last_seen_at,inventory_revision,inventory_seq,heartbeat,inventory)
 SELECT device_id,2,1,now(),1,1,heartbeat,inventory FROM device_sessions`)
		offers, launch, err := n.dispatch(ctx, "node", 2)
		if err != nil || launch != nil || len(offers) != 1 || offers[0].CommandID != command || offers[0].LeaderEpoch != n.allocator || offers[0].SessionEpoch != 2 {
			t.Fatal("busy lease did not survive takeover", err, offers)
		}
		completed := message(t, "canceled")
		completed.JobCompletedMessages[0].RunnerID = 44
		completed.JobCompletedMessages[0].RunnerName = runner
		completed.JobCompletedMessages[0].Result = "success"
		late := message(t, "available")
		late.Statistics.TotalAssignedJobs = 1
		remote.next = &scriptedSession{messages: []*scaleset.RunnerScaleSetMessage{completed, late, completed}}
		if err := a.listenOnce(ctx, set); !errors.Is(err, io.EOF) {
			t.Fatal(err)
		}
		checkSQL(t, a.db, "SELECT assigned=0 FROM scale_sets")
		checkSQL(t, a.db, "SELECT state='completed' FROM github_requests WHERE request_id=901")
		start := time.Now().Add(-time.Minute)
		finish := start.Add(30 * time.Second)
		j := job{ID: 101, RunID: 3001, Attempt: 2, Labels: []string{set.label()}, Status: "completed", Conclusion: "success", RunnerID: 44, RunnerName: runner, Started: &start, Finished: &finish}
		if err := recordJob(ctx, a.db, set.Repo.ID, j, true); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := n.reconcile(ctx); err != nil {
				t.Fatal(err)
			}
		}
		checkSQL(t, a.db, "SELECT count(*)=1 FROM ledger_transactions WHERE kind='usage' AND amount=500000")
		checkSQL(t, a.db, "SELECT count(*)=1 FROM leases")
		if calls != 1 {
			t.Fatal("replayed execution", calls)
		}
	})
}

func TestNetworkWarmSlotsAndSurplus(t *testing.T) {
	a, _, set := networkFixture(t)
	ctx := t.Context()
	execSQL(t, a.db, `UPDATE device_sessions SET inventory=jsonb_set(inventory,'{slots}',
 '[{"slot":0,"stage":"ready","vm":"a"},{"slot":1,"stage":"ready","vm":"b"}]')`)
	elected(t, a, func(n *allocator) {
		err := a.own(ctx, set.ID, func(ctx context.Context, epoch int64) error {
			execSQL(t, a.db, "UPDATE scale_sets SET observed_epoch=$1,assigned=2", n.allocator)
			if err := n.allocate(ctx); err != nil {
				return err
			}
			offers, _, err := n.dispatch(ctx, "node", 1)
			if err != nil || len(offers) != 2 || offers[0].Slot == offers[1].Slot {
				t.Fatal("missing funded offers", offers, err)
			}
			execSQL(t, a.db, "UPDATE scale_sets SET assigned=1")
			if err := n.allocate(ctx); err != nil {
				return err
			}
			checkSQL(t, a.db, "SELECT count(*)=1 FROM open_holds")
			checkSQL(t, a.db, "SELECT count(*)=2 FROM leases WHERE removed_at IS NULL")
			offers, _, err = n.dispatch(ctx, "node", 1)
			if err != nil || len(offers) != 1 {
				t.Fatal("surplus not withdrawn", err)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

func TestNetworkBackpressure(t *testing.T) {
	a, _, set := networkFixture(t)
	ctx := t.Context()
	elected(t, a, func(n *allocator) {
		err := a.own(ctx, set.ID, func(ctx context.Context, epoch int64) error {
			execSQL(t, a.db, "UPDATE scale_sets SET observed_epoch=$1,assigned=2", n.allocator)
			execSQL(t, a.db, "UPDATE budgets SET limit_microcredits=1")
			if err := n.allocate(ctx); err != nil {
				return err
			}
			checkSQL(t, a.db, "SELECT NOT discover AND wait_reason LIKE 'credits:%' FROM scale_sets")
			execSQL(t, a.db, "UPDATE budgets SET limit_microcredits=30000000; UPDATE device_sessions SET last_seen_at=now()-interval '46 seconds'")
			if err := n.allocate(ctx); err != nil {
				return err
			}
			checkSQL(t, a.db, "SELECT NOT discover AND wait_reason LIKE 'capacity:%' FROM scale_sets")
			checkSQL(t, a.db, "SELECT count(*)=0 FROM leases")
			execSQL(t, a.db, `UPDATE device_sessions SET last_seen_at=now(),inventory=jsonb_set(inventory,'{slots}','[]')`)
			if err := n.allocate(ctx); err != nil {
				return err
			}
			checkSQL(t, a.db, "SELECT count(*)=1 FROM open_holds")
			checkSQL(t, a.db, "SELECT placement#>>'{signals,Reliability}'='0.5' AND placement#>>'{signals,Locality}'='0' FROM leases")
			execSQL(t, a.db, "UPDATE accounts SET concurrency_limit=1")
			if err := n.allocate(ctx); err != nil {
				return err
			}
			checkSQL(t, a.db, "SELECT NOT discover AND wait_reason LIKE 'policy:%' FROM scale_sets")
			execSQL(t, a.db, "UPDATE scale_sets SET assigned=0")
			if err := n.allocate(ctx); err != nil {
				return err
			}
			checkSQL(t, a.db, "SELECT count(*)=0 FROM open_holds")
			checkSQL(t, a.db, "SELECT count(*)=1 FROM leases WHERE removed_at IS NOT NULL")
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

func TestNetworkLostAcquisition(t *testing.T) {
	a, remote, set := networkFixture(t)
	ctx := t.Context()
	available := message(t, "available")
	calls := 0
	acquire := func(ids []int64) ([]int64, error) { calls++; return nil, io.ErrUnexpectedEOF }
	elected(t, a, func(n *allocator) {
		remote.next = &scriptedSession{messages: []*scaleset.RunnerScaleSetMessage{available}, acquire: acquire}
		if err := a.listenOnce(ctx, set); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatal(err)
		}
		checkSQL(t, a.db, "SELECT state='pending' FROM github_requests")
	})
	elected(t, a, func(n *allocator) {
		assigned := &scaleset.RunnerScaleSetMessage{MessageID: 8, Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1}}
		remote.next = &scriptedSession{messages: []*scaleset.RunnerScaleSetMessage{available, assigned}, acquire: acquire}
		if err := a.listenOnce(ctx, set); !errors.Is(err, io.EOF) {
			t.Fatal(err)
		}
		if calls != 1 {
			t.Fatal("retried ambiguous acquisition", calls)
		}
		checkSQL(t, a.db, "SELECT count(*)=1 AND bool_and(authorized_at IS NOT NULL) FROM pilot_runs")
		checkSQL(t, a.db, "SELECT count(*)=1 FROM open_holds")
	})
}

// Keep a real SDK long poll open while the allocator and gateway reconcile.
type networkSession struct {
	scriptedSession
	opened chan int
}

func (s *networkSession) GetMessage(ctx context.Context, last, capacity int) (*scaleset.RunnerScaleSetMessage, error) {
	if last == 0 {
		return &scaleset.RunnerScaleSetMessage{MessageID: 9, Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1}}, nil
	}
	select {
	case s.opened <- capacity:
	case <-ctx.Done():
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestNetworkWorker(t *testing.T) {
	a, remote, _ := networkFixture(t)
	a.api = githubAPI(t, func(r *http.Request) (int, string) { return 200, `{"workflow_runs":[]}` })
	sess := &networkSession{opened: make(chan int, 1)}
	remote.next = sess
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	service, err := a.StartNetwork(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := service.Dispatch(ctx, "node", 1); !errors.Is(err, errOwnership) {
		t.Fatal("standby sent cancellation", err)
	}
	done := make(chan error, 1)
	go func() { done <- service.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
		if !sess.closed {
			t.Error("session left open")
		}
	}()
	select {
	case capacity := <-sess.opened:
		if capacity != 1 {
			t.Fatal("unbounded discovery during boot", capacity)
		}
	case <-ctx.Done():
		t.Fatal("network listener did not open")
	}
	offers, _, err := service.Dispatch(ctx, "node", 1)
	if err != nil || len(offers) != 1 {
		t.Fatal("gateway failed", offers, err)
	}
	checkSQL(t, a.db, "SELECT count(*)=1 FROM open_holds")
}

func TestNetworkOperator(t *testing.T) {
	a, _, set := networkFixture(t)
	execSQL(t, a.db, "INSERT INTO devices(id,token_hash) VALUES('new-node','new-token')")
	mux := http.NewServeMux()
	a.Register(mux)
	loginResponse := httptest.NewRecorder()
	a.save(loginResponse, login{csrf: "valid", token: "user"}, 60)
	request := func(method, path string, form url.Values, status int) string {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
		r.AddCookie(loginResponse.Result().Cookies()[0])
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, r)
		if rec.Code != status {
			t.Fatalf("got %d: %s", rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	page := request("GET", "/github/", nil, 200)
	if !strings.Contains(page, "Network execution") || !strings.Contains(page, "Repository scale sets") || strings.Contains(page, "zero runner capacity") {
		t.Fatal(page)
	}
	f := url.Values{"action": {"calibrate"}, "set": {"999"}, "csrf": {"valid"}, "device": {"new-node"}, "limit": {"4"}, "credits": {"60"}}
	f.Set("report", fmt.Sprintf(`{"suite":"forge-linux-r2","unix_time":%d,
 "configuration":{"arch":"arm64","template":"ubuntu-24.04-r1","driver":"qemu","vcpu":2,"memory_mib":4096,"disk_gib":40,"concurrency":2},
 "median_ns":{"compile":100,"javascript":100,"compression":100,"memory":100,"disk":100,"crypto":100}}`, time.Now().Unix()))
	request("POST", "/github/pilot", f, 400)
	f.Set("set", fmt.Sprint(set.ID))
	request("POST", "/github/pilot", f, 303)
	checkSQL(t, a.db, "SELECT concurrency_limit=4 FROM repositories")
	checkSQL(t, a.db, "SELECT concurrency=2 AND version='network-reference-v1' FROM calibrations WHERE device_id='new-node'")
}
