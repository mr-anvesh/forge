package github

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mr-anvesh/forge/server/internal/config"
	"github.com/mr-anvesh/forge/server/migrations"
)

func database(t *testing.T) *pgxpool.Pool {
	t.Helper()
	conn := os.Getenv("FORGE_TEST_DATABASE_URL")
	if conn == "" {
		t.Skip("set FORGE_TEST_DATABASE_URL to run the PostgreSQL scenarios")
	}
	cfg, err := pgxpool.ParseConfig(conn)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("gh_test_%d", time.Now().UnixNano())
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err = pool.Exec(t.Context(), "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	if err := migrations.Apply(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
	return pool
}

type fakeRemote struct {
	jit        func(string) (*scaleset.RunnerScaleSetJitRunnerConfig, error)
	registered *scaleset.RunnerReference
	sets       []scaleset.RunnerScaleSet
	next       session
}

func (f *fakeRemote) ListRunnerScaleSets(context.Context, int) ([]scaleset.RunnerScaleSet, error) {
	return f.sets, nil
}
func (f *fakeRemote) CreateRunnerScaleSet(_ context.Context, s *scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error) {
	s.ID = 80 + len(f.sets)
	f.sets = append(f.sets, *s)
	return s, nil
}
func (f *fakeRemote) open(context.Context, int) (session, error) { return f.next, nil }
func (f *fakeRemote) GetRunnerByName(context.Context, string) (*scaleset.RunnerReference, error) {
	return f.registered, nil
}
func (f *fakeRemote) RemoveRunner(_ context.Context, id int64) error {
	if f.registered == nil || int64(f.registered.ID) != id {
		return errConflict
	}
	f.registered = nil
	return nil
}
func (f *fakeRemote) GenerateJitRunnerConfig(_ context.Context, settings *scaleset.RunnerScaleSetJitRunnerSetting, _ int) (*scaleset.RunnerScaleSetJitRunnerConfig, error) {
	if f.jit != nil {
		return f.jit(settings.Name)
	}
	panic("Phase C must not issue JIT credentials")
}

func newTestApp(t *testing.T) (*App, *fakeRemote) {
	t.Helper()
	remoteClient := &fakeRemote{}
	a := &App{db: database(t), cfg: config.GitHub{OperatorID: 45}, api: githubAPI(t, nil), wake: make(chan struct{}, 1)}
	a.sets = func(r Repository) (remote, error) { return remoteClient, nil }
	return a, remoteClient
}

func enableTestSet(t *testing.T, a *App) Set {
	t.Helper()
	if err := a.enable(t.Context(), "user", demo, "arm64"); err != nil {
		t.Fatal(err)
	}
	sets, err := a.enabled(t.Context())
	if err != nil || len(sets) != 1 {
		t.Fatal(sets, err)
	}
	return sets[0]
}

func TestRepositorySetup(t *testing.T) {
	a, remote := newTestApp(t)
	mux := http.NewServeMux()
	a.Register(mux)
	rec := httptest.NewRecorder()
	a.save(rec, login{csrf: "valid", token: "user"}, 60)
	do := func(method, path, csrf string) *httptest.ResponseRecorder {
		form := url.Values{"repo": {"22"}, "csrf": {csrf}, "arch": {"arm64"}}
		req := httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(rec.Result().Cookies()[0])
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, req)
		return res
	}
	if got := do("POST", "/github/enable", "bad"); got.Code != 403 {
		t.Fatal(got.Code)
	}
	for range 2 {
		got := do("POST", "/github/enable", "valid")
		if got.Code != 303 {
			t.Fatal(got.Code, got.Body)
		}
	}
	if len(remote.sets) != 1 {
		t.Fatal("non-idempotent create")
	}
	got := do("GET", "/github/", "")
	if got.Code != 200 || !strings.Contains(got.Body.String(), "forge-linux-arm64") {
		t.Fatal(got.Code, got.Body)
	}
	if err := a.enable(t.Context(), "user", demo, "x64"); err != nil {
		t.Fatal(err)
	}
	enabled, err := a.enabled(t.Context())
	if err != nil || len(enabled) != 2 {
		t.Fatal(enabled, err)
	}
	remote.sets[0].ID++
	if _, err := a.reconcile(t.Context(), enabled[0]); !errors.Is(err, errConflict) {
		t.Fatal("adopted changed ID", err)
	}
}

