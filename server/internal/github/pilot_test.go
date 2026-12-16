package github

import (
	"encoding/json"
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
	"github.com/google/uuid"
	"github.com/mr-anvesh/forge/server/internal/protocol"
)

func newPilot(t *testing.T) (*Pilot, *fakeRemote) {
	t.Helper()
	return pilotForArch(t, "arm64")
}

func pilotForArch(t *testing.T, arch string) (*Pilot, *fakeRemote) {
	t.Helper()
	a, remote := newTestApp(t)
	if err := a.enable(t.Context(), "user", demo, arch); err != nil {
		t.Fatal(err)
	}
	sets, err := a.enabled(t.Context())
	if err != nil || len(sets) != 1 {
		t.Fatal(err)
	}
	s := sets[0]
	a.cfg.PilotSet = s.ID
	a.cfg.PilotDevice = "node"
	execSQL(t, a.db, `INSERT INTO devices(id,token_hash,session_epoch) VALUES('node','paired',1);
 INSERT INTO device_sessions(device_id,session_epoch,last_seq,last_seen_at,inventory_revision,inventory_seq,heartbeat,inventory)
 VALUES('node',1,1,now(),1,1,
 '{"arch":"arm64","template":"ubuntu-24.04-r1","driver":"qemu","capacity":1}',
 '{"template":"ubuntu-24.04-r1","driver":"qemu","accepting":true,"runner":true,"slots":[],
 "limits":{"cpu":2,"memory_mib":5120,"disk_gib":80,"max_jobs":1,"warm":0}}')`)
	p, err := a.StartPilot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	a.Register(mux)
	loginResponse := httptest.NewRecorder()
	a.save(loginResponse, login{csrf: "valid", token: "user"}, 60)
	do := func(method, path string, form url.Values, want int) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
		req.AddCookie(loginResponse.Result().Cookies()[0])
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatal(rec.Code, rec.Body.String())
		}
		if method == "GET" && !strings.Contains(rec.Body.String(), "Single-slot pilot") {
			t.Fatal(rec.Body.String())
		}
	}
	do("GET", "/github/", nil, 200)
	f := url.Values{"action": {"grant"}, "set": {"1"}, "device": {"node"}, "credits": {"30"}, "reason": {"pilot"}, "operation": {uuid.NewString()}}
	do("POST", "/github/pilot", f, 403)
	f.Set("csrf", "valid")
	for range 2 {
		do("POST", "/github/pilot", f, 303)
	}
	f.Set("credits", "11")
	do("POST", "/github/pilot", f, 409)
	f.Set("credits", "30")
	f.Set("action", "calibrate")
	do("POST", "/github/pilot", f, 409)
	f.Set("report", fmt.Sprintf(`{"suite":"forge-linux-r2","unix_time":%d,
 "configuration":{"arch":"%s","template":"ubuntu-24.04-r1","driver":"qemu","vcpu":2,"memory_mib":4096,"disk_gib":40,"concurrency":1},
 "median_ns":{"compile":100,"javascript":100,"compression":100,"memory":100,"disk":100,"crypto":100}}`, time.Now().Unix(), arch))
	do("POST", "/github/pilot", f, 303)
	checkSQL(t, p.db, "SELECT balance=30000000 FROM account_balances WHERE id=1")
	return p, remote
}

