package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mr-anvesh/forge/server/internal/protocol"
	"github.com/mr-anvesh/forge/server/internal/testkit"
	"github.com/mr-anvesh/forge/server/migrations"
)

// Integration tests create only a private schema in the opt-in test database.
func TestPostgres(t *testing.T) {
	url := os.Getenv("FORGE_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set FORGE_TEST_DATABASE_URL to enable PostgreSQL tests")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("test_%d", time.Now().UnixNano())
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	}()

	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			if err := migrations.Apply(ctx, pool); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if t.Failed() {
		return
	}
	var versions int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM schema_migrations").Scan(&versions); err != nil || versions < 2 {
		t.Fatal(versions, err)
	}
	sessions := Presence{DB: pool}
	clock := testkit.NewClock(time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC))
	epoch, err := sessions.Open(ctx, "node")
	if err != nil || epoch != 1 {
		t.Fatal(epoch, err)
	}
	heartbeat := protocol.Heartbeat{Ack: protocol.Ack{Welcome: protocol.Welcome{Header: protocol.Header{V: 1, DeviceID: "node", Type: "heartbeat"}, SessionEpoch: epoch}, Seq: 1}, Arch: "arm64", Driver: "fake", Template: "test"}
	check := func(want error) {
		t.Helper()
		if got := sessions.Record(ctx, heartbeat, clock.Now()); !errors.Is(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
	first := clock.Now()
	check(nil)
	clock.Advance(time.Minute)
	check(nil)
	var seen time.Time
	if err := pool.QueryRow(ctx, "SELECT last_seen_at FROM device_sessions").Scan(&seen); err != nil || !seen.Equal(first) {
		t.Fatal("replay changed timestamp", seen, err)
	}
	heartbeat.Template = "changed"
	check(ErrStale)
	heartbeat.Seq = 3
	check(ErrStale)
	heartbeat.Seq = 2
	check(nil)
	next, err := sessions.Open(ctx, "node")
	if err != nil || next != 2 {
		t.Fatal(next, err)
	}
	check(ErrStale)
	if _, err = pool.Exec(ctx, "UPDATE devices SET revoked_at=now()"); err != nil {
		t.Fatal(err)
	}
	if _, err = sessions.Open(ctx, "node"); !errors.Is(err, ErrStale) {
		t.Fatal("revocation ignored", err)
	}
	if _, err = pool.Exec(ctx, "UPDATE schema_migrations SET checksum='different'"); err != nil {
		t.Fatal(err)
	}
	if migrations.Apply(ctx, pool) == nil {
		t.Fatal("migration drift accepted")
	}
}
