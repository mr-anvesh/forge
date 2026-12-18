package github

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/mr-anvesh/forge/server/internal/credits"
	"github.com/mr-anvesh/forge/server/internal/pricing"
	"github.com/mr-anvesh/forge/server/internal/protocol"
)

type pilotStatus struct {
	Set                                                     int64
	Device, Repo, Arch, Available, Held, Budget, ValidUntil string
	Lease, State, VM, Deadline                              string
	Operation                                               uuid.UUID
}

func (a *App) pilotStatus(ctx context.Context) (*pilotStatus, error) {
	if a.cfg.PilotSet == 0 {
		return nil, nil
	}
	p := &pilotStatus{Set: a.cfg.PilotSet, Device: a.cfg.PilotDevice, Operation: uuid.New()}
	err := a.db.QueryRow(ctx, `SELECT r.full_name,s.arch,(b.balance-b.held)::text,b.held::text,
 coalesce((u.limit_microcredits-sp.spent-sp.held)::text,'Unset'),
 coalesce(to_char(c.valid_until AT TIME ZONE 'UTC','YYYY-MM-DD HH24:MI'),'Uncalibrated'),
 coalesce(l.id::text,''),coalesce(g.state,''),coalesce(pr.vm,'Waiting'),
 coalesce(to_char(l.runtime_by AT TIME ZONE 'UTC','YYYY-MM-DD HH24:MI:SS'),'')
 FROM scale_sets s JOIN repositories r ON r.github_id=s.repository_id
 JOIN account_balances b ON b.id=r.account_id
 JOIN devices d ON d.id=$2 LEFT JOIN calibrations c ON c.id=d.calibration_id
 LEFT JOIN budgets u ON u.repository_id=r.github_id LEFT JOIN repository_spending sp ON sp.repository_id=r.github_id
 LEFT JOIN leases l ON l.set_id=s.id AND l.device_id=d.id AND l.removed_at IS NULL
 LEFT JOIN github_requests g ON g.set_id=l.set_id AND g.request_id=l.request_id
 LEFT JOIN pilot_runs pr ON pr.lease_id=l.id
 WHERE s.id=$1 AND EXISTS (SELECT 1 FROM memberships m JOIN users u ON u.id=m.user_id
 WHERE m.role='admin' AND m.account_id=r.account_id AND u.github_id=$3)`, p.Set, p.Device, a.cfg.OperatorID).
		Scan(&p.Repo, &p.Arch, &p.Available, &p.Held, &p.Budget, &p.ValidUntil, &p.Lease, &p.State, &p.VM, &p.Deadline)
	return p, err
}

type benchmark struct {
	Suite         string
	UnixTime      int64           `json:"unix_time"`
	Medians       pricing.Medians `json:"median_ns"`
	Configuration struct {
		Arch, Driver, Template string
		VCPU, Concurrency      int
		Memory                 int `json:"memory_mib"`
		Disk                   int `json:"disk_gib"`
	}
}