func acquirePilot(t *testing.T, p *Pilot, remote *fakeRemote, id int64) {
	t.Helper()
	available := message(t, "available")
	available.JobAvailableMessages[0].RunnerRequestID = id
	available.JobAvailableMessages[0].RequestLabels = []string{p.set.label()}
	remote.next = &scriptedSession{messages: []*scaleset.RunnerScaleSetMessage{available}, acquire: func(ids []int64) ([]int64, error) {
		checkSQL(t, p.db, "SELECT count(*)=1 FROM pilot_runs JOIN open_holds USING(lease_id) WHERE retired_at IS NULL")
		return ids, nil
	}}
	if err := p.app.listenOnce(t.Context(), p.set); !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	checkSQL(t, p.db, "SELECT state='acquired' FROM github_requests WHERE request_id=$1", id)
	var epoch int32
	if err := p.db.QueryRow(t.Context(), "SELECT session_epoch FROM devices WHERE id=$1", p.device).Scan(&epoch); err != nil {
		t.Fatal(err)
	}
	if o, l, err := p.Dispatch(t.Context(), p.device, epoch); err != nil || o != nil || l != nil {
		t.Fatal("premature dispatch", err)
	}
	assigned := &scaleset.RunnerScaleSetMessage{MessageID: 8, Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1},
		JobAssignedMessages: []*scaleset.JobAssigned{{JobMessageBase: available.JobAvailableMessages[0].JobMessageBase}}}
	remote.next = &scriptedSession{messages: []*scaleset.RunnerScaleSetMessage{assigned, assigned}}
	if err := p.app.listenOnce(t.Context(), p.set); !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
}

func claimPilot(t *testing.T, p *Pilot, vm string) protocol.Offer {
	t.Helper()
	o, l, err := p.Dispatch(t.Context(), p.device, 1)
	if err != nil || o == nil || l != nil {
		t.Fatal("missing offer", err)
	}
	raw, _ := json.Marshal(o)
	if _, err := protocol.Decode(raw); err != nil {
		t.Fatal(err)
	}
	retry, l, err := p.Dispatch(t.Context(), p.device, 1)
	if err != nil || retry == nil || *retry != *o || l != nil {
		t.Fatal("unstable offer", err)
	}
	deadline, _ := time.Parse(time.RFC3339, o.HardDeadline)
	execSQL(t, p.db, `UPDATE device_sessions SET inventory=jsonb_set(inventory,'{slots}',$1)`,
		fmt.Sprintf(`[{"slot":0,"stage":"ready","vm":"%s","claim":{"command_id":"%s","lease_id":"%s","generation":%d,"deadline":%d}}]`, vm, o.CommandID, o.LeaseID, o.Generation, deadline.Unix()))
	return *o
}

