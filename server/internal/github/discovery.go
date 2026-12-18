package github

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type run struct {
	ID      int64 `json:"id"`
	Attempt int   `json:"run_attempt"`
}
type job struct {
	Name       string     `json:"name"`
	Workflow   string     `json:"workflow_name"`
	HeadSHA    string     `json:"head_sha"`
	ID         int64      `json:"id"`
	RunID      int64      `json:"run_id"`
	Attempt    int        `json:"run_attempt"`
	Labels     []string   `json:"labels"`
	Status     string     `json:"status"`
	Conclusion string     `json:"conclusion"`
	RunnerID   int64      `json:"runner_id"`
	RunnerName string     `json:"runner_name"`
	Started    *time.Time `json:"started_at"`
	Finished   *time.Time `json:"completed_at"`
}

func architecture(labels []string) string {
	var arch string
	for _, label := range labels {
		switch strings.ToLower(label) {
		case "forge-linux-x64", "forge-linux-arm64":
			next := strings.TrimPrefix(strings.ToLower(label), "forge-linux-")
			if arch != "" && arch != next {
				return ""
			}
			arch = next
		}
	}
	return arch
}

type writer interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

// Both REST and optional webhooks feed this single monotone view of an attempt.
// Repeated observations refresh the scan timestamp without reopening a job.
func recordJob(ctx context.Context, db writer, repo int64, j job, rest bool) error {
	arch := architecture(j.Labels)
	if arch == "" {
		return nil
	}
	if j.ID <= 0 || j.RunID <= 0 || j.Attempt <= 0 || j.Status == "" {
		return errors.New("invalid workflow job identity")
	}
	_, err := db.Exec(ctx, `
 INSERT INTO github_jobs(repository_id,run_id,attempt,job_id,arch,status,conclusion,runner_id,runner_name,started_at,completed_at,rest_confirmed,workflow_name,job_name,head_sha)
 SELECT $1,$2,$3,$4,$5,$6,nullif($7,''),nullif($8::bigint,0),nullif($9,''),$10,$11,$12,nullif($13,''),nullif($14,''),nullif($15,'')
 FROM repositories r JOIN installations i ON i.github_id=r.installation_id
 WHERE r.github_id=$1 AND NOT r.access_paused AND i.suspended_at IS NULL
 AND EXISTS(SELECT 1 FROM scale_sets WHERE repository_id=$1 AND arch=$5 AND retired_at IS NULL)
 ON CONFLICT(repository_id,run_id,attempt,job_id) DO UPDATE SET
 workflow_name=excluded.workflow_name,job_name=excluded.job_name,head_sha=excluded.head_sha,
 arch=excluded.arch,status=excluded.status,rest_confirmed=excluded.rest_confirmed,conclusion=coalesce(excluded.conclusion,github_jobs.conclusion),
 runner_id=coalesce(excluded.runner_id,github_jobs.runner_id),
 runner_name=coalesce(excluded.runner_name,github_jobs.runner_name),
 started_at=coalesce(excluded.started_at,github_jobs.started_at),
 completed_at=coalesce(excluded.completed_at,github_jobs.completed_at),checked_at=now()
 WHERE (NOT github_jobs.rest_confirmed OR excluded.rest_confirmed)
 AND (github_jobs.status<>'completed' OR excluded.status='completed')
 AND (github_jobs.status<>'in_progress' OR excluded.status IN ('in_progress','completed'))`,
		repo, j.RunID, j.Attempt, j.ID, arch, j.Status, j.Conclusion, j.RunnerID, j.RunnerName, j.Started, j.Finished,
		rest && j.Status == "completed" && j.Started != nil && j.Finished != nil && j.RunnerID > 0 && j.RunnerName != "" && j.Conclusion != "", j.Workflow, j.Name, j.HeadSHA)
	return err
}

