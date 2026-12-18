package github

import (
	"bytes"
	"context"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/mr-anvesh/forge/server/internal/credits"
	"github.com/mr-anvesh/forge/server/internal/pricing"
	"github.com/mr-anvesh/forge/server/internal/protocol"
)

//go:embed dashboard/*.html
var pagesFS embed.FS

func amount(v int64) string {
	return strings.TrimRight(strings.TrimRight(big.NewRat(v, pricing.Unit).FloatString(6), "0"), ".")
}

var dashboard = template.Must(template.New("console").Funcs(template.FuncMap{
	"credits":  amount,
	"released": func(held, amount int64) int64 { return held - amount },
	"split": func(s string) []string {
		if s == "" {
			return nil
		}
		return strings.Split(s, ",")
	},
	"ratio": func(x *big.Rat) string { return new(big.Rat).Quo(x, big.NewRat(pricing.Unit, 1)).FloatString(6) },
	"utc": func(t *time.Time) string {
		if t == nil {
			return "—"
		}
		return t.UTC().Format("02 Jan 2006 15:04:05")
	},
	"short":   func(s string) string { return s[:min(8, len(s))] },
	"percent": func(v float64) string { return fmt.Sprintf("%.1f%%", 100*v) },
}).ParseFS(pagesFS, "dashboard/*.html"))

type accountView struct {
	ID                                      int64
	Name                                    string
	Available, Held, Pending, Earned, Spent int64
}
type console struct {
	Attempts          []attemptView
	Page, Title, CSRF string
	Operation         uuid.UUID
	Accounts          []accountView
	Account           accountView
	Choices           []Repository
	Repos             []repoView
	Nodes             []nodeView
	Jobs              []jobView
	Runs              []runView
	Lease             leaseView
	Entries           []entryView
}

func (a *App) registerConsole(mux *http.ServeMux) {
	for pattern, page := range map[string]string{
		"GET /repositories": "Repositories", "POST /repositories/{id}/settings": "Repositories",
		"GET /nodes": "Machines", "POST /nodes/{id}/drain": "Machines", "POST /nodes/{id}/revoke": "Machines",
		"GET /jobs": "Jobs", "GET /leases/{id}": "Lease", "POST /leases/{id}/trace": "Lease",
		"GET /accounts/{id}/ledger": "Credits", "POST /accounts/{id}/grants": "Credits",
	} {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Referrer-Policy", "no-referrer")
			w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; form-action 'self'; base-uri 'none'")
			session, ok := a.session(r, false)
			if !ok || session.token == "" {
				if r.Method == "GET" {
					http.Redirect(w, r, "/github/login", 302)
				} else {
					http.Error(w, "Sign in first", 401)
				}
				return
			}
			if r.Method == "POST" {
				r.Body = http.MaxBytesReader(w, r.Body, 8192)
				if r.ParseForm() != nil || session.csrf == "" || r.PostForm.Get("csrf") != session.csrf {
					http.Error(w, "Invalid form", 403)
					return
				}
			}
			ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
			defer cancel()
			c := console{Page: page, Title: page, CSRF: session.csrf, Operation: uuid.New()}
			redirect, err := a.consoleRequest(ctx, r, session, &c)
			switch {
			case errors.Is(err, errAccess), errors.Is(err, credits.ErrForbidden):
				http.Error(w, "Administrator access required", 403)
			case errors.Is(err, pgx.ErrNoRows):
				http.NotFound(w, r)
			case errors.Is(err, credits.ErrConflict), errors.Is(err, errConflict):
				http.Error(w, "Check the submitted settings, outstanding holds and account limits.", 409)
			case err != nil:
				http.Error(w, "Dashboard unavailable. Check GitHub access and database connectivity.", 503)
			case redirect != "":
				http.Redirect(w, r, redirect, http.StatusSeeOther)
			default:
				var buf bytes.Buffer
				if err = dashboard.ExecuteTemplate(&buf, "base", &c); err != nil {
					http.Error(w, "Cannot render dashboard", 500)
					return
				}
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = w.Write(buf.Bytes())
			}
		})
	}
}

func readRows[T any](ctx context.Context, a *App, sql string, args ...any) ([]T, error) {
	rows, err := a.db.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[T])
}

