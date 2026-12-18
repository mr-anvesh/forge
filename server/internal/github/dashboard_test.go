package github

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mr-anvesh/forge/server/internal/credits"
	"github.com/mr-anvesh/forge/server/internal/telemetry"
	"github.com/mr-anvesh/forge/server/internal/web"
	"go.opentelemetry.io/otel"
)

func consoleClient(t *testing.T, a *App) func(string, url.Values, int) string {
	t.Helper()
	mux := http.NewServeMux()
	a.Register(mux)
	session := httptest.NewRecorder()
	a.save(session, login{token: "user", csrf: "csrf"}, 60)
	return func(path string, f url.Values, want int) string {
		t.Helper()
		method := "GET"
		if f != nil {
			method = "POST"
		}
		req := httptest.NewRequest(method, path, strings.NewReader(f.Encode()))
		if want != 302 && want != 401 {
			req.AddCookie(session.Result().Cookies()[0])
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s: %d instead of %d, %s", path, rec.Code, want, rec.Body.String())
		}
		return rec.Body.String()
	}
}

func TestDashboard(t *testing.T) {
	a, _, set := funded(t)
	do := consoleClient(t, a)
	for _, path := range []string{"/jobs", "/nodes", "/repositories", "/accounts/1/ledger", "/leases/" + uuid.NewString()} {
		do(path, nil, 302)
	}
	do("/nodes/node/drain", url.Values{}, 401)
	do("/nodes/node/drain", url.Values{}, 403)
	do("/accounts/0/ledger", nil, 403)
	do("/leases/"+uuid.NewString(), nil, 404)
	f := url.Values{"csrf": {"csrf"}, "account": {"1"}, "budget": {"50"}, "concurrency": {"2"}, "runtime": {"600"}, "cap": {"2000000"}, "reconciliation": {"300"}}
	do("/repositories/22/settings", f, 303)
	do("/repositories/23/settings", f, 403)
	checkSQL(t, a.db, "SELECT actor='github:45' FROM audit_events WHERE action='budgets.update'")
	if page := do("/repositories", nil, 200); !strings.Contains(page, "Maximum hold 20") || !strings.Contains(page, "runs-on: forge-linux-arm64") {
		t.Fatal(page)
	}
	grant := url.Values{"csrf": {"csrf"}, "operation": {uuid.NewString()}, "credits": {"50"}, "reason": {"<private>"}}
	for range 2 {
		do("/accounts/1/grants", grant, 303)
	}
	checkSQL(t, a.db, "SELECT count(*)=2 FROM audit_events WHERE action='grant'")
	execSQL(t, a.db, "UPDATE scale_sets SET last_poll_at=now(),wait_reason='capacity: no eligible arm64 slot',waiting_since=now()")
	lease := heldLease(t, a, set)
	path := "/leases/" + lease.String()
	checkSQL(t, a.db, "SELECT reconcile_by-runtime_by=interval '300 seconds' AND startup_path='warm' FROM leases")
	if page := do("/jobs", nil, 200); !strings.Contains(page, "capacity: no eligible arm64 slot") || !strings.Contains(page, path) {
		t.Fatal(page)
	}
	if page := do("/nodes", nil, 200); !strings.Contains(page, path) || strings.Contains(page, "paired") {
		t.Fatal(page)
	}
	if page := do(path, nil, 200); !strings.Contains(page, "Pending") {
		t.Fatal(page)
	}
	if page := do("/accounts/1/ledger", nil, 200); !strings.Contains(page, "Awaiting settlement") || strings.Contains(page, "<private>") {
		t.Fatal(page)
	}
	f.Set("account", "2")
	do("/repositories/22/settings", f, 409)
	do("/nodes/node/drain", url.Values{"csrf": {"csrf"}}, 303)
	checkSQL(t, a.db, "SELECT draining FROM devices WHERE id='node'")
	if ok, err := reserveRequest(t.Context(), a.db, set.ID, 902, candidate(1)); err != nil || ok {
		t.Fatal("assigned drained node", err)
	}
	do("/nodes/node/drain", url.Values{"csrf": {"csrf"}, "action": {"resume"}}, 303)
	do("/nodes/node/revoke", url.Values{"csrf": {"csrf"}}, 409)
	do("/nodes/node/revoke", url.Values{"csrf": {"csrf"}, "confirm": {"node"}}, 303)
	checkSQL(t, a.db, "SELECT count(*)=3 AND bool_and(after_value::text NOT LIKE '%paired%') FROM audit_events WHERE actor='github:45' AND action='devices.update'")
	execSQL(t, a.db, "DELETE FROM memberships WHERE account_id=1")
	do("/accounts/1/ledger", nil, 403)
	do(path, nil, 404)
}

