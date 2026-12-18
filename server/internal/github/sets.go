package github

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"
	"github.com/jackc/pgx/v5"
)

const defaultGroup = 1

type Set struct {
	ID       int64 // Forge primary key. Remote IDs are scoped to a repository.
	RemoteID int
	Repo     Repository
	Arch     string
}

func (s Set) label() string { return "forge-linux-" + s.Arch }

type session interface {
	listener.Client
	Close(context.Context) error
}
type remote interface {
	GetRunnerByName(context.Context, string) (*scaleset.RunnerReference, error)
	RemoveRunner(context.Context, int64) error
	ListRunnerScaleSets(context.Context, int) ([]scaleset.RunnerScaleSet, error)
	CreateRunnerScaleSet(context.Context, *scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error)
	open(context.Context, int) (session, error)
	GenerateJitRunnerConfig(context.Context, *scaleset.RunnerScaleSetJitRunnerSetting, int) (*scaleset.RunnerScaleSetJitRunnerConfig, error)
}

type sdk struct{ *scaleset.Client }

func newRemote(r Repository, signer scaleset.JWTProvider) (remote, error) {
	if !r.valid() {
		return nil, errAccess
	}
	c, err := scaleset.NewClientWithJWTProvider(scaleset.ClientWithJWTProviderConfig{
		GitHubConfigURL: "https://github.com/" + r.Name, InstallationID: r.Installation,
		SystemInfo: scaleset.SystemInfo{System: "forge", Version: "0.1.0", Subsystem: "listener"},
	}, signer, scaleset.WithLogger(slog.New(slog.DiscardHandler)), scaleset.WithRetry(scaleset.RetryConfig{}))
	if err != nil {
		return nil, err
	}
	return sdk{c}, nil
}
func (c sdk) open(ctx context.Context, id int) (session, error) {
	info := c.SystemInfo()
	info.ScaleSetID = id
	c.SetSystemInfo(info)
	return c.MessageSessionClient(ctx, id, "forge")
}

// A matching name alone cannot establish ownership. Even a create whose
// response was lost needs operator reconciliation before attaching.
func (s Set) verify(ctx context.Context, client remote) error {
	sets, err := client.ListRunnerScaleSets(ctx, defaultGroup)
	if err != nil {
		return err
	}
	found := false
	for _, candidate := range sets {
		match := strings.EqualFold(candidate.Name, s.label())
		for _, l := range candidate.Labels {
			match = match || strings.EqualFold(l.Name, s.label())
		}
		if candidate.ID == s.RemoteID && s.RemoteID > 0 {
			if candidate.Name != s.label() || len(candidate.Labels) != 1 || candidate.Labels[0].Name != s.label() {
				return errConflict
			}
			found = true
		} else if match {
			return errConflict
		}
	}
	if s.RemoteID != 0 && !found {
		return errConflict
	}
	return nil
}

