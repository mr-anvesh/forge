package github

import (
	"bytes"
	"crypto/sha256"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/mr-anvesh/forge/server/internal/devices"
	"github.com/mr-anvesh/forge/server/internal/store"
)

// The gateway, WebSocket client, SQLite journal, VM worker and ledger are
// real. GitHub and the Multipass executable are local test doubles.
func TestPilotSupervisor(t *testing.T) {
	cli := os.Getenv("FORGE_TEST_AGENT")
	if cli == "" {
		t.Skip("set FORGE_TEST_AGENT to the absolute path of the built Rust CLI")
	}
	arch := "arm64"
	if runtime.GOARCH == "amd64" {
		arch = "x64"
	}
	p, remote := pilotForArch(t, arch)
	hash := sha256.Sum256([]byte(strings.Repeat("z", 64)))
	execSQL(t, p.db, "UPDATE devices SET token_hash=$1", hash[:])
	remote.jit = func(name string) (*scaleset.RunnerScaleSetJitRunnerConfig, error) {
		return &scaleset.RunnerScaleSetJitRunnerConfig{Runner: &scaleset.RunnerReference{ID: 45, Name: name, RunnerScaleSetID: p.set.RemoteID}, EncodedJITConfig: "cHJpdmF0ZQ=="}, nil
	}
	g := &devices.Gateway{Registry: &devices.Registry{DB: p.db, Dispatch: p.Dispatch}, Sessions: store.Presence{DB: p.db}, Now: time.Now}
	srv := httptest.NewServer(g)
	defer srv.Close()
	dir, err := os.MkdirTemp("/tmp", "forge-pilot-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	cmd := exec.CommandContext(t.Context(), "python3", "../../../tests/e2e/pilot.py", cli, srv.URL, dir)
	var log bytes.Buffer
	cmd.Stderr = &log
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		g.Drain()
		if strings.Contains(log.String(), "cHJpdmF0ZQ==") {
			t.Error("credential in agent logs")
		}
		if t.Failed() {
			t.Log(log.String())
		}
	}()
	wait := func(query string) {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			var ok bool
			if err := p.db.QueryRow(t.Context(), query).Scan(&ok); err != nil {
				t.Fatal(err)
			}
			if ok {
				return
			}
			time.Sleep(150 * time.Millisecond)
		}
		t.Fatal("timed out", query)
	}
	wait(`SELECT EXISTS(SELECT 1 FROM device_sessions WHERE session_epoch=2 AND inventory_seq=last_seq AND inventory->>'accepting'='true' AND heartbeat->>'ready'='1')`)
	acquirePilot(t, p, remote, 901)
	wait("SELECT EXISTS(SELECT 1 FROM pilot_runs WHERE started_at IS NOT NULL)")
	data, err := os.ReadFile(filepath.Join(dir, "pool.sqlite3"))
	if err != nil || bytes.Contains(data, []byte("cHJpdmF0ZQ==")) {
		t.Fatal("unexpected journal", err)
	}
	if err = os.WriteFile(filepath.Join(dir, "exited"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	wait("SELECT EXISTS(SELECT 1 FROM leases WHERE removed_at IS NOT NULL)")
	if err = p.reconcileRun(t.Context()); err != nil {
		t.Fatal(err)
	}
	checkSQL(t, p.db, "SELECT count(*)=1 FROM open_holds")
	data, err = os.ReadFile(filepath.Join(dir, "fake.json"))
	if err != nil || bytes.Contains(data, []byte(strings.Repeat("a", 24))) || !bytes.Contains(data, []byte("other")) {
		t.Fatal("cleanup failed", err)
	}
}