func TestPilotLifecycle(t *testing.T) {
	p, remote := newPilot(t)
	ctx := t.Context()
	calls := 0
	remote.jit = func(name string) (*scaleset.RunnerScaleSetJitRunnerConfig, error) {
		calls++
		checkSQL(t, p.db, "SELECT launch_intent_at IS NOT NULL AND delivery_at IS NULL FROM pilot_runs WHERE retired_at IS NULL")
		remote.registered = &scaleset.RunnerReference{ID: 40 + calls, Name: name, RunnerScaleSetID: p.set.RemoteID}
		return &scaleset.RunnerScaleSetJitRunnerConfig{EncodedJITConfig: "cHJpdmF0ZQ==", Runner: remote.registered}, nil
	}
	for i := 1; i <= 2; i++ {
		id := int64(900 + i)
		acquirePilot(t, p, remote, id)
		vm := fmt.Sprintf("forge-pool-%024x", i)
		offer := claimPilot(t, p, vm)
		if offer.Generation != int32(i) {
			t.Fatal("generation did not advance")
		}
		_, launch, err := p.Dispatch(ctx, p.device, 1)
		if err != nil || launch == nil || launch.VM != vm || launch.CommandID != offer.CommandID || launch.Config != "cHJpdmF0ZQ==" {
			t.Fatal("missing launch", err)
		}
		if _, again, err := p.Dispatch(ctx, p.device, 1); err != nil || again != nil || calls != i {
			t.Fatal("JIT replay", err)
		}
		checkSQL(t, p.db, "SELECT bool_and(p::text NOT LIKE '%cHJpdmF0ZQ%') FROM pilot_runs p")
		execSQL(t, p.db, `UPDATE device_sessions SET inventory=jsonb_set(inventory,'{slots,0,stage}','"running"')`)
		if _, _, err = p.Dispatch(ctx, p.device, 1); err != nil {
			t.Fatal(err)
		}
		checkSQL(t, p.db, "SELECT started_at IS NOT NULL FROM pilot_runs WHERE retired_at IS NULL")
		finished := message(t, "canceled")
		completion := finished.JobCompletedMessages[0]
		completion.RunnerRequestID = id
		completion.RunnerName = remote.registered.Name
		completion.RunnerID = remote.registered.ID
		completion.Result = "success"
		remote.next = &scriptedSession{messages: []*scaleset.RunnerScaleSetMessage{finished}}
		if err = p.app.listenOnce(ctx, p.set); !errors.Is(err, io.EOF) {
			t.Fatal(err)
		}
		if err = p.reconcileRun(ctx); err != nil {
			t.Fatal(err)
		}
		if o, l, err := p.Dispatch(ctx, p.device, 1); err != nil || o != nil || l != nil {
			t.Fatal("no teardown", err)
		}
		checkSQL(t, p.db, "SELECT count(*)=1 FROM leases WHERE removed_at IS NULL")
		execSQL(t, p.db, `UPDATE device_sessions SET inventory=jsonb_set(inventory,'{slots}','[]')`)
		if _, _, err = p.Dispatch(ctx, p.device, 1); err != nil {
			t.Fatal(err)
		}
		if err = p.reconcileRun(ctx); err != nil || remote.registered != nil {
			t.Fatal("stale runner", err)
		}
		checkSQL(t, p.db, "SELECT count(*)=1 FROM open_holds")
		start := time.Now().UTC().Truncate(time.Second)
		end := start.Add(150 * time.Second)
		j := job{ID: 1001, RunID: 3001, Attempt: i, Labels: []string{p.set.label()}, Status: "completed", Conclusion: "success", RunnerID: int64(completion.RunnerID), RunnerName: completion.RunnerName, Started: &start, Finished: &end}
		// Bury the completion outside the recent run window. Only the
		// targeted REST scan can find this rerun.
		p.app.api = githubAPI(t, func(req *http.Request) (int, string) {
			if req.URL.Path == "/repos/test/demo/actions/runs/3001/jobs" && req.URL.Query().Get("filter") == "all" {
				body, _ := json.Marshal(map[string]any{"jobs": []job{j}})
				return 200, string(body)
			}
			return 200, `{"workflow_runs":[]}`
		})
		if err = p.app.scan(ctx, p.set.Repo, new(int)); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err = p.reconcileRun(ctx); err != nil {
				t.Fatal(err)
			}
		}
		checkSQL(t, p.db, "SELECT count(*)=0 FROM open_holds")
		checkSQL(t, p.db, "SELECT count(*)=$1 FROM ledger_transactions WHERE kind='usage' AND amount=2500000", i)
	}
	checkSQL(t, p.db, "SELECT count(distinct vm)=2 AND count(distinct runner_id)=2 AND count(distinct lease_id)=2 FROM pilot_runs")
}

func TestPilotFencesAndNoStart(t *testing.T) {
	for _, change := range []string{"UPDATE allocator_epoch SET epoch=2", "UPDATE devices SET session_epoch=2", "UPDATE github_requests SET state='completed'", "UPDATE repositories SET access_paused=true", "UPDATE device_slots SET generation=2", `UPDATE device_sessions SET heartbeat=heartbeat||'{"arch":"x64"}'`} {
		t.Run(change, func(t *testing.T) {
			p, remote := newPilot(t)
			acquirePilot(t, p, remote, 901)
			claimPilot(t, p, "vm")
			execSQL(t, p.db, change)
			epoch := int32(1)
			if strings.Contains(change, "session_epoch") {
				epoch = 2
			}
			if o, l, err := p.Dispatch(t.Context(), p.device, epoch); err != nil || o != nil || l != nil {
				t.Fatal("unsafe dispatch", err)
			}
			checkSQL(t, p.db, "SELECT count(*)=1 FROM ledger_transactions WHERE kind='no_start'")
			checkSQL(t, p.db, "SELECT removed_at IS NULL FROM leases")
		})
	}
}