func (a *App) enable(ctx context.Context, userToken string, r Repository, arch string) error {
	if !r.valid() || (arch != "arm64" && arch != "x64") {
		return errAccess
	}
	var repo Repository
	if err := a.api.get(ctx, userToken, "/repos/"+r.Name, &repo); err != nil {
		return err
	}
	if !repo.Permissions.Admin || repo.ID != r.ID {
		return errAccess
	}
	token, err := a.api.validate(ctx, r)
	if err != nil {
		return err
	}
	s := Set{Repo: r, Arch: arch}
	var wrongOwner bool
	if err := a.db.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM repositories r WHERE r.github_id=$1 AND
			(r.installation_id<>$2 OR NOT EXISTS (
				SELECT 1 FROM memberships m JOIN users u ON m.user_id=u.id
				WHERE m.account_id=r.account_id AND u.github_id=$3 AND m.role='admin'
			)))`, r.ID, r.Installation, a.cfg.OperatorID).Scan(&wrongOwner); err != nil {
		return err
	}
	if wrongOwner {
		return errAccess
	}
	err = a.db.QueryRow(ctx, `SELECT s.id,s.github_id FROM scale_sets s JOIN repositories r ON r.github_id=s.repository_id
 WHERE s.repository_id=$1 AND s.arch=$2 AND s.retired_at IS NULL AND r.installation_id=$3`, r.ID, arch, r.Installation).Scan(&s.ID, &s.RemoteID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	client, err := a.sets(r)
	if err != nil {
		return err
	}
	if err = s.verify(ctx, client); err != nil {
		return err
	}
	if s.ID == 0 {
		type runner struct {
			Labels []scaleset.Label `json:"labels"`
		}
		runners, err := pages[runner](ctx, a.api, token, "/repos/"+r.Name+"/actions/runners", "runners", maxPages)
		if err != nil {
			return err
		}
		for _, v := range runners {
			for _, label := range v.Labels {
				if strings.EqualFold(label.Name, s.label()) {
					return errConflict
				}
			}
		}
		created, err := client.CreateRunnerScaleSet(ctx, &scaleset.RunnerScaleSet{Name: s.label(), RunnerGroupID: defaultGroup, Labels: []scaleset.Label{{Name: s.label(), Type: "System"}}})
		if err != nil {
			return err
		}
		if created == nil || created.ID < 1 || created.Name != s.label() {
			return errConflict
		}
		s.RemoteID = created.ID
	}
	// Remote creation is never compensated by deleting a possibly shared set.
	err = pgx.BeginFunc(ctx, a.db, func(tx pgx.Tx) error {
		if err := a.actor(ctx, tx); err != nil {
			return err
		}
		var user, account int64
		err := tx.QueryRow(ctx, `INSERT INTO users(github_id) VALUES($1) ON CONFLICT(github_id) DO UPDATE SET github_id=excluded.github_id RETURNING id`, a.cfg.OperatorID).Scan(&user)
		if err != nil {
			return err
		}
		err = tx.QueryRow(ctx, `SELECT account_id FROM memberships WHERE user_id=$1 AND role='admin' ORDER BY (account_id=(SELECT account_id FROM repositories WHERE github_id=$2)) DESC,account_id LIMIT 1`, user, r.ID).Scan(&account)
		if errors.Is(err, pgx.ErrNoRows) {
			if err = tx.QueryRow(ctx, "INSERT INTO accounts(name) VALUES('Personal') RETURNING id").Scan(&account); err != nil {
				return err
			}
			_, err = tx.Exec(ctx, "INSERT INTO memberships VALUES($1,$2,'admin')", account, user)
		}
		if err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `INSERT INTO installations(github_id) VALUES($1) ON CONFLICT(github_id) DO UPDATE SET suspended_at=NULL`, r.Installation); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO repositories(github_id,installation_id,account_id,concurrency_limit,full_name) VALUES($1,$2,$3,1,$4)
   ON CONFLICT(github_id) DO UPDATE SET full_name=excluded.full_name, access_paused=false
   WHERE repositories.installation_id=excluded.installation_id AND repositories.account_id=excluded.account_id`, r.ID, r.Installation, account, r.Name)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return errAccess
		}
		if s.ID != 0 {
			return nil
		}
		_, err = tx.Exec(ctx, "INSERT INTO scale_sets(repository_id,arch,github_id) VALUES($1,$2,$3)", r.ID, arch, s.RemoteID)
		return err
	})
	if err == nil {
		a.notify()
	}
	return err
}

func (a *App) notify() {
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

func (a *App) enabled(ctx context.Context) ([]Set, error) {
	rows, err := a.db.Query(ctx, `SELECT s.id, s.github_id, r.github_id, r.full_name, r.installation_id, s.arch
 FROM scale_sets s JOIN repositories r ON r.github_id=s.repository_id JOIN installations i ON i.github_id=r.installation_id
 WHERE s.retired_at IS NULL AND r.full_name IS NOT NULL AND NOT r.access_paused AND i.suspended_at IS NULL ORDER BY s.id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Set, error) {
		var s Set
		err := row.Scan(&s.ID, &s.RemoteID, &s.Repo.ID, &s.Repo.Name, &s.Repo.Installation, &s.Arch)
		return s, err
	})
}

func (a *App) reconcile(ctx context.Context, s Set) (remote, error) {
	if _, err := a.api.validate(ctx, s.Repo); err != nil {
		return nil, err
	}
	c, err := a.sets(s.Repo)
	if err != nil {
		return nil, err
	}
	check, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err = s.verify(check, c); err != nil {
		a.api.throttle(err)
		return nil, fmt.Errorf("verify set %d: %w", s.ID, err)
	}
	return c, nil
}