func TestWebhookAndSuspension(t *testing.T) {
	a, _ := newTestApp(t)
	a.cfg.WebhookSecret = "local-secret-only"
	set := enableTestSet(t, a)
	send := func(id, event, body string, signed bool) int {
		req := httptest.NewRequest("POST", "/github/webhooks", strings.NewReader(body))
		req.Header.Set("X-GitHub-Delivery", id)
		req.Header.Set("X-GitHub-Event", event)
		if signed {
			h := hmac.New(sha256.New, []byte(a.cfg.WebhookSecret))
			h.Write([]byte(body))
			req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(h.Sum(nil)))
		}
		rec := httptest.NewRecorder()
		a.webhook(rec, req)
		return rec.Code
	}
	base := `{"installation":{"id":11},"repository":{"id":22},"workflow_job":{"id":345,"run_id":99,"run_attempt":2,"labels":["forge-linux-arm64"],"status":"queued"}}`
	if got := send("a", "workflow_job", base, false); got != 401 {
		t.Fatal(got)
	}
	for _, tc := range []struct{ id, body string }{{"a", base}, {"a", base}, {"b", strings.Replace(base, "queued", "completed", 1)}, {"c", base}} {
		if got := send(tc.id, "workflow_job", tc.body, true); got != 204 {
			t.Fatalf("delivery %s returned %d", tc.id, got)
		}
	}
	var state string
	var deliveries int
	err := a.db.QueryRow(t.Context(), "SELECT status,(SELECT count(*) FROM github_deliveries) FROM github_jobs WHERE job_id=345").Scan(&state, &deliveries)
	if err != nil || state != "completed" || deliveries != 3 {
		t.Fatal(state, deliveries, err)
	}
	if got := send("d", "installation_repositories", `{"installation":{"id":11},"repositories_removed":[{"id":22}]}`, true); got != 204 {
		t.Fatal(got)
	}
	enabled, err := a.enabled(t.Context())
	if err != nil || len(enabled) != 0 {
		t.Fatal(enabled, err)
	}
	if _, err := (&stream{set: set, db: a.db}).observe(t.Context(), nil); !errors.Is(err, errAccess) {
		t.Fatal("removed repo still active", err)
	}
	enableTestSet(t, a)
	if got := send("e", "installation", `{"action":"suspend","installation":{"id":11}}`, true); got != 204 {
		t.Fatal(got)
	}
	enabled, err = a.enabled(t.Context())
	if err != nil || len(enabled) != 0 {
		t.Fatal(enabled, err)
	}
}

type scriptedSession struct {
	messages    []*scaleset.RunnerScaleSetMessage
	polls, acks []int
	acquire     func([]int64) ([]int64, error)
	closed      bool
}

func (s *scriptedSession) Session() scaleset.RunnerScaleSetSession {
	return scaleset.RunnerScaleSetSession{SessionID: uuid.MustParse("05272c2b-8178-4911-989b-05e269baa72f"), Statistics: &scaleset.RunnerScaleSetStatistic{}}
}
func (s *scriptedSession) GetMessage(_ context.Context, last, capacity int) (*scaleset.RunnerScaleSetMessage, error) {
	s.polls = append(s.polls, capacity)
	if len(s.messages) == 0 {
		return nil, io.EOF
	}
	m := s.messages[0]
	s.messages = s.messages[1:]
	return m, nil
}
func (s *scriptedSession) DeleteMessage(_ context.Context, id int) error {
	s.acks = append(s.acks, id)
	return nil
}
func (s *scriptedSession) AcquireJobs(_ context.Context, ids []int64) ([]int64, error) {
	return s.acquire(ids)
}
func (s *scriptedSession) Close(context.Context) error { s.closed = true; return nil }

