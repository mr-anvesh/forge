package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mr-anvesh/forge/server/internal/protocol"
)

var ErrStale = errors.New("revoked device, stale session or invalid sequence")

type Presence struct{ DB *pgxpool.Pool }

func (s Presence) Open(ctx context.Context, id string) (int32, error) {
	var epoch int32
	err := s.DB.QueryRow(ctx, `
  WITH next AS (
    INSERT INTO devices(id,session_epoch) VALUES($1,1)
    ON CONFLICT (id) DO UPDATE SET session_epoch=devices.session_epoch+1
    WHERE devices.revoked_at IS NULL
    RETURNING id,session_epoch
  )
  INSERT INTO device_sessions(device_id,session_epoch)
  SELECT id,session_epoch FROM next RETURNING session_epoch`, id).Scan(&epoch)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrStale
	}
	return epoch, err
}

// Record serializes with reconnects. Exact retries are acknowledged without
// extending last_seen_at, so replay cannot make a dead device appear live.
func (s Presence) Record(ctx context.Context, h protocol.Heartbeat, now time.Time) error {
	body, err := json.Marshal(h)
	if err != nil {
		return err
	}
	result, err := s.DB.Exec(ctx, `
  WITH current_device AS (
    SELECT id FROM devices WHERE id=$1 AND session_epoch=$2 AND revoked_at IS NULL FOR UPDATE
  )
  UPDATE device_sessions s SET last_seq=$3, heartbeat=$4::jsonb,
      last_seen_at=CASE WHEN s.last_seq=$3 THEN s.last_seen_at ELSE $5 END
  FROM current_device d
  WHERE s.device_id=d.id AND s.session_epoch=$2
    AND (s.last_seq+1::bigint=$3 OR (s.last_seq=$3 AND s.heartbeat=$4::jsonb))`,
		h.DeviceID, h.SessionEpoch, h.Seq, body, now.UTC())
	if err != nil {
		return err
	}
	if result.RowsAffected() != 1 {
		return ErrStale
	}
	return nil
}
