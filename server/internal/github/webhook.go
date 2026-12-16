package github

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"
)

type delivery struct {
	Action       string       `json:"action"`
	Installation installation `json:"installation"`
	Repo         Repository   `json:"repository"`
	Removed      []Repository `json:"repositories_removed"`
	Job          job          `json:"workflow_job"`
}

func (a *App) webhook(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 2<<20))
	if err != nil {
		http.Error(w, "invalid body", 400)
		return
	}
	header := r.Header.Get("X-Hub-Signature-256")
	signature, err := hex.DecodeString(strings.TrimPrefix(header, "sha256="))
	mac := hmac.New(sha256.New, []byte(a.cfg.WebhookSecret))
	mac.Write(body)
	if a.cfg.WebhookSecret == "" || err != nil || !strings.HasPrefix(header, "sha256=") || !hmac.Equal(signature, mac.Sum(nil)) {
		http.Error(w, "invalid signature", 401)
		return
	}
	id, event := r.Header.Get("X-GitHub-Delivery"), r.Header.Get("X-GitHub-Event")
	var d delivery
	if id == "" || len(id) > 128 || event == "" || len(event) > 80 || json.Unmarshal(body, &d) != nil {
		http.Error(w, "invalid delivery", 400)
		return
	}
	ctx := r.Context()
	err = pgx.BeginFunc(ctx, a.db, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, "INSERT INTO github_deliveries(delivery_id,event) VALUES($1,$2) ON CONFLICT DO NOTHING", id, event)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		switch event {
		case "workflow_job":
			var allowed bool
			if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM repositories WHERE github_id=$1 AND installation_id=$2)", d.Repo.ID, d.Installation.ID).Scan(&allowed); err != nil {
				return err
			}
			if allowed {
				return recordJob(ctx, tx, d.Repo.ID, d.Job, false)
			}
		case "installation":
			// Only an authenticated, freshly revalidated operator action restores access.
			if d.Action == "deleted" || d.Action == "suspend" {
				if _, err := tx.Exec(ctx, "UPDATE installations SET suspended_at=now() WHERE github_id=$1", d.Installation.ID); err != nil {
					return err
				}
				_, err = tx.Exec(ctx, "UPDATE repositories SET access_paused=true WHERE installation_id=$1", d.Installation.ID)
			}
		case "installation_repositories":
			var ids []int64
			for _, repo := range d.Removed {
				ids = append(ids, repo.ID)
			}
			_, err = tx.Exec(ctx, `UPDATE repositories SET access_paused=true WHERE installation_id=$1 AND github_id=ANY($2::bigint[])`, d.Installation.ID, ids)
		}
		return err
	})
	if err != nil {
		http.Error(w, "delivery unavailable", 503)
		return
	}
	a.notify()
	w.WriteHeader(http.StatusNoContent)
}
