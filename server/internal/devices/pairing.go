package devices

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mr-anvesh/forge/server/internal/protocol"
)

type Registry struct {
	InventoryChanged func()
	DB               *pgxpool.Pool
	OperatorToken    string
	Network          func(context.Context, string, int32) ([]protocol.Offer, *protocol.Launch, error)
	Dispatch         func(context.Context, string, int32) (*protocol.Offer, *protocol.Launch, error)
}

func (r *Registry) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/devices/enroll", r.enroll)
	mux.HandleFunc("GET /v1/devices/me", r.me)
	mux.HandleFunc("GET /devices", r.manage)
	mux.HandleFunc("POST /devices", r.manage)
}

func bearer(req *http.Request) string {
	token, ok := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer ")
	if !ok || len(token) < 32 || len(token) > 128 {
		return ""
	}
	return token
}

func (r *Registry) enroll(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	token := bearer(req)
	var input struct {
		Name string `json:"name"`
	}
	if token == "" || json.NewDecoder(http.MaxBytesReader(w, req.Body, 1024)).Decode(&input) != nil || !protocol.ValidID(input.Name) {
		http.Error(w, "invalid enrollment request", 400)
		return
	}
	id := "node-" + rand.Text()
	code := rand.Text()[:10]
	hash := sha256.Sum256([]byte(token))
	ctx := req.Context()
	err := pgx.BeginFunc(ctx, r.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "DELETE FROM device_pairings WHERE expires_at<=now()"); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO device_pairings(device_id,user_code,display_name,token_hash,expires_at)
  SELECT $1,$2,$3,$4,now()+interval '5 minutes'
  WHERE (SELECT count(*) FROM device_pairings)<128
    AND NOT EXISTS (SELECT 1 FROM devices WHERE token_hash=$4)
  ON CONFLICT DO NOTHING`, id, code, input.Name, hash[:])
		if err == nil && tag.RowsAffected() == 0 {
			return errPair
		}
		return err
	})
	if errors.Is(err, errPair) {
		http.Error(w, "enrollment unavailable", 429)
		return
	}
	if err != nil {
		http.Error(w, "database unavailable", 503)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"device_id": id, "user_code": code})
}

var errPair = errors.New("invalid or expired pairing")

func (r *Registry) identify(ctx context.Context, token string) (string, error) {
	if token == "" {
		return "", errPair
	}
	hash := sha256.Sum256([]byte(token))
	var id string
	err := r.DB.QueryRow(ctx, "SELECT id FROM devices WHERE token_hash=$1 AND revoked_at IS NULL", hash[:]).Scan(&id)
	return id, err
}

func (r *Registry) me(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	token := bearer(req)
	if token == "" {
		http.Error(w, "invalid or revoked", 401)
		return
	}
	// Approval moves a token between tables atomically. Use one snapshot so
	// a poll racing that move can see either state but never a gap.
	hash := sha256.Sum256([]byte(token))
	var id string
	var pending bool
	var balance json.RawMessage
	err := r.DB.QueryRow(req.Context(), `
 SELECT d.id, false, CASE WHEN a.id IS NULL THEN 'null'::jsonb ELSE jsonb_build_object(
   'available_microcredits',(a.balance-a.held)::text,'held_microcredits',a.held::text,
   'pending_microcredits',a.pending::text,'earned_microcredits',a.earned::text,
   'spent_microcredits',a.spent::text) END
 FROM devices d LEFT JOIN account_balances a ON a.id=d.account_id
 WHERE d.token_hash=$1 AND d.revoked_at IS NULL
 UNION ALL
 SELECT device_id, true, NULL FROM device_pairings WHERE token_hash=$1 AND expires_at>now()`, hash[:]).Scan(&id, &pending, &balance)
	if errors.Is(err, pgx.ErrNoRows) {
		http.Error(w, "invalid or revoked", 401)
		return
	}
	if err != nil {
		http.Error(w, "database unavailable", 503)
		return
	}
	if pending {
		w.WriteHeader(202)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"device_id": id, "credits": balance})
}

var management = template.Must(template.New("pair").Parse(`<!doctype html>
<html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Forge · Devices</title><style>body{font:16px/1.55 system-ui;color:#183338;max-width:35rem;margin:6vh auto;padding:1rem}label,input{display:block}input,button{padding:.6rem;font:inherit;margin-bottom:1rem}input{box-sizing:border-box;width:100%}button{background:#134e4a;color:white;border:0;border-radius:.35rem}</style>
<h1>Forge devices</h1>{{if .}}<p>{{.}}</p>{{end}}
<p>Approve only a code shown by your own Forge CLI. Codes expire in five minutes.</p>
<form method="post"><label>Pairing code or device ID<input name="id" required autocomplete="off"></label>
<label>Operator token<input type="password" name="operator" required autocomplete="off"></label>
<button name="action" value="approve">Approve code</button> <button name="action" value="revoke">Revoke device ID</button></form></html>`))

func (r *Registry) manage(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; form-action 'self'")
	if req.Method == http.MethodGet {
		_ = management.Execute(w, "")
		return
	}
	req.Body = http.MaxBytesReader(w, req.Body, 2048)
	if req.ParseForm() != nil || r.OperatorToken == "" || subtle.ConstantTimeCompare([]byte(req.PostForm.Get("operator")), []byte(r.OperatorToken)) != 1 {
		http.Error(w, "operator access required", 403)
		return
	}
	input := strings.TrimSpace(req.PostForm.Get("id"))
	var id string
	var err error
	var message string
	switch req.PostForm.Get("action") {
	case "approve":
		err = r.DB.QueryRow(req.Context(), `WITH actor AS (SELECT set_config('forge.actor','pairing-operator',true)), approved AS (
   DELETE FROM device_pairings WHERE user_code=$1 AND expires_at>now()
   RETURNING device_id,display_name,token_hash)
   INSERT INTO devices(id,display_name,token_hash)
   SELECT device_id,display_name,token_hash FROM approved,actor RETURNING id`, input).Scan(&id)
		message = "Approved "
	case "revoke":
		err = r.DB.QueryRow(req.Context(), `UPDATE devices SET revoked_at=now() FROM (SELECT set_config('forge.actor','pairing-operator',true)) actor WHERE id=$1
     AND token_hash IS NOT NULL AND revoked_at IS NULL RETURNING id`, input).Scan(&id)
		message = "Revoked "
	default:
		http.Error(w, "unknown action", 400)
		return
	}
	if errors.Is(err, pgx.ErrNoRows) {
		http.Error(w, "unknown device or expired code", 404)
		return
	}
	if err != nil {
		http.Error(w, "database unavailable", 503)
		return
	}
	_ = management.Execute(w, message+id)
}

type inventory struct {
	Diagnostic string `json:"diagnostic,omitempty"`
	protocol.Welcome
	Growth *struct {
		Memory  *uint64 `json:"memory_bytes"`
		Disk    *uint64 `json:"disk_bytes"`
		Samples int     `json:"samples"`
	} `json:"growth,omitempty"`
	Runner    bool   `json:"runner,omitempty"`
	Template  string `json:"template"`
	Driver    string `json:"driver"`
	Power     string `json:"power"`
	Accepting *bool  `json:"accepting"`
	Limits    struct {
		CPU    uint32  `json:"cpu"`
		Memory uint32  `json:"memory_mib"`
		Disk   uint32  `json:"disk_gib"`
		Max    uint32  `json:"max_jobs"`
		Warm   *uint32 `json:"warm"`
		ACOnly *bool   `json:"ac_only"`
	} `json:"limits"`
	Slots []struct {
		Slot  *int   `json:"slot"`
		Name  string `json:"vm"`
		Stage string `json:"stage"`
		Claim *struct {
			Lease      string `json:"lease_id"`
			Command    string `json:"command_id"`
			Generation int32  `json:"generation"`
			Deadline   int64  `json:"deadline"`
		} `json:"claim"`
	} `json:"slots"`
}

func validateInventory(buf []byte, id string, epoch int32) error {
	var inv inventory
	dec := json.NewDecoder(bytes.NewReader(buf))
	dec.DisallowUnknownFields()
	if dec.Decode(&inv) != nil || dec.Decode(new(any)) != io.EOF || inv.V != 1 || inv.Type != "inventory" ||
		inv.DeviceID != id || inv.SessionEpoch != epoch || !protocol.ValidID(inv.Template) || !protocol.ValidID(inv.Driver) ||
		inv.Accepting == nil || inv.Slots == nil || len(inv.Slots) > 32 || inv.Limits.Max == 0 || inv.Limits.CPU == 0 ||
		inv.Limits.Memory == 0 || inv.Limits.Disk == 0 || inv.Limits.Warm == nil || inv.Limits.ACOnly == nil {
		return protocol.ErrInvalid
	}
	if g := inv.Growth; g != nil && (g.Memory == nil || g.Disk == nil || *g.Memory > 1<<52 || *g.Disk > 1<<52 || g.Samples < 1 || g.Samples > len(inv.Slots)) {
		return protocol.ErrInvalid
	}
	switch inv.Diagnostic {
	case "", "inventory", "clone", "boot", "health_check", "cleanup", "runner_probe", "runner_launch":
	default:
		return protocol.ErrInvalid
	}
	switch inv.Power {
	case "ac", "battery", "unknown":
	default:
		return protocol.ErrInvalid
	}
	if *inv.Accepting && *inv.Limits.ACOnly && inv.Power != "ac" {
		return protocol.ErrInvalid
	}
	slots := make(map[int]bool)
	names := make(map[string]bool)
	leases := make(map[string]bool)
	commands := make(map[string]bool)
	for _, vm := range inv.Slots {
		if vm.Slot == nil || *vm.Slot < 0 || *vm.Slot >= 32 || slots[*vm.Slot] || names[vm.Name] || !protocol.ValidID(vm.Name) {
			return protocol.ErrInvalid
		}
		slots[*vm.Slot], names[vm.Name] = true, true
		switch vm.Stage {
		case "launching", "running":
			if vm.Claim == nil {
				return protocol.ErrInvalid
			}
		case "pending", "starting", "checking", "ready", "retiring", "quarantined":
		default:
			return protocol.ErrInvalid
		}
		if c := vm.Claim; c != nil {
			if !protocol.ValidID(c.Lease) || !protocol.ValidID(c.Command) || c.Generation <= 0 || c.Deadline <= 0 || leases[c.Lease] || commands[c.Command] {
				return protocol.ErrInvalid
			}
			leases[c.Lease], commands[c.Command] = true, true
		}
	}
	return nil
}

func (r *Registry) sync(ctx context.Context, id string, epoch int32, buf []byte, roundTrip *int64) (any, error) {
	if err := validateInventory(buf, id, epoch); err != nil {
		return nil, err
	}
	// The ready exchange can include remote ownership checks and JIT.
	timeout := 5 * time.Second
	if r.Dispatch != nil || r.Network != nil {
		timeout = 25 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var raw []byte
	var draining bool
	err := r.DB.QueryRow(ctx, `
 WITH changed AS (
 UPDATE device_sessions s SET inventory=$3::jsonb-'diagnostic',round_trip_ms=$4,inventory_revision=s.inventory_revision+1,
    inventory_seq=s.last_seq::bigint+1 FROM devices d
 WHERE d.id=$1 AND d.session_epoch=$2 AND d.revoked_at IS NULL AND s.device_id=d.id AND s.session_epoch=$2
 RETURNING d.draining), diagnostic AS (
 INSERT INTO runner_diagnostics(device_id,code) SELECT $1,$3::jsonb->>'diagnostic' FROM changed
 WHERE coalesce($3::jsonb->>'diagnostic','')<>''
 ON CONFLICT(device_id) DO UPDATE SET code=excluded.code,recorded_at=now())
 SELECT (SELECT coalesce(jsonb_agg(offer ORDER BY slot),'[]') FROM device_assignments WHERE device_id=$1),draining FROM changed`, id, epoch, buf, roundTrip).Scan(&raw, &draining)
	if err != nil {
		return nil, err
	}
	var assignments []json.RawMessage
	if err := json.Unmarshal(raw, &assignments); err != nil {
		return nil, err
	}
	offers := make([]protocol.Offer, 0, len(assignments))
	for _, item := range assignments {
		msg, err := protocol.Decode(item)
		offer, ok := msg.(*protocol.Offer)
		if err != nil || !ok || offer.DeviceID != id {
			return nil, protocol.ErrInvalid
		}
		offer.SessionEpoch = epoch
		offers = append(offers, *offer)
	}
	snapshot := map[string]any{"type": "assignments", "v": 1, "device_id": id, "session_epoch": epoch}
	if r.Network != nil {
		if len(offers) != 0 {
			return nil, protocol.ErrInvalid
		}
		var launch *protocol.Launch
		offers, launch, err = r.Network(ctx, id, epoch)
		if err != nil {
			return nil, err
		}
		if launch != nil {
			snapshot["launch"] = launch
		}
	} else if r.Dispatch != nil && len(offers) == 0 {
		offer, launch, err := r.Dispatch(ctx, id, epoch)
		if err != nil {
			return nil, err
		}
		if offer != nil {
			offers = append(offers, *offer)
		}
		if launch != nil {
			if offer == nil || launch.CommandID != offer.CommandID || !protocol.ValidID(launch.VM) || launch.Config == "" {
				return nil, protocol.ErrInvalid
			}
			snapshot["launch"] = launch
		}
	}
	if draining {
		snapshot["drain"] = true
	}
	snapshot["offers"] = offers
	reply, err := json.Marshal(snapshot)
	if err != nil || len(reply)+1 > protocol.MaxBytes {
		return nil, protocol.ErrInvalid
	}
	return json.RawMessage(reply), nil
}

// ExpireDiagnostics bounds retention even if an agent never reconnects.
func (r *Registry) ExpireDiagnostics(ctx context.Context) error {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		_, err := r.DB.Exec(ctx, "DELETE FROM runner_diagnostics WHERE recorded_at<=now()-interval '15 minutes'")
		if err != nil && ctx.Err() == nil {
			slog.Warn("diagnostic retention cleanup deferred")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}