// Scan overlapping pages each pass, prioritizing the oldest open attempts so
// completions are found even after their runs drop out of the active lists.
func (a *App) scan(ctx context.Context, r Repository, cursor *int) error {
	token, err := a.api.validate(ctx, r)
	if err != nil {
		return err
	}
	prefix := "/repos/" + r.Name + "/actions/runs"
	rows, err := a.db.Query(ctx, `SELECT run_id,attempt FROM github_jobs WHERE repository_id=$1 AND (status<>'completed' OR
 (NOT rest_confirmed AND EXISTS(SELECT 1 FROM leases l JOIN open_holds h ON h.lease_id=l.id
 WHERE l.repository_id=$1 AND l.runner_name=github_jobs.runner_name)))
 GROUP BY run_id,attempt ORDER BY min(checked_at),run_id,attempt LIMIT 4`, r.ID)
	if err != nil {
		return err
	}
	var work, active []run
	for rows.Next() {
		var v run
		if err = rows.Scan(&v.ID, &v.Attempt); err != nil {
			rows.Close()
			return err
		}
		work = append(work, v)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	// A short job can finish between scans and fall off the recent
	// list. Target its actual assigned run and include all rerun attempts.
	targets, err := a.db.Query(ctx, `SELECT x.run_id FROM pilot_runs p JOIN leases l ON l.id=p.lease_id
      JOIN open_holds h ON h.lease_id=l.id JOIN github_requests x ON x.set_id=l.set_id
       AND x.runner_id=p.runner_id AND x.runner_name=l.runner_name
      WHERE l.repository_id=$1 AND x.state IN ('running','completed')
      GROUP BY x.run_id ORDER BY min(l.reserved_at) LIMIT 4`, r.ID)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(targets, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	for _, runID := range ids {
		jobs, err := pages[job](ctx, a.api, token, fmt.Sprintf("%s/%d/jobs?filter=all", prefix, runID), "jobs", maxPages)
		if err != nil && !errors.Is(err, errLimit) && !errors.Is(err, apiError(404)) {
			return err
		}
		for _, j := range jobs {
			if j.RunID != runID {
				return errors.New("GitHub returned a different workflow run")
			}
			if j.Attempt > 0 {
				if err = recordJob(ctx, a.db, r.ID, j, true); err != nil {
					return err
				}
			}
		}
	}
	for _, status := range []string{"queued", "in_progress"} {
		found, err := pages[run](ctx, a.api, token, prefix+"?status="+status, "workflow_runs", 2)
		if err != nil && !errors.Is(err, errLimit) {
			return err
		}
		active = append(active, found...)
	}
	// A short run may start and finish between polls. Revisit recent
	// completions too, without allowing them to crowd out live demand.
	recent, err := pages[run](ctx, a.api, token, prefix+"?status=completed", "workflow_runs", 1)
	if err != nil && !errors.Is(err, errLimit) {
		return err
	}
	work = append(work, recent[:min(len(recent), 2)]...)
	// Rotate the window within the bounded set, even if the first entries are
	// long-running jobs from unrelated workflows.
	if n := len(active); n > 0 {
		for i := 0; i < min(8, n); i++ {
			work = append(work, active[(*cursor+i)%n])
		}
		*cursor = (*cursor + min(8, n)) % n
	}
	seen := make(map[run]bool)
	for _, v := range work {
		if seen[v] || v.ID <= 0 || v.Attempt <= 0 {
			continue
		}
		seen[v] = true
		path := fmt.Sprintf("%s/%d/attempts/%d/jobs", prefix, v.ID, v.Attempt)
		jobs, err := pages[job](ctx, a.api, token, path, "jobs", maxPages)
		if err != nil && !errors.Is(err, errLimit) {
			if errors.Is(err, apiError(404)) {
				continue
			}
			return err
		}
		for _, j := range jobs {
			if j.RunID != v.ID || (j.Attempt != 0 && j.Attempt != v.Attempt) {
				return errors.New("GitHub returned a different run attempt")
			}
			j.Attempt = v.Attempt
			if err = recordJob(ctx, a.db, r.ID, j, true); err != nil {
				return err
			}
		}
	}
	return nil
}
