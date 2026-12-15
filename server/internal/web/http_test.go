package web

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/mr-anvesh/forge/server/internal/config"
	"github.com/mr-anvesh/forge/server/internal/devices"
	"github.com/mr-anvesh/forge/server/internal/protocol"
)

func TestRoutes(t *testing.T) {
	handler := Routes(func(context.Context) error { return errors.New("private details") }, &devices.Gateway{Token: "test"})
	for path, code := range map[string]int{"/livez": 200, "/readyz": 503, "/v1/agent": 401, "/github/": 404, "/github/webhooks": 404, "/other": 404} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != code {
			t.Fatalf("%s: %d", path, rec.Code)
		}
	}
}

type fakeStore struct{}

func (fakeStore) Open(context.Context, string) (int32, error)                 { return 5, nil }
func (fakeStore) Record(context.Context, protocol.Heartbeat, time.Time) error { return nil }

func TestShutdownDrainsWebSocket(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	gateway := &devices.Gateway{DeviceID: "sim", Token: "test", Sessions: fakeStore{}, Now: time.Now}
	go func() {
		done <- ServeListener(ctx, ln, config.Config{}, func(context.Context) error { return nil }, gateway)
	}()
	dial := func() *websocket.Conn {
		t.Helper()
		c, _, err := websocket.DefaultDialer.Dial("ws://"+ln.Addr().String()+"/v1/agent", http.Header{"Authorization": {"Bearer test"}})
		if err != nil {
			t.Fatal(err)
		}
		c.SetReadDeadline(time.Now().Add(3 * time.Second))
		return c
	}
	bad := dial()
	if err := bad.WriteJSON(protocol.Header{V: 2, DeviceID: "sim", Type: "hello"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := bad.ReadMessage(); !websocket.IsCloseError(err, websocket.ClosePolicyViolation) {
		t.Fatal("version not rejected", err)
	}
	bad.Close()
	c := dial()
	defer c.Close()
	if err := c.WriteJSON(protocol.Header{V: 1, DeviceID: "sim", Type: "hello"}); err != nil {
		t.Fatal(err)
	}
	var welcome protocol.Welcome
	if err := c.ReadJSON(&welcome); err != nil || welcome.SessionEpoch != 5 {
		t.Fatal(welcome, err)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("blocked on live websocket")
	}
	if _, _, err := c.ReadMessage(); err == nil {
		t.Fatal("websocket still open")
	}
}
