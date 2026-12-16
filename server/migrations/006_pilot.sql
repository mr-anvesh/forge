-- One single-slot pilot across server restarts. The durable offer may be
-- delivered repeatedly. Only metadata about the one-shot launch is stored.
CREATE TABLE pilot_runs (
    lease_id uuid PRIMARY KEY REFERENCES credit_holds,
    device_id text NOT NULL REFERENCES devices,
    command_id uuid NOT NULL UNIQUE DEFAULT gen_random_uuid(),
    offer jsonb CHECK (jsonb_typeof(offer)='object'),
    offered_at timestamptz,
    vm text,
    claimed_at timestamptz,
    launch_intent_at timestamptz,
    runner_id bigint CHECK (runner_id>0),
    delivery_at timestamptz,
    started_at timestamptz,
    withdrawn_at timestamptz,
    withdrawal_seen_at timestamptz,
    retired_at timestamptz,
    UNIQUE(device_id,vm),
    CHECK ((offer IS NULL)=(offered_at IS NULL)),
    CHECK (launch_intent_at IS NULL OR (vm IS NOT NULL AND offered_at IS NOT NULL)),
    CHECK (delivery_at IS NULL OR (launch_intent_at IS NOT NULL AND runner_id IS NOT NULL))
);
CREATE UNIQUE INDEX one_pilot_run ON pilot_runs ((true)) WHERE retired_at IS NULL;