func TestHybridReceiptsAndCutoff(t *testing.T) {
	a, _, set := funded(t)
	do := consoleClient(t, a)
	execSQL(t, a.db, `UPDATE devices SET account_id=1;
 INSERT INTO devices(id,session_epoch,token_hash,account_id) VALUES('other',1,'token2',1);
 INSERT INTO calibrations(device_id,version,arch,driver,template,vcpu,memory_mib,disk_gib,concurrency,median_ns,measured_at,valid_until)
 SELECT 'other',version,arch,driver,template,vcpu,memory_mib,disk_gib,concurrency,median_ns,measured_at,valid_until FROM calibrations;
 UPDATE devices SET calibration_id=2 WHERE id='other';
 INSERT INTO device_sessions(device_id,session_epoch,last_seq,last_seen_at,inventory_revision,inventory_seq,heartbeat,inventory)
 SELECT 'other',1,1,now(),1,1,heartbeat,inventory FROM device_sessions;
 UPDATE budgets SET limit_microcredits=500000000,cap_per_minute=2000000,runtime_seconds=800`)
	ctx := t.Context()
	var index int64
	run := func(name, outcome string, seconds int, replace bool) (string, int64) {
		t.Helper()
		index++
		c := candidate(0)
		if index%2 == 0 {
			c.Device = "other"
			c.Calibration = 2
		}
		if ok, err := reserveRequest(ctx, a.db, set.ID, index, c); !ok || err != nil {
			t.Fatal(err)
		}
		var lease uuid.UUID
		var runner string
		if err := a.db.QueryRow(ctx, "SELECT id,runner_name FROM leases WHERE request_id=$1", index).Scan(&lease, &runner); err != nil {
			t.Fatal(err)
		}
		execSQL(t, a.db, "UPDATE github_requests SET state='completed',runner_id=44,run_id=$2,runner_name=$3 WHERE request_id=$1", index, 3000+index, runner)
		if replace {
			execSQL(t, a.db, `INSERT INTO workload_traces(repository_id,workflow_name,head_sha,job_name,variant,inputs,component,fraction,reference_seconds,actor)
 SELECT repository_id,workflow_name,head_sha,job_name,variant,'changed',component,fraction,reference_seconds,actor FROM workload_traces LIMIT 1`)
		}
		finish := time.Now().Add(-time.Second)
		start := finish.Add(-time.Duration(seconds) * time.Second)
		j := job{ID: index, RunID: 3000 + index, Attempt: 1, Name: name, Workflow: "CI", HeadSHA: "revision", Labels: []string{set.label()}, Status: "completed", Conclusion: outcome, RunnerID: 44, RunnerName: runner, Started: &start, Finished: &finish}
		if err := recordJob(ctx, a.db, 22, j, true); err != nil {
			t.Fatal(err)
		}
		key := credits.Attempt{Repository: 22, Run: j.RunID, Number: 1, Job: index}
		got, err := credits.Settle(ctx, a.db, lease, key)
		if err != nil {
			t.Fatal(err)
		}
		replay, err := credits.Settle(ctx, a.db, lease, key)
		if err != nil || got != replay {
			t.Fatal("replay", err)
		}
		cleanupLease(t, a.db, lease)
		return "/leases/" + lease.String(), got.Charged
	}
	path, _ := run("Build (22)", "success", 600, false)
	if body := do(path, nil, 200); !strings.Contains(body, "Price calculation") || !strings.Contains(body, "Build (22)") {
		t.Fatal(body)
	}
	do(path+"/trace", url.Values{"csrf": {"csrf"}, "component": {"compile"}, "fraction": {"80"}, "seconds": {"600"}, "variant": {"22"}, "inputs": {"v1"}}, 303)
	for range 6 {
		run("Build (22)", "success", 600, false)
	}
	run("Build (20)", "success", 100, false)
	run("Build (22)", "cancelled", 60, false)
	path, amount := run("Build (22)", "success", 720, true)
	if amount != 10500000 {
		t.Fatal(amount)
	}
	if body := do(path, nil, 200); !strings.Contains(body, "10.5") || !strings.Contains(body, "0.750") || !strings.Contains(body, "6 across 2") {
		t.Fatal(body)
	}
	if _, next := run("Build (22)", "success", 720, false); next != 12000000 {
		t.Fatal("included incompatible prior inputs", next)
	}
	if _, err := a.db.Exec(ctx, "DELETE FROM usage_prices"); err == nil {
		t.Fatal("mutable receipt")
	}
	if _, err := a.db.Exec(ctx, "DELETE FROM audit_events"); err == nil {
		t.Fatal("mutable audit trail")
	}
}