// Match the user's current installation scope against the locally approved
// repository and funding account. Never accept a client-supplied repository name.
func (a *App) scope(ctx context.Context, token string) ([]Repository, []int64, error) {
	choices, err := a.api.choices(ctx, token)
	if err != nil {
		return nil, nil, err
	}
	allowed := make(map[int64]Repository)
	for _, repo := range choices {
		allowed[repo.ID] = repo
	}
	rows, err := a.db.Query(ctx, `SELECT r.github_id,r.full_name,r.installation_id FROM repositories r
 JOIN memberships m ON m.account_id=r.account_id JOIN users u ON u.id=m.user_id
 WHERE m.role='admin' AND u.github_id=$1 AND r.full_name IS NOT NULL`, a.cfg.OperatorID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	ids := []int64{}
	for rows.Next() {
		var repo Repository
		if err = rows.Scan(&repo.ID, &repo.Name, &repo.Installation); err != nil {
			return nil, nil, err
		}
		if current, ok := allowed[repo.ID]; ok && repo.Installation == current.Installation && strings.EqualFold(repo.Name, current.Name) {
			ids = append(ids, repo.ID)
		}
	}
	return choices, ids, rows.Err()
}

func (a *App) consoleRequest(ctx context.Context, r *http.Request, s login, c *console) (string, error) {
	var err error
	c.Accounts, err = readRows[accountView](ctx, a, `SELECT a.id,a.name,(b.balance-b.held)::bigint,b.held::bigint,b.pending::bigint,b.earned::bigint,b.spent::bigint
 FROM accounts a JOIN account_balances b ON b.id=a.id JOIN memberships m ON m.account_id=a.id JOIN users u ON u.id=m.user_id
 WHERE m.role='admin' AND u.github_id=$1 AND a.id>0 ORDER BY a.id`, a.cfg.OperatorID)
	if err != nil {
		return "", err
	}
	id := r.PathValue("id")
	number, _ := strconv.ParseInt(id, 10, 64)
	if c.Page == "Machines" {
		if r.Method == "POST" {
			return "/nodes", a.nodeAction(ctx, id, r)
		}
		c.Nodes, err = readRows[nodeView](ctx, a, nodesSQL, a.cfg.OperatorID)
		return "", err
	}
	if c.Page == "Credits" {
		for _, account := range c.Accounts {
			if account.ID == number {
				c.Account = account
			}
		}
		if c.Account.ID == 0 {
			return "", errAccess
		}
		if r.Method == "POST" {
			op, parseErr := uuid.Parse(r.PostForm.Get("operation"))
			reason := strings.TrimSpace(r.PostForm.Get("reason"))
			units, e := strconv.ParseInt(r.PostForm.Get("credits"), 10, 64)
			if parseErr != nil || op == uuid.Nil || e != nil || units <= 0 || units > 1000000 || len(reason) == 0 || len(reason) > 200 {
				return "", credits.ErrConflict
			}
			var actor int64
			if err = a.db.QueryRow(ctx, "SELECT id FROM users WHERE github_id=$1", a.cfg.OperatorID).Scan(&actor); err != nil {
				return "", err
			}
			return fmt.Sprintf("/accounts/%d/ledger", number), credits.Grant(ctx, a.db, op, actor, number, units*pricing.Unit, reason)
		}
		c.Entries, err = readRows[entryView](ctx, a, ledgerSQL, number)
		return "", err
	}
	choices, ids, err := a.scope(ctx, s.token)
	if err != nil {
		return "", err
	}
	switch c.Page {
	case "Repositories":
		c.Choices = choices
		if r.Method == "POST" {
			for _, repo := range choices {
				if repo.ID == number {
					if r.PostForm.Get("action") == "enable" {
						return "/repositories", a.enable(ctx, s.token, repo, r.PostForm.Get("arch"))
					}
					return "/repositories", a.settings(ctx, s.token, repo, r)
				}
			}
			return "", errAccess
		}
		c.Repos, err = readRows[repoView](ctx, a, reposSQL, ids, a.cfg.PilotSet)
	case "Jobs":
		c.Jobs, err = readRows[jobView](ctx, a, jobsSQL, ids)
		if err == nil {
			c.Runs, err = readRows[runView](ctx, a, runsSQL, ids)
		}
		if err == nil {
			c.Attempts, err = readRows[attemptView](ctx, a, attemptsSQL, ids)
		}
	case "Lease":
		key, e := uuid.Parse(id)
		if e != nil {
			return "", pgx.ErrNoRows
		}
		leases, e := readRows[leaseView](ctx, a, leaseSQL, ids, key)
		if e != nil {
			return "", e
		}
		if len(leases) != 1 {
			return "", pgx.ErrNoRows
		}
		c.Lease = leases[0]
		if r.Method == "POST" {
			if err := a.verifyAdmin(ctx, s.token, choices, c.Lease.RepoID); err != nil {
				return "", err
			}
			return "/leases/" + key.String(), a.trace(ctx, c.Lease, r)
		}
	}
	return "", err
}

func (a *App) actor(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, "SELECT set_config('forge.actor',$1,true)", fmt.Sprintf("github:%d", a.cfg.OperatorID))
	return err
}

