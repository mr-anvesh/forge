package github

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// One operator, short-lived in-memory GitHub user sessions. Only opaque
// random IDs enter cookies. A server restart requires signing in again.
type browser struct {
	mu       sync.Mutex
	sessions map[string]login
}
type login struct {
	token, csrf, verifier string
	until                 time.Time
}

func (a *App) cookie(w http.ResponseWriter, key string, seconds int) {
	http.SetCookie(w, &http.Cookie{Name: "forge_github", Value: key, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: seconds, Secure: strings.HasPrefix(a.cfg.BaseURL, "https://")})
}
func (a *App) save(w http.ResponseWriter, s login, seconds int) bool {
	a.auth.mu.Lock()
	defer a.auth.mu.Unlock()
	if a.auth.sessions == nil {
		a.auth.sessions = make(map[string]login)
	}
	now := time.Now()
	for k, v := range a.auth.sessions {
		if now.After(v.until) {
			delete(a.auth.sessions, k)
		}
	}
	if len(a.auth.sessions) >= 256 {
		http.Error(w, "Too many sessions. Try again later.", 429)
		return false
	}
	key := rand.Text()
	s.until = now.Add(time.Duration(seconds) * time.Second)
	a.auth.sessions[key] = s
	a.cookie(w, key, seconds)
	return true
}
func (a *App) session(r *http.Request, consume bool) (login, bool) {
	c, err := r.Cookie("forge_github")
	if err != nil {
		return login{}, false
	}
	a.auth.mu.Lock()
	defer a.auth.mu.Unlock()
	s, ok := a.auth.sessions[c.Value]
	if consume {
		delete(a.auth.sessions, c.Value)
	}
	return s, ok && time.Now().Before(s.until)
}

func (a *App) registerLogin(w http.ResponseWriter, r *http.Request) {
	// PKCE requires at least 43 unreserved characters.
	s := login{csrf: rand.Text(), verifier: rand.Text() + rand.Text()}
	if !a.save(w, s, 300) {
		return
	}
	digest := sha256.Sum256([]byte(s.verifier))
	q := url.Values{"client_id": {a.cfg.ClientID}, "redirect_uri": {a.cfg.BaseURL + "/github/callback"}, "state": {s.csrf},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(digest[:])}, "code_challenge_method": {"S256"}}
	http.Redirect(w, r, oauthRoot+"/authorize?"+q.Encode(), http.StatusFound)
}
func (a *App) callback(w http.ResponseWriter, r *http.Request) {
	s, ok := a.session(r, true)
	q := r.URL.Query()
	if !ok || s.verifier == "" || q.Get("state") != s.csrf || q.Get("code") == "" {
		http.Error(w, "Invalid or expired sign-in", 403)
		return
	}
	var auth struct {
		Token string `json:"access_token"`
	}
	data := map[string]string{"client_id": a.cfg.ClientID, "client_secret": a.cfg.ClientSecret, "code": q.Get("code"),
		"redirect_uri": a.cfg.BaseURL + "/github/callback", "code_verifier": s.verifier}
	if err := a.api.request(r.Context(), "", oauthRoot+"/access_token", data, &auth); err != nil || auth.Token == "" {
		http.Error(w, "GitHub sign-in failed", 502)
		return
	}
	var user struct {
		ID int64 `json:"id"`
	}
	if err := a.api.get(r.Context(), auth.Token, "/user", &user); err != nil || user.ID != a.cfg.OperatorID {
		http.Error(w, "Operator access required", 403)
		return
	}
	if a.save(w, login{token: auth.Token, csrf: rand.Text()}, 1800) {
		http.Redirect(w, r, "/github/", http.StatusSeeOther)
	}
}