// The network shares the first approved reference across nodes. The single
// pilot uses its own measurement. Neither mode reprices existing holds.
func (a *App) calibrate(ctx context.Context, set int64, device, report string, budget int64, limit int) error {
	var b benchmark
	if json.Unmarshal([]byte(report), &b) != nil {
		return credits.ErrConflict
	}
	c := b.Configuration
	terms := pricing.Terms{Suite: b.Suite, Reference: b.Medians, Device: b.Medians}
	if _, err := terms.Rate(); err != nil || !protocol.ValidID(c.Driver) || !protocol.ValidID(c.Template) ||
		c.VCPU != 2 || c.Concurrency < 1 || c.Concurrency > 8 || (len(a.cfg.NetworkSets) == 0 && c.Concurrency != 1) || c.Memory != 4096 || c.Disk != 40 || b.UnixTime <= 0 || b.UnixTime > time.Now().Unix() {
		return credits.ErrConflict
	}
	return pgx.BeginFunc(ctx, a.db, func(tx pgx.Tx) error {
		if err := a.actor(ctx, tx); err != nil {
			return err
		}
		var account, repo int64
		err := tx.QueryRow(ctx, `SELECT r.account_id,r.github_id FROM scale_sets s
 JOIN repositories r ON r.github_id=s.repository_id JOIN installations i ON i.github_id=r.installation_id
 JOIN memberships m ON m.account_id=r.account_id JOIN users u ON u.id=m.user_id
 WHERE s.id=$1 AND s.arch=$2 AND s.retired_at IS NULL AND NOT r.access_paused AND i.suspended_at IS NULL
 AND u.github_id=$3 AND m.role='admin' AND ($4 OR r.concurrency_limit=1) FOR UPDATE OF s,r FOR SHARE OF m`, set, c.Arch, a.cfg.OperatorID, len(a.cfg.NetworkSets) > 0).Scan(&account, &repo)
		if err != nil {
			return err
		}
		version := "pilot-" + uuid.NewString()
		if len(a.cfg.NetworkSets) > 0 {
			version = "network-reference-v1"
			if _, err = tx.Exec(ctx, "UPDATE repositories SET concurrency_limit=$2 WHERE github_id=$1", repo, limit); err != nil {
				return err
			}
		}
		if _, err = tx.Exec(ctx, `INSERT INTO pricing_versions VALUES($1,$2,$3,$4) ON CONFLICT(id) DO NOTHING`, version, pricing.Version, b.Suite, b.Medians); err != nil {
			return err
		}
		var calibration int64
		err = tx.QueryRow(ctx, `INSERT INTO calibrations(device_id,version,arch,driver,template,vcpu,memory_mib,disk_gib,concurrency,median_ns,measured_at,valid_until)
 SELECT d.id,$2,$3,$4,$5,2,4096,40,$9,$6,$7::timestamptz,$7::timestamptz+interval '30 days'
 FROM devices d WHERE d.id=$1 AND d.token_hash IS NOT NULL AND d.revoked_at IS NULL
 AND (d.account_id IS NULL OR d.account_id=$8) AND $7::timestamptz BETWEEN now()-interval '30 days' AND now()
 AND NOT EXISTS (SELECT 1 FROM leases WHERE device_id=d.id AND removed_at IS NULL)
 FOR UPDATE OF d RETURNING id`, device, version, c.Arch, c.Driver, c.Template, b.Medians, time.Unix(b.UnixTime, 0), account, c.Concurrency).Scan(&calibration)
		if err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `UPDATE devices SET calibration_id=$2,account_id=$3 WHERE id=$1`, device, calibration, account); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO budgets VALUES($1,$2,600,1000000) ON CONFLICT(repository_id) DO UPDATE SET
 limit_microcredits=$2,runtime_seconds=coalesce(budgets.runtime_seconds,600),cap_per_minute=coalesce(budgets.cap_per_minute,1000000)
 WHERE $2 >= (SELECT held+spent FROM repository_spending WHERE repository_id=$1)`, repo, budget)
		if err == nil && tag.RowsAffected() != 1 {
			return credits.ErrConflict
		}
		return err
	})
}

func (a *App) changePilot(ctx context.Context, w http.ResponseWriter, r *http.Request) {
	f := r.PostForm
	n, err := strconv.ParseInt(f.Get("credits"), 10, 64)
	set, parseErr := strconv.ParseInt(f.Get("set"), 10, 64)
	device := f.Get("device")
	network := slices.Contains(a.cfg.NetworkSets, set)
	pilot := set > 0 && set == a.cfg.PilotSet && device == a.cfg.PilotDevice
	if parseErr != nil || (!network && !pilot) ||
		err != nil || n < 1 || n > 1_000_000 {
		http.Error(w, "Check execution scope and whole-credit amount", 400)
		return
	}
	switch f.Get("action") {
	case "grant":
		op, parseErr := uuid.Parse(f.Get("operation"))
		reason := strings.TrimSpace(f.Get("reason"))
		if parseErr != nil || op == uuid.Nil || len(reason) == 0 || len(reason) > 200 {
			http.Error(w, "Invalid grant", 400)
			return
		}
		var user, account int64
		err = a.db.QueryRow(ctx, `SELECT u.id,r.account_id FROM users u,scale_sets s JOIN repositories r ON r.github_id=s.repository_id
 WHERE u.github_id=$1 AND s.id=$2 AND s.retired_at IS NULL`, a.cfg.OperatorID, set).Scan(&user, &account)
		if err == nil {
			err = credits.Grant(ctx, a.db, op, user, account, n*pricing.Unit, reason)
		}
	case "calibrate":
		limit := 1
		if network {
			limit, err = strconv.Atoi(f.Get("limit"))
			if err != nil || limit < 1 || limit > 32 || !protocol.ValidID(device) {
				http.Error(w, "Check device and repository concurrency", 400)
				return
			}
		}
		err = a.calibrate(ctx, set, device, f.Get("report"), n*pricing.Unit, limit)
	default:
		http.Error(w, "Unknown action", 400)
		return
	}
	switch {
	case err == nil:
		http.Redirect(w, r, "/github/", http.StatusSeeOther)
	case errors.Is(err, credits.ErrForbidden):
		http.Error(w, "Account administrator required", 403)
	case errors.Is(err, pgx.ErrNoRows), errors.Is(err, credits.ErrConflict):
		http.Error(w, "Check the benchmark, device, budget and current leases. A grant ID cannot be reused with different terms.", 409)
	default:
		http.Error(w, "Update unavailable", 503)
	}
}
