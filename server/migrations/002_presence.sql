-- A simulator has no contribution account or schedulable slots.
CREATE TABLE devices (
    id text PRIMARY KEY,
    session_epoch integer NOT NULL DEFAULT 0 CHECK (session_epoch >= 0),
    revoked_at timestamptz
);
CREATE TABLE device_sessions (
    device_id text REFERENCES devices,
    session_epoch integer CHECK (session_epoch > 0),
    started_at timestamptz NOT NULL DEFAULT now(),
    last_seq integer NOT NULL DEFAULT 0 CHECK (last_seq >= 0),
    heartbeat jsonb,
    last_seen_at timestamptz,
    PRIMARY KEY (device_id, session_epoch),
    CHECK ((last_seq = 0 AND last_seen_at IS NULL AND heartbeat IS NULL)
        OR (last_seq > 0 AND last_seen_at IS NOT NULL AND heartbeat IS NOT NULL))
);