func (a *App) Register(mux *http.ServeMux) {
	a.registerConsole(mux)
	routes := http.NewServeMux()
	routes.HandleFunc("GET /github/login", a.registerLogin)
	routes.HandleFunc("GET /github/callback", a.callback)
	routes.HandleFunc("GET /github/{$}", a.setup)
	routes.HandleFunc("POST /github/enable", a.setup)
	routes.HandleFunc("POST /github/pilot", a.setup)
	routes.HandleFunc("POST /github/logout", a.setup)
	if a.cfg.WebhookSecret != "" {
		routes.HandleFunc("POST /github/webhooks", a.webhook)
	}
	mux.Handle("/github/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'")
		routes.ServeHTTP(w, r)
	}))
}

type status struct {
	ID, RepoID       int64
	Name, Arch       string
	Queued, Assigned int
	Paused           bool
	LastPoll, Wait   string
}

func (a *App) statuses(ctx context.Context) ([]status, error) {
	rows, err := a.db.Query(ctx, `SELECT s.id,r.github_id,r.full_name,s.arch,
  (SELECT count(*) FROM github_jobs j WHERE j.repository_id=r.github_id AND j.arch=s.arch AND j.status='queued'),
  s.assigned,r.access_paused OR i.suspended_at IS NOT NULL,
  coalesce(to_char(s.last_poll_at AT TIME ZONE 'UTC','YYYY-MM-DD HH24:MI:SS'), 'Waiting'),
 coalesce(s.wait_reason||' since '||to_char(s.waiting_since AT TIME ZONE 'UTC','YYYY-MM-DD HH24:MI:SS'),'')
 FROM scale_sets s JOIN repositories r ON r.github_id=s.repository_id
 JOIN installations i ON i.github_id=r.installation_id
 WHERE s.retired_at IS NULL AND r.full_name IS NOT NULL ORDER BY 1,2`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []status
	for rows.Next() {
		var x status
		if err := rows.Scan(&x.ID, &x.RepoID, &x.Name, &x.Arch, &x.Queued, &x.Assigned, &x.Paused, &x.LastPoll, &x.Wait); err != nil {
			return nil, err
		}
		result = append(result, x)
	}
	return result, rows.Err()
}

func (a *App) setup(w http.ResponseWriter, r *http.Request) {
	s, ok := a.session(r, false)
	if !ok || s.token == "" {
		if r.Method == http.MethodGet {
			http.Redirect(w, r, "/github/login", http.StatusFound)
		} else {
			http.Error(w, "Sign in first", 401)
		}
		return
	}
	if r.Method == http.MethodPost {
		r.Body = http.MaxBytesReader(w, r.Body, 4096)
		if r.ParseForm() != nil || r.PostForm.Get("csrf") != s.csrf {
			http.Error(w, "Invalid form", 403)
			return
		}
		if r.URL.Path == "/github/logout" {
			a.session(r, true)
			a.cookie(w, "", -1)
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write([]byte("Signed out of Forge."))
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	repos, allowed, err := a.scope(ctx, s.token)
	if err != nil {
		http.Error(w, "Unable to list repositories. Check installation permissions or sign in again at /github/login.", 502)
		return
	}
	if r.URL.Path == "/github/pilot" {
		id, _ := strconv.ParseInt(r.PostForm.Get("set"), 10, 64)
		if id != a.cfg.PilotSet && !slices.Contains(a.cfg.NetworkSets, id) {
			http.Error(w, "Check execution scope", 400)
			return
		}
		var repoID int64
		if err := a.db.QueryRow(ctx, "SELECT repository_id FROM scale_sets WHERE id=$1 AND repository_id=ANY($2)", id, allowed).Scan(&repoID); err != nil || a.verifyAdmin(ctx, s.token, repos, repoID) != nil {
			http.Error(w, "Repository administrator required", 403)
			return
		}
		a.changePilot(ctx, w, r)
		return
	}
	if r.Method == http.MethodPost {
		for _, repo := range repos {
			if strconv.FormatInt(repo.ID, 10) != r.PostForm.Get("repo") {
				continue
			}
			err := a.enable(ctx, s.token, repo, r.PostForm.Get("arch"))
			switch {
			case errors.Is(err, errAccess):
				http.Error(w, "Repository admin and installation permissions required", 403)
			case errors.Is(err, errConflict):
				http.Error(w, "Runner label or existing scale set conflicts with this installation", 409)
			case err != nil:
				http.Error(w, "Could not enable scale set. Inspect GitHub before retrying.", 502)
			default:
				http.Redirect(w, r, "/github/", http.StatusSeeOther)
			}
			return
		}
		http.Error(w, "Repository is unavailable", 403)
		return
	}
	sets, err := a.statuses(ctx)
	if err != nil {
		http.Error(w, "Could not read scale sets", 503)
		return
	}
	sets = slices.DeleteFunc(sets, func(x status) bool { return !slices.Contains(allowed, x.RepoID) })
	visible := func(id int64) bool { return slices.ContainsFunc(sets, func(x status) bool { return x.ID == id }) }
	network := slices.DeleteFunc(slices.Clone(a.cfg.NetworkSets), func(id int64) bool { return !visible(id) })
	var pilot *pilotStatus
	if visible(a.cfg.PilotSet) {
		pilot, err = a.pilotStatus(ctx)
	}
	if err != nil {
		http.Error(w, "Could not read pilot scope", 503)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = setupPage.Execute(w, struct {
		Repos     []Repository
		Sets      []status
		CSRF      string
		Pilot     *pilotStatus
		Network   []int64
		Operation uuid.UUID
	}{repos, sets, s.csrf, pilot, network, uuid.New()})
}

var setupPage = template.Must(template.New("github").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Forge · GitHub Actions</title>
<style>
body{font:16px/1.55 system-ui;color:#182630;background:#f7f9fa;margin:5vh auto;padding:1rem;max-width:58rem}h1,h2{line-height:1.2}h2{margin-top:2rem;font-size:1.15rem}header,form{display:flex;gap:.8rem;align-items:center;flex-wrap:wrap}header{justify-content:space-between}textarea{width:100%;box-sizing:border-box}input,select,button{background:white;font:inherit;padding:.45rem .75rem;border:1px solid #9baeb8;border-radius:.4rem;max-width:100%}button{cursor:pointer}button.primary{background:#134e4a;color:white}section{overflow:auto}table{width:100%;text-align:left;border-collapse:collapse}td,th{padding:.65rem;border-bottom:1px solid #cedade}code{white-space:nowrap}
</style></head><body>
<header><strong>Forge / GitHub Actions</strong><form method="post" action="/github/logout"><input type="hidden" name="csrf" value="{{.CSRF}}"><button>Sign out</button></form></header>
<h1>GitHub Actions</h1>
<nav><a href="/jobs">Jobs</a> · <a href="/nodes">Machines</a> · <a href="/repositories">Repositories and accounts</a></nav>
{{if .Pilot}}{{with .Pilot}}
<h2>Single-slot pilot · {{.Repo}}</h2>
<p><code>forge-linux-{{.Arch}}</code> on {{.Device}} · <a href="/devices">Pair or revoke a device</a></p>
<p>Available {{.Available}} · Held {{.Held}} · Remaining budget {{.Budget}} (microcredits)<br>Calibration expires (UTC) {{.ValidUntil}}</p>
{{if .Lease}}<h2>Active lease</h2><p>{{.Lease}} · {{.State}} · {{.VM}} · Deadline {{.Deadline}} UTC</p>{{else}}<p>No active lease.</p>{{end}}
<h2>Seed account</h2>
<form method="post" action="/github/pilot">
<input type="hidden" name="csrf" value="{{$.CSRF}}"><input type="hidden" name="set" value="{{.Set}}"><input type="hidden" name="device" value="{{.Device}}">
<input type="hidden" name="operation" value="{{.Operation}}">
<label>Whole credits <input name="credits" type="number" min="1" max="1000000" required></label>
<label>Reason <input name="reason" maxlength="200" required></label>
<button name="action" value="grant">Grant credits</button></form>
<h2>Approve a reference machine</h2>
<p>Paste this device’s <code>forge benchmark --live</code> report to link it to the funding account for 30 days from measurement. New budgets default to 10 minutes at one credit per minute. Review the maximum hold in <a href="/repositories">Repositories</a>. Approval can enable real jobs immediately.</p>
<form method="post" action="/github/pilot">
<input type="hidden" name="csrf" value="{{$.CSRF}}"><input type="hidden" name="set" value="{{.Set}}"><input type="hidden" name="device" value="{{.Device}}">
<textarea name="report" rows="5" aria-label="Benchmark JSON" required></textarea>
<label>Cumulative budget in whole credits <input name="credits" type="number" min="1" max="1000000" required></label>
<button name="action" value="calibrate" class="primary">Approve and set budget</button></form>
{{end}}{{else if .Network}}
<h2>Network execution</h2>
<p>Enabled set IDs {{range .Network}}<code>{{.}}</code> {{end}} · <a href="/devices">Pair or revoke a device</a></p>
<form method="post" action="/github/pilot">
<input type="hidden" name="csrf" value="{{.CSRF}}"><input type="hidden" name="operation" value="{{.Operation}}">
<label>Funding set <select name="set">{{range .Network}}<option>{{.}}</option>{{end}}</select></label>
<label>Whole credits <input name="credits" type="number" min="1" max="1000000" required></label>
<label>Reason <input name="reason" maxlength="200" required></label>
<button name="action" value="grant">Grant credits</button></form>
<h2>Approve a contributor and repository budget</h2>
<p>All eligible devices running with <code>--allow-jobs</code> can serve any enabled set of their architecture. The first approved benchmark becomes the network reference. Approval can start jobs immediately.</p>
<form method="post" action="/github/pilot">
<input type="hidden" name="csrf" value="{{.CSRF}}">
<label>Set <select name="set">{{range .Network}}<option>{{.}}</option>{{end}}</select></label>
<label>Device ID <input name="device" required></label>
<label>Repository concurrency <input name="limit" type="number" min="1" max="32" value="1" required></label>
<label>Cumulative budget in whole credits <input name="credits" type="number" min="1" max="1000000" required></label>
<textarea name="report" rows="5" aria-label="Benchmark JSON" placeholder="Paste benchmark JSON for this device and concurrency" required></textarea>
<button name="action" value="calibrate" class="primary">Approve and set budget</button></form>
{{else}}
<p>Discovery is active. This configuration advertises zero runner capacity and cannot execute jobs. Use a test repository and cancel test jobs in GitHub after checking the queue.</p>{{end}}
<h2>Repository scale sets</h2>
{{if .Sets}}<section><table><thead><tr><th>Set ID</th><th>Repository</th><th>Label</th><th>Queued</th><th>Assigned</th><th>Last poll (UTC)</th><th>Waiting (UTC)</th></tr></thead>
<tbody>{{range .Sets}}<tr><td>{{.ID}}</td><td>{{.Name}}</td><td><code>forge-linux-{{.Arch}}</code></td><td>{{.Queued}}</td><td>{{.Assigned}}</td><td>{{if .Paused}}Access paused{{else}}{{.LastPoll}}{{end}}</td><td>{{.Wait}}</td></tr>{{end}}</tbody></table></section>
{{else}}<p>No scale sets enabled yet.</p>{{end}}
<h2>Enable discovery</h2>
<p>Enabling creates a repository-scoped scale set on GitHub. Install the Forge App with Administration read and write, Actions read and Metadata read. Only repository admins can enable it.</p>
{{if .Repos}}<form method="post" action="/github/enable"><input type="hidden" name="csrf" value="{{.CSRF}}">
<select name="repo" aria-label="Repository">{{range .Repos}}<option value="{{.ID}}">{{.Name}}</option>{{end}}</select>
<select name="arch" aria-label="Architecture"><option value="arm64">Linux ARM64</option><option value="x64">Linux x64</option></select>
<button class="primary">Enable scale set</button></form>
{{else}}<p>No eligible installed repositories. Check the App's repository access and permissions.</p>{{end}}
</body></html>`))
