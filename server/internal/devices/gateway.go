// Package devices owns the authenticated agent transport.
package devices

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/mr-anvesh/forge/server/internal/protocol"
	"github.com/mr-anvesh/forge/server/internal/store"
)

type Sessions interface {
	Open(context.Context, string) (int32, error)
	Record(context.Context, protocol.Heartbeat, time.Time) error
}

type Gateway struct {
	DeviceID string
	Token    string
	Sessions Sessions
	Registry *Registry
	Now      func() time.Time
	mu       sync.Mutex
	active   sync.WaitGroup
	draining bool
}

// Drain waits for hijacked connections too, which http.Server.Shutdown skips.
// The server cancels the base context first to interrupt blocked reads.
func (g *Gateway) Drain() {
	g.mu.Lock()
	g.draining = true
	g.mu.Unlock()
	g.active.Wait()
}

func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	device := g.DeviceID
	enrolled := false
	if g.Token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+g.Token)) != 1 {
		if g.Registry == nil {
			http.Error(w, "unauthorized", 401)
			return
		}
		var err error
		device, err = g.Registry.identify(r.Context(), bearer(r))
		if err != nil {
			http.Error(w, "unauthorized", 401)
			return
		}
		enrolled = true
	}
	g.mu.Lock()
	if g.draining {
		g.mu.Unlock()
		http.Error(w, "draining", http.StatusServiceUnavailable)
		return
	}
	g.active.Add(1)
	g.mu.Unlock()
	defer g.active.Done()
	up := websocket.Upgrader{HandshakeTimeout: 5 * time.Second}
	conn, err := up.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	conn.SetReadLimit(protocol.MaxBytes)
	ctx := r.Context()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if err := g.exchange(ctx, conn, device, enrolled); err != nil && ctx.Err() == nil {
		code := websocket.ClosePolicyViolation
		if !errors.Is(err, protocol.ErrInvalid) && !errors.Is(err, store.ErrStale) {
			code = websocket.CloseInternalServerErr
			slog.Warn("agent exchange interrupted", "device", device)
		}
		_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, "session rejected"), time.Now().Add(time.Second))
	}
}

func (g *Gateway) exchange(ctx context.Context, c *websocket.Conn, device string, enrolled bool) error {
	var epoch int32
	synced := !enrolled
	var sent time.Time
	var roundTrip *int64
	for {
		if err := c.SetReadDeadline(time.Now().Add(45 * time.Second)); err != nil {
			return err
		}
		kind, b, err := c.ReadMessage()
		if websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway, websocket.CloseNoStatusReceived) {
			return nil
		}
		if err != nil {
			return err
		}
		if kind != websocket.TextMessage {
			return protocol.ErrInvalid
		}
		var header protocol.Header
		if json.Unmarshal(b, &header) != nil || header.DeviceID != device {
			return protocol.ErrInvalid
		}
		if enrolled && epoch > 0 && header.Type == "inventory" {
			reply, err := g.Registry.sync(ctx, device, epoch, b, roundTrip)
			if err != nil {
				return err
			}
			if err = c.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
				return err
			}
			sent = time.Now()
			if err = c.WriteJSON(reply); err != nil {
				return err
			}
			synced = true
			continue
		}
		msg, err := protocol.Decode(b)
		if err != nil {
			return err
		}
		var reply any
		switch m := msg.(type) {
		case *protocol.Header:
			if epoch != 0 || m.DeviceID != device {
				return protocol.ErrInvalid
			}
			epoch, err = g.Sessions.Open(ctx, m.DeviceID)
			if err != nil {
				return err
			}
			reply = protocol.Welcome{Header: protocol.Header{V: 1, Type: "welcome", DeviceID: device}, SessionEpoch: epoch}
		case *protocol.Heartbeat:
			if !synced || epoch == 0 || m.SessionEpoch != epoch || m.DeviceID != device {
				return protocol.ErrInvalid
			}
			// Enrolled agents immediately answer the assignment snapshot with
			// a heartbeat. Measure that round trip, excluding JIT and DB time.
			if enrolled {
				ms := time.Since(sent).Milliseconds()
				roundTrip = &ms
			}
			if err := g.Sessions.Record(ctx, *m, g.Now()); err != nil {
				return err
			}
			if enrolled && g.Registry.InventoryChanged != nil {
				g.Registry.InventoryChanged()
			}
			slog.Info("heartbeat acknowledged", "device", device, "session_epoch", epoch, "seq", m.Seq)
			ack := m.Ack
			ack.Type = "ack"
			reply = ack
			synced = !enrolled
		default:
			return protocol.ErrInvalid
		}
		if err := c.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
			return err
		}
		if err := c.WriteJSON(reply); err != nil {
			return err
		}
	}
}