func (a *App) nodeAction(ctx context.Context, id string, r *http.Request) error {
	if !protocol.ValidID(id) {
		return pgx.ErrNoRows
	}
	return pgx.BeginFunc(ctx, a.db, func(tx pgx.Tx) error {
		if err := a.actor(ctx, tx); err != nil {
			return err
		}
		revoke := strings.HasSuffix(r.URL.Path, "/revoke")
		if revoke && r.PostForm.Get("confirm") != id {
			return credits.ErrConflict
		}
		var result string
		return tx.QueryRow(ctx, `UPDATE devices d SET draining=$3,revoked_at=CASE WHEN $4 THEN now() END
 WHERE d.id=$1 AND d.token_hash IS NOT NULL AND d.revoked_at IS NULL AND (d.account_id IS NULL OR EXISTS(
 SELECT FROM memberships m JOIN users u ON u.id=m.user_id WHERE m.account_id=d.account_id AND m.role='admin' AND u.github_id=$2))
 RETURNING id`, id, a.cfg.OperatorID, revoke || r.PostForm.Get("action") != "resume", revoke).Scan(&result)
	})
}

func (a *App) verifyAdmin(ctx context.Context, token string, choices []Repository, id int64) error {
	for _, repo := range choices {
		if repo.ID != id {
			continue
		}
		var current Repository
		if err := a.api.get(ctx, token, "/repos/"+repo.Name, &current); err != nil {
			return err
		}
		if current.ID != repo.ID || !current.Permissions.Admin {
			return errAccess
		}
		if _, err := a.api.validate(ctx, repo); err != nil {
			return err
		}
		return nil
	}
	return errAccess
}

func (a *App) settings(ctx context.Context, token string, repo Repository, r *http.Request) error {
	if err := a.verifyAdmin(ctx, token, []Repository{repo}, repo.ID); err != nil {
		return err
	}
	value := func(k string) int64 {
		v, err := strconv.ParseInt(r.PostForm.Get(k), 10, 64)
		if err != nil {
			return -1
		}
		return v
	}
	account, limit, budget, seconds, capRate, reconcile := value("account"), value("concurrency"), value("budget"), value("runtime"), value("cap"), value("reconciliation")
	if account <= 0 || limit < 1 || limit > 32 || budget < 0 || budget > 1000000000 || seconds < 1 || seconds > 86400 || capRate < 1 || capRate > 1000000000 || reconcile < 60 || reconcile > 604800 {
		return credits.ErrConflict
	}
	return pgx.BeginFunc(ctx, a.db, func(tx pgx.Tx) error {
		if err := a.actor(ctx, tx); err != nil {
			return err
		}
		var old int64
		if err := tx.QueryRow(ctx, `SELECT account_id FROM repositories WHERE github_id=$1 AND installation_id=$2 AND full_name=$3 AND NOT access_paused`, repo.ID, repo.Installation, repo.Name).Scan(&old); err != nil {
			return err
		}
		// A pilot must still start after saving settings. Its single
		// self-funded slot is pinned to this account until the pilot ends.
		if a.cfg.PilotSet != 0 && (limit != 1 || old != account) {
			var pinned bool
			if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT FROM scale_sets WHERE id=$1 AND repository_id=$2)", a.cfg.PilotSet, repo.ID).Scan(&pinned); err != nil {
				return err
			}
			if pinned {
				return credits.ErrConflict
			}
		}
		if err := credits.LockAccounts(ctx, tx, old, account); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `SELECT FROM memberships m JOIN users u ON u.id=m.user_id WHERE m.role='admin' AND u.github_id=$1 AND m.account_id IN ($2,$3) FOR SHARE OF m`, a.cfg.OperatorID, old, account)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 || old != account && tag.RowsAffected() != 2 {
			return errAccess
		}
		tag, err = tx.Exec(ctx, `UPDATE repositories r SET account_id=$2,concurrency_limit=$3,reconciliation_seconds=$4
 FROM installations i WHERE r.github_id=$1 AND i.github_id=r.installation_id AND i.suspended_at IS NULL
 AND r.account_id=$5 AND NOT r.access_paused AND r.installation_id=$6
 AND ($2=$5 OR NOT EXISTS(SELECT FROM leases l LEFT JOIN open_holds h ON h.lease_id=l.id
 WHERE l.repository_id=r.github_id AND (l.removed_at IS NULL OR h.lease_id IS NOT NULL)))`, repo.ID, account, limit, reconcile, old, repo.Installation)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return credits.ErrConflict
		}
		tag, err = tx.Exec(ctx, `INSERT INTO budgets(repository_id,limit_microcredits,runtime_seconds,cap_per_minute) VALUES($1,$2,$3,$4)
 ON CONFLICT(repository_id) DO UPDATE SET limit_microcredits=$2,runtime_seconds=$3,cap_per_minute=$4
 WHERE $2>=(SELECT held+spent FROM repository_spending WHERE repository_id=$1)`, repo.ID, budget*pricing.Unit, seconds, capRate)
		if err == nil && tag.RowsAffected() != 1 {
			return credits.ErrConflict
		}
		return err
	})
}