func TestPilotLostJIT(t *testing.T) {
	p, remote := newPilot(t)
	acquirePilot(t, p, remote, 901)
	claimPilot(t, p, "vm")
	calls := 0
	remote.jit = func(string) (*scaleset.RunnerScaleSetJitRunnerConfig, error) {
		calls++
		return nil, errors.New("sensitive response")
	}
	if _, launch, err := p.Dispatch(t.Context(), p.device, 1); err == nil || launch != nil || strings.Contains(err.Error(), "sensitive") {
		t.Fatal("unexpected response")
	}
	restarted, err := p.app.StartPilot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, l, err := restarted.Dispatch(t.Context(), p.device, 1); err != nil || l != nil || calls != 1 {
		t.Fatal("replayed uncertain launch", err)
	}
	checkSQL(t, p.db, "SELECT count(*)=1 FROM open_holds")
}

func TestPilotScopeAndCapability(t *testing.T) {
	p, _ := pilotForArch(t, "x64")
	ctx := t.Context()
	execSQL(t, p.db, `UPDATE device_sessions SET heartbeat=heartbeat||'{"arch":"x64"}'`)
	check := func(s Set, want int) {
		t.Helper()
		if n, err := p.Capacity(ctx, s); err != nil || n != want {
			t.Fatalf("capacity %d, want %d, err %v", n, want, err)
		}
	}
	check(p.set, 1)
	execSQL(t, p.db, "UPDATE budgets SET limit_microcredits=9999999")
	check(p.set, 0)
	execSQL(t, p.db, "UPDATE budgets SET limit_microcredits=10000000")
	check(p.set, 1)
	other := p.set
	other.ID++
	check(other, 0)
	execSQL(t, p.db, `UPDATE device_sessions SET inventory=inventory-'runner'`)
	check(p.set, 0)
	execSQL(t, p.db, `UPDATE device_sessions SET inventory=inventory||'{"runner":true,"slots":[{"slot":0,"stage":"quarantined"}]}'`)
	check(p.set, 0)
}

func TestPilotRejectsChangedSessionDuringJIT(t *testing.T) {
	p, remote := newPilot(t)
	acquirePilot(t, p, remote, 901)
	claimPilot(t, p, "vm")
	remote.jit = func(name string) (*scaleset.RunnerScaleSetJitRunnerConfig, error) {
		execSQL(t, p.db, "UPDATE devices SET session_epoch=2")
		return &scaleset.RunnerScaleSetJitRunnerConfig{Runner: &scaleset.RunnerReference{ID: 42, Name: name, RunnerScaleSetID: p.set.RemoteID}, EncodedJITConfig: "cHJpdmF0ZQ=="}, nil
	}
	if _, l, err := p.Dispatch(t.Context(), p.device, 1); err == nil || l != nil {
		t.Fatal("delivered after reconnect")
	}
	checkSQL(t, p.db, "SELECT launch_intent_at IS NOT NULL AND delivery_at IS NULL FROM pilot_runs")
}

func TestPilotCancellationBeforeOffer(t *testing.T) {
	p, remote := newPilot(t)
	execSQL(t, p.db, "UPDATE budgets SET limit_microcredits=10000000")
	acquirePilot(t, p, remote, 901)
	remote.next = &scriptedSession{messages: []*scaleset.RunnerScaleSetMessage{message(t, "canceled")}}
	if err := p.app.listenOnce(t.Context(), p.set); !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	if err := p.reconcileRun(t.Context()); err != nil {
		t.Fatal(err)
	}
	checkSQL(t, p.db, "SELECT count(*)=0 FROM open_holds")
	checkSQL(t, p.db, "SELECT l.removed_at IS NOT NULL AND p.retired_at IS NOT NULL AND p.offered_at IS NULL FROM pilot_runs p JOIN leases l ON p.lease_id=l.id")
}
