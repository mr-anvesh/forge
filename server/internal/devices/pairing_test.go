package devices

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mr-anvesh/forge/server/internal/protocol"
	"github.com/mr-anvesh/forge/server/migrations"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

const exampleInventory = `{"v":1,"type":"inventory","device_id":"node-04","session_epoch":12,
 "template":"ubuntu-24.04-arm64-r1","driver":"qemu","power":"ac","accepting":true,
 "limits":{"cpu":6,"memory_mib":12288,"disk_gib":140,"max_jobs":2,"warm":1,"ac_only":true},
 "slots":[{"slot":0,"vm":"forge-pool-abc","stage":"ready","claim":null}]}`

func checkWireSchema(t *testing.T, raw []byte) {
	t.Helper()
	c := jsonschema.NewCompiler()
	c.AssertFormat()
	schema, err := c.Compile("../../../protocol/v1/messages.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	msg, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if err := schema.Validate(msg); err != nil {
		t.Fatal(err)
	}
}

func TestInventoryValidation(t *testing.T) {
	checkWireSchema(t, []byte(exampleInventory))
	if err := validateInventory([]byte(exampleInventory), "node-04", 12); err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]string{
		{`"slot":0`, `"slot":-1`}, {`"ac"`, `"unknown"`}, {`"ready"`, `"other"`},
		{`"cpu":6`, `"cpu":0`}, {`"driver":`, `"unrecognized":`},
		{`"warm":1,`, ""}, {`"ac_only":true`, `"ac_only":null`},
		{`"session_epoch":12`, `"session_epoch":13`}, {`"node-04"`, `"other"`},
		{`"claim":null`, `"claim":{}`},
		{`"claim":null`, `"claim":null},{"slot":0,"vm":"other","stage":"ready","claim":null`},
	} {
		if validateInventory([]byte(strings.Replace(exampleInventory, pair[0], pair[1], 1)), "node-04", 12) == nil {
			t.Error("accepted", pair)
		}
	}
}

func registryDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("FORGE_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set FORGE_TEST_DATABASE_URL")
	}
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("pool_test_%d", time.Now().UnixNano())
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	ctx := t.Context()
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	if _, err = db.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, err := db.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		if err != nil {
			t.Error(err)
		}
	})
	if err = migrations.Apply(ctx, db); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestPairingPoll(t *testing.T) {
	db := registryDB(t)
	r := Registry{DB: db, OperatorToken: "test-operator"}
	token := "Bearer " + strings.Repeat("z", 64)
	poll := func(want int) string {
		t.Helper()
		req := httptest.NewRequest("GET", "/v1/devices/me", nil)
		req.Header.Set("Authorization", token)
		w := httptest.NewRecorder()
		r.me(w, req)
		if w.Code != want {
			t.Fatalf("poll returned %d, want %d", w.Code, want)
		}
		return w.Body.String()
	}
	poll(401)
	req := httptest.NewRequest("POST", "/v1/devices/enroll", strings.NewReader(`{"name":"test-host"}`))
	req.Header.Set("Authorization", token)
	w := httptest.NewRecorder()
	r.enroll(w, req)
	var pair struct {
		Code string `json:"user_code"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &pair) != nil || pair.Code == "" {
		t.Fatal("pairing request failed")
	}
	poll(202)
	if _, err := db.Exec(t.Context(), "UPDATE device_pairings SET expires_at=now()-interval '1 minute'"); err != nil {
		t.Fatal(err)
	}
	poll(401)
	if _, err := db.Exec(t.Context(), "UPDATE device_pairings SET expires_at=now()+interval '1 minute'"); err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest("POST", "/devices", strings.NewReader("action=approve&operator=test-operator&id="+pair.Code))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w = httptest.NewRecorder()
	r.manage(w, req)
	if w.Code != 200 {
		t.Fatal("approval failed")
	}
	if !strings.Contains(poll(200), `"credits":null`) {
		t.Fatal("unlinked device had a balance")
	}
	if _, err := db.Exec(t.Context(), `INSERT INTO accounts(name) VALUES('Linked');
   UPDATE devices SET account_id=1;
   INSERT INTO users(github_id) VALUES(123);
   INSERT INTO memberships VALUES(1,1,'admin');
   INSERT INTO ledger_transactions(id,kind,debit,credit,amount,actor,reason)
    VALUES(gen_random_uuid(),'grant',0,1,9007199254741001,1,'test')`); err != nil {
		t.Fatal(err)
	}
	var response struct{ Credits map[string]string }
	if err := json.Unmarshal([]byte(poll(200)), &response); err != nil || response.Credits["available_microcredits"] != "9007199254741001" || response.Credits["held_microcredits"] != "0" {
		t.Fatal(response, err)
	}
	if _, err := db.Exec(t.Context(), "UPDATE devices SET revoked_at=now()"); err != nil {
		t.Fatal(err)
	}
	poll(401)
}

func TestAssignmentSnapshot(t *testing.T) {
	db := registryDB(t)
	ctx := t.Context()
	r := Registry{DB: db}
	_, err := db.Exec(ctx, `INSERT INTO devices(id,session_epoch) VALUES('node-04',12);
 INSERT INTO device_sessions(device_id,session_epoch) VALUES('node-04',12)`)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile("../../../protocol/v1/fixtures/cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixtures struct {
		Cases []struct {
			Name    string
			Message json.RawMessage
		}
	}
	if err = json.Unmarshal(b, &fixtures); err != nil {
		t.Fatal(err)
	}
	for _, f := range fixtures.Cases {
		if f.Name == "offer" {
			_, err = db.Exec(ctx, `INSERT INTO device_assignments(device_id,slot,offer) VALUES('node-04',1,$1)`, f.Message)
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	snapshot := func(n int) {
		t.Helper()
		res, err := r.sync(ctx, "node-04", 12, []byte(exampleInventory), nil)
		if err != nil {
			t.Fatal(err)
		}
		var out struct{ Offers []protocol.Offer }
		checkWireSchema(t, res.(json.RawMessage))
		if err = json.Unmarshal(res.(json.RawMessage), &out); err != nil || len(out.Offers) != n {
			t.Fatal(err, out)
		}
		if n > 0 && (out.Offers[0].SessionEpoch != 12 || out.Offers[0].LeaseID != "lease-241") {
			t.Fatal(out)
		}
	}
	snapshot(1)
	if _, err = db.Exec(ctx, "DELETE FROM device_assignments"); err != nil {
		t.Fatal(err)
	}
	snapshot(0)
	if _, err = db.Exec(ctx, "UPDATE devices SET revoked_at=now()"); err != nil {
		t.Fatal(err)
	}
	if _, err = r.sync(ctx, "node-04", 12, []byte(exampleInventory), nil); err == nil {
		t.Fatal("accepted revoked session")
	}
}

func TestRunningInventoryRequiresClaim(t *testing.T) {
	inv := strings.Replace(exampleInventory, `"ready"`, `"running"`, 1)
	if validateInventory([]byte(inv), "node-04", 12) == nil {
		t.Fatal("accepted unclaimed runner")
	}
	inv = strings.Replace(inv, `"claim":null`, `"claim":{"command_id":"cmd","lease_id":"lease","generation":1,"deadline":1000}`, 1)
	inv = strings.Replace(inv, `"accepting":true`, `"accepting":true,"runner":true`, 1)
	checkWireSchema(t, []byte(inv))
	if err := validateInventory([]byte(inv), "node-04", 12); err != nil {
		t.Fatal(err)
	}
}

func TestDrainAndDiagnostic(t *testing.T) {
	db := registryDB(t)
	ctx := t.Context()
	_, err := db.Exec(ctx, `INSERT INTO devices(id,session_epoch,draining) VALUES('node-04',12,true);
 INSERT INTO device_sessions(device_id,session_epoch) VALUES('node-04',12)`)
	if err != nil {
		t.Fatal(err)
	}
	reg := Registry{DB: db}
	inventory := strings.Replace(exampleInventory, `"slots":`, `"growth":{"memory_bytes":3,"disk_bytes":4,"samples":1},"diagnostic":"cleanup","slots":`, 1)
	checkWireSchema(t, []byte(inventory))
	result, err := reg.sync(ctx, "node-04", 12, []byte(inventory), nil)
	if err != nil {
		t.Fatal(err)
	}
	raw := result.(json.RawMessage)
	checkWireSchema(t, raw)
	if !strings.Contains(string(raw), `"drain":true`) {
		t.Fatal(string(raw))
	}
	var ok bool
	if err := db.QueryRow(ctx, `SELECT code='cleanup' AND NOT (inventory?'diagnostic') AND inventory#>>'{growth,disk_bytes}'='4'
 FROM device_sessions JOIN runner_diagnostics USING(device_id)`).Scan(&ok); err != nil || !ok {
		t.Fatal("diagnostic retention", err)
	}
	for _, invalid := range []string{strings.Replace(inventory, "cleanup", "private stderr", 1), strings.Replace(inventory, `"samples":1`, `"samples":2`, 1)} {
		if err := validateInventory([]byte(invalid), "node-04", 12); err == nil {
			t.Fatal("invalid telemetry")
		}
	}
}