func TestMetrics(t *testing.T) {
	a, _, _ := funded(t)
	execSQL(t, a.db, `UPDATE device_sessions SET inventory=jsonb_set(inventory,'{limits,warm}','1')||'{"growth":{"disk_bytes":777,"memory_bytes":888,"samples":1}}',
 inventory_seq=2,last_seq=2,heartbeat=heartbeat||'{"ready":0,"claimed":0}',last_seen_at=now()-interval '10 seconds';
 UPDATE device_sessions SET inventory_seq=3,last_seq=3,heartbeat=heartbeat||'{"ready":1}',last_seen_at=now()`)
	mux := http.NewServeMux()
	web.Metrics(a.db, "secret")(mux)
	for _, token := range []string{"", "secret"} {
		req := httptest.NewRequest("GET", "/metrics", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if token == "" {
			if rec.Code != 401 {
				t.Fatal(rec.Code)
			}
			continue
		}
		body := rec.Body.String()
		for _, key := range []string{"vm_memory_growth_bytes 888", "vm_disk_growth_bytes 777", "refill_seconds_count 1", "ledger_balance_microcredits 0", "queue_age_seconds", "orphan_runners", "settlement_lag_seconds", "interruption_ratio", "warm_hits_total", "on_demand_starts_total"} {
			if !strings.Contains(body, "forge_"+key) || strings.Contains(body, "node") || strings.Contains(body, "test/demo") {
				t.Fatalf("%s missing or unsafe output: %s", key, body)
			}
		}
	}
}

func TestConsoleInstallationAndFundingScope(t *testing.T) {
	a, _, set := funded(t)
	do := consoleClient(t, a)
	f := url.Values{"csrf": {"csrf"}, "account": {"2"}, "budget": {"50"}, "concurrency": {"2"}, "runtime": {"600"}, "cap": {"2000000"}, "reconciliation": {"300"}}
	do("/repositories/22/settings", f, 303)
	if err := a.enable(t.Context(), "user", set.Repo, "x64"); err != nil {
		t.Fatal(err)
	}
	checkSQL(t, a.db, "SELECT account_id=2 FROM repositories WHERE github_id=22")
	execSQL(t, a.db, "UPDATE repositories SET installation_id=11,full_name='other/renamed' WHERE github_id=22")
	if body := do("/jobs", nil, 200); strings.Contains(body, "other/renamed") {
		t.Fatal("disclosed inaccessible installation")
	}
	do("/repositories/22/settings", f, 404)
}

func TestLeasePlacementAndUnlinkedJob(t *testing.T) {
	a, _, set := networkFixture(t)
	ctx := t.Context()
	do := consoleClient(t, a)
	elected(t, a, func(n *allocator) {
		err := a.own(ctx, set.ID, func(ctx context.Context, epoch int64) error {
			execSQL(t, a.db, "UPDATE scale_sets SET observed_epoch=$1,assigned=1", n.allocator)
			return n.allocate(ctx)
		})
		if err != nil {
			t.Fatal(err)
		}
	})
	var id string
	if err := a.db.QueryRow(ctx, "SELECT id::text FROM leases").Scan(&id); err != nil {
		t.Fatal(err)
	}
	if body := do("/leases/"+id, nil, 200); !strings.Contains(body, "weighted score") || !strings.Contains(body, "warm") {
		t.Fatal("missing placement")
	}
	j := job{ID: 43, Name: "Test <unsafe>", Workflow: "CI", RunID: 42, Attempt: 1, Labels: []string{set.label()}, Status: "in_progress"}
	if err := recordJob(ctx, a.db, 22, j, true); err != nil {
		t.Fatal(err)
	}
	if body := do("/jobs", nil, 200); !strings.Contains(body, "Unlinked") || !strings.Contains(body, "/actions/runs/42/job/43") || strings.Contains(body, "<unsafe>") {
		t.Fatal("unlinked job or escaping")
	}
}

func TestDeadlineForUnconfirmedOutcome(t *testing.T) {
	p, _ := newPilot(t)
	// Capture an OTLP export locally. No GitHub or collector is required.
	received := make(chan []byte, 1)
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload, _ := io.ReadAll(r.Body)
		select {
		case received <- payload:
		default:
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	defer collector.Close()
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", collector.URL+"/v1/traces")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_COMPRESSION", "none")
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_HEADERS", "")
	t.Setenv("OTEL_TRACES_SAMPLER", "always_on")
	previous := otel.GetTracerProvider()
	defer otel.SetTracerProvider(previous)
	shutdown, err := telemetry.Start(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	id := heldLease(t, p.app, p.set)
	execSQL(t, p.db, `INSERT INTO pilot_runs(lease_id,device_id,offer,offered_at,vm,launch_intent_at,runner_id,delivery_at)
 VALUES($1,'node','{}',now(),'vm',now(),55,now())`, id)
	execSQL(t, p.db, `UPDATE leases SET reserved_at=reserved_at-interval '1 day',offer_by=offer_by-interval '1 day',
 startup_by=startup_by-interval '1 day',register_by=register_by-interval '1 day',runtime_by=runtime_by-interval '1 day',
 reconcile_by=reconcile_by-interval '1 day'`)
	for range 2 {
		if err := p.settle(ctx); err != nil {
			t.Fatal(err)
		}
	}
	checkSQL(t, p.db, "SELECT count(*)=1 FROM ledger_transactions WHERE lease_id=$1 AND amount=0 AND kind='unknown'", id)
	shutdown()
	select {
	case payload := <-received:
		for _, key := range []string{"forge.lease", id.String(), "command.id", "runner.id", "unknown"} {
			if !bytes.Contains(payload, []byte(key)) {
				t.Fatalf("missing %s", key)
			}
		}
	case <-time.After(time.Second):
		t.Fatal("trace not delivered")
	}
}

func TestConsolePreservesPilotScope(t *testing.T) {
	p, _ := newPilot(t)
	do := consoleClient(t, p.app)
	if body := do("/repositories", nil, 200); !strings.Contains(body, "Single-slot pilot") {
		t.Fatal("missing pilot restriction")
	}
	f := url.Values{"csrf": {"csrf"}, "account": {"1"}, "budget": {"50"}, "concurrency": {"2"}, "runtime": {"600"}, "cap": {"1000000"}, "reconciliation": {"300"}}
	do("/repositories/22/settings", f, 409)
	f.Set("concurrency", "1")
	do("/repositories/22/settings", f, 303)
	if _, err := p.app.StartPilot(t.Context()); err != nil {
		t.Fatal(err)
	}
}
