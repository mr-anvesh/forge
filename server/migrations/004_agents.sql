-- Enrollment is separate from the fixed simulator credential.
ALTER TABLE devices ADD COLUMN token_hash bytea UNIQUE;
ALTER TABLE devices ADD COLUMN display_name text;
ALTER TABLE device_sessions ADD COLUMN inventory jsonb;

CREATE TABLE device_pairings (
    device_id text PRIMARY KEY,
    user_code text NOT NULL UNIQUE,
    display_name text NOT NULL,
    token_hash bytea NOT NULL UNIQUE,
    expires_at timestamptz NOT NULL
);

-- Read-only to Phase D. Later the allocator writes this projection in the
-- transaction reserving the slot. Deleting an offer requests retirement.
CREATE TABLE device_assignments (
    device_id text NOT NULL REFERENCES devices,
    slot integer NOT NULL CHECK (slot >= 0),
    offer jsonb NOT NULL CHECK (jsonb_typeof(offer) = 'object'),
    PRIMARY KEY (device_id, slot)
);