func message(t *testing.T, name string) *scaleset.RunnerScaleSetMessage {
	t.Helper()
	var msg scaleset.RunnerScaleSetMessage
	if err := json.Unmarshal([]byte(fixture(t, name)), &msg); err != nil {
		t.Fatal(err)
	}
	return &msg
}

func grant(t *testing.T, a *App, ids ...int64) *DiscoverySlot {
	t.Helper()
	slot, err := NewFundedSlot(a.db, ids, "node", 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	return slot
}

func TestDiscoverAcquireCancelWithoutWebhooks(t *testing.T) {
	a, remote, set := funded(t)
	a.grants = nil
	ctx := t.Context()
	canceled := false
	queued := fixture(t, "queued")
	finished := fixture(t, "cancelled-job")
	a.api = githubAPI(t, func(r *http.Request) (int, string) {
		switch r.URL.Path {
		case "/repos/test/demo/actions/runs":
			if !canceled && r.URL.Query().Get("status") == "queued" {
				return 200, `{"workflow_runs":[{"id":3001,"run_attempt":2}]}`
			}
			return 200, `{"workflow_runs":[]}`
		case "/repos/test/demo/actions/runs/3001/attempts/2/jobs":
			if canceled {
				return 200, finished
			}
			return 200, queued
		}
		t.Errorf("unexpected path %s", r.URL.Path)
		return 500, ""
	})
	cursor := 0
	if err := a.scan(ctx, set.Repo, &cursor); err != nil {
		t.Fatal(err)
	}
	stats, err := a.statuses(ctx)
	if err != nil || len(stats) != 1 || stats[0].Queued != 1 {
		t.Fatal(stats, err)
	}
	available := message(t, "available")
	zero := &scriptedSession{messages: []*scaleset.RunnerScaleSetMessage{nil, available}}
	remote.next = zero
	if err := a.listenOnce(ctx, set); !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	if !zero.closed || !slices.Equal(zero.polls, []int{0, 0, 0}) {
		t.Fatal(zero)
	}
	calls := 0
	a.grants = grant(t, a, set.ID)
	active := &scriptedSession{messages: []*scaleset.RunnerScaleSetMessage{available, available, nil, message(t, "canceled")}}
	active.acquire = func(ids []int64) ([]int64, error) {
		calls++
		if !slices.Equal(ids, []int64{901}) {
			t.Fatal(ids)
		}
		var pending bool
		if err := a.db.QueryRow(ctx, "SELECT state='pending' AND grant_key='node:0' FROM github_requests WHERE request_id=901").Scan(&pending); err != nil || !pending {
			t.Fatal("intent not committed before acquisition", err)
		}
		return ids, nil
	}
	remote.next = active
	if err := a.listenOnce(ctx, set); !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	if calls != 1 || !active.closed || !slices.Equal(active.acks, []int{7, 7, 8}) || active.polls[0] != 1 {
		t.Fatal(calls, active)
	}
	canceled = true
	if err := a.scan(ctx, set.Repo, &cursor); err != nil {
		t.Fatal(err)
	}
	var count int
	err = a.db.QueryRow(ctx, `SELECT count(*) FROM github_requests r JOIN github_jobs j ON j.run_id=r.run_id
    WHERE r.state='completed' AND r.result='canceled' AND r.acquire_result AND j.attempt=2 AND j.status='completed'
    AND j.job_id=9007199254741019 AND j.conclusion='cancelled'`).Scan(&count)
	if err != nil || count != 1 {
		t.Fatal(count, err)
	}
	if _, err = a.db.Exec(ctx, `INSERT INTO github_requests(set_id,request_id,scale_job_id,run_id,state,grant_key)
 VALUES($1,902,'later',3002,'pending','node:0')`, set.ID); err != nil {
		t.Fatal("grant leaked after terminal event", err)
	}
}

func TestLostAcquisitionIsNotReplayed(t *testing.T) {
	a, remote, set := funded(t)
	a.grants = nil
	ctx := t.Context()
	// A second repo has a distinct local set even if its remote ID is the same.
	if _, err := a.db.Exec(ctx, `
 INSERT INTO repositories(github_id,installation_id,account_id,full_name,concurrency_limit)
 SELECT 23,installation_id,account_id,'test/other',1 FROM repositories WHERE github_id=22;
 INSERT INTO scale_sets(repository_id,arch,github_id) VALUES(23,'arm64',80)`); err != nil {
		t.Fatal(err)
	}
	sets, err := a.enabled(ctx)
	if err != nil || len(sets) != 2 {
		t.Fatal(sets, err)
	}
	other := sets[1]
	slot := grant(t, a, set.ID, other.ID)
	capacity := func(s Set, want int) {
		t.Helper()
		n, err := slot.Capacity(ctx, s)
		if err != nil || n != want {
			t.Fatalf("set %d capacity %d want %d: %v", s.ID, n, want, err)
		}
	}
	capacity(set, 1)
	capacity(other, 0)
	if err := slot.PollComplete(ctx, set); err != nil {
		t.Fatal(err)
	}
	capacity(set, 0)
	capacity(other, 1)
	if err := slot.PollComplete(ctx, other); err != nil {
		t.Fatal(err)
	}
	capacity(set, 1)

	a.grants = slot
	available := message(t, "available")
	lost := errors.New("connection lost")
	first := &scriptedSession{messages: []*scaleset.RunnerScaleSetMessage{available}, acquire: func([]int64) ([]int64, error) {
		capacity(other, 0)
		return nil, lost
	}}
	remote.next = first
	if err := a.listenOnce(ctx, set); !errors.Is(err, lost) || len(first.acks) != 0 || !first.closed {
		t.Fatal(err, first)
	}
	// Rebuild in-memory state with a different preferred owner. PostgreSQL's
	// committed pending intent must still prevent that slot from rotating.
	slot = grant(t, a, other.ID, set.ID)
	a.grants = slot
	capacity(other, 0)
	capacity(set, 1)
	reconnect := &scriptedSession{messages: []*scaleset.RunnerScaleSetMessage{available, nil, message(t, "canceled")}}
	remote.next = reconnect
	if err := a.listenOnce(ctx, set); !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	if !slices.Equal(reconnect.acks, []int{7, 8}) || !slices.Equal(reconnect.polls, []int{1, 1, 1, 0}) {
		t.Fatal(reconnect)
	}
	capacity(other, 1)
}

func TestScopeAndApprovalBeforeAcquisition(t *testing.T) {
	a, remote := newTestApp(t)
	set := enableTestSet(t, a)
	a.grants = grant(t, a, set.ID)
	denied := message(t, "available")
	denied.JobAvailableMessages[0].RunnerRequestID = 902
	s := &scriptedSession{messages: []*scaleset.RunnerScaleSetMessage{denied}}
	remote.next = s
	ctx := t.Context()
	if err := a.listenOnce(ctx, set); !errors.Is(err, io.EOF) || len(s.acks) != 1 {
		t.Fatal(err, s)
	}
	malicious := message(t, "available")
	malicious.JobAvailableMessages[0].RepositoryName = "other"
	s = &scriptedSession{messages: []*scaleset.RunnerScaleSetMessage{malicious}}
	remote.next = s
	if err := a.listenOnce(ctx, set); !errors.Is(err, errAccess) || len(s.acks) != 0 {
		t.Fatal(err, s)
	}
	var n int
	if err := a.db.QueryRow(ctx, "SELECT count(*) FROM github_requests WHERE grant_key IS NOT NULL").Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
}

func TestConflictBeforeRemoteCreation(t *testing.T) {
	a, remote := newTestApp(t)
	remote.sets = []scaleset.RunnerScaleSet{{ID: 92, Name: "someone-else", Labels: []scaleset.Label{{Name: "Forge-Linux-ARM64"}}}}
	if err := a.enable(t.Context(), "user", demo, "arm64"); !errors.Is(err, errConflict) {
		t.Fatal(err)
	}
	if len(remote.sets) != 1 {
		t.Fatal("created over existing label")
	}
}

func TestSupervisorDrainsOnCancellation(t *testing.T) {
	a, remote := newTestApp(t)
	enableTestSet(t, a)
	a.api = githubAPI(t, func(r *http.Request) (int, string) { return 200, `{"workflow_runs":[]}` })
	s := &blockingSession{started: make(chan struct{})}
	remote.next = s
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	select {
	case <-s.started:
		cancel()
	case <-ctx.Done():
		t.Fatal("session never opened")
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) || !s.closed {
			t.Fatal("supervisor failed to drain", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("listener shutdown timed out")
	}
}

type blockingSession struct {
	scriptedSession
	started chan struct{}
}

func (s *blockingSession) GetMessage(ctx context.Context, _, capacity int) (*scaleset.RunnerScaleSetMessage, error) {
	if capacity != 0 {
		return nil, errors.New("unexpected live capacity")
	}
	close(s.started)
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestAttemptOverlapAndMissedCompletion(t *testing.T) {
	a, _ := newTestApp(t)
	set := enableTestSet(t, a)
	a.api = githubAPI(t, func(r *http.Request) (int, string) {
		switch r.URL.Path {
		case "/repos/test/demo/actions/runs":
			switch r.URL.Query().Get("status") {
			case "completed":
				return 200, `{"workflow_runs":[{"id":3001,"run_attempt":1}]}`
			case "queued":
				return 200, `{"workflow_runs":[{"id":3001,"run_attempt":2}]}`
			default:
				return 200, `{"workflow_runs":[]}`
			}
		case "/repos/test/demo/actions/runs/3001/attempts/1/jobs":
			return 200, `{"jobs":[{"run_id":3001,"id":42,"labels":["forge-linux-arm64"],"status":"completed","conclusion":"failure"}]}`
		case "/repos/test/demo/actions/runs/3001/attempts/2/jobs":
			return 200, `{"jobs":[{"run_id":3001,"id":43,"labels":["forge-linux-arm64"],"status":"queued"}]}`
		}
		t.Errorf("unexpected path %s", r.URL.Path)
		return 500, ""
	})
	cursor := 0
	for range 2 {
		if err := a.scan(t.Context(), set.Repo, &cursor); err != nil {
			t.Fatal(err)
		}
	}
	var n, attempts int
	if err := a.db.QueryRow(t.Context(), "SELECT count(*),count(distinct attempt) FROM github_jobs WHERE run_id=3001").Scan(&n, &attempts); err != nil || n != 2 || attempts != 2 {
		t.Fatal(n, attempts, err)
	}
}

func TestRollbackBeforeAcknowledgement(t *testing.T) {
	a, remote := newTestApp(t)
	ctx := t.Context()
	set := enableTestSet(t, a)
	failure := errors.New("simulated reservation failure")
	slot, err := NewDiscoverySlot(a.db, "slot", []int64{set.ID}, func(context.Context, pgx.Tx, Set, int64) (bool, error) { return false, failure })
	if err != nil {
		t.Fatal(err)
	}
	a.grants = slot
	s := &scriptedSession{messages: []*scaleset.RunnerScaleSetMessage{message(t, "available")}}
	remote.next = s
	if err := a.listenOnce(ctx, set); !errors.Is(err, failure) || len(s.acks) != 0 || !s.closed {
		t.Fatal(err, s)
	}
	var count int
	if err := a.db.QueryRow(ctx, "SELECT count(*) FROM github_requests").Scan(&count); err != nil || count != 0 {
		t.Fatal(count, err)
	}
}

func TestStatSnapshotSurvivesIdlePoll(t *testing.T) {
	a, remote := newTestApp(t)
	ctx := t.Context()
	set := enableTestSet(t, a)
	s := &scriptedSession{messages: []*scaleset.RunnerScaleSetMessage{
		{MessageID: 3, Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 500, TotalRunningJobs: 75}}, nil,
	}}
	remote.next = s
	if err := a.listenOnce(ctx, set); !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	var assigned, running int
	if err := a.db.QueryRow(ctx, "SELECT assigned,running FROM scale_sets WHERE id=$1", set.ID).Scan(&assigned, &running); err != nil || assigned != 500 || running != 75 {
		t.Fatal(assigned, running, err)
	}
}
