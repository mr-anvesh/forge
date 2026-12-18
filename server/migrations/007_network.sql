-- Keep the Phase F outbox and all historical quotes, identities and holds.
-- A deficit already assigned by GitHub has no acquisition request of its own.
DROP INDEX one_pilot_run;
ALTER TABLE leases ALTER COLUMN request_id DROP NOT NULL;
ALTER TABLE leases DROP CONSTRAINT leases_set_id_request_id_key;
CREATE UNIQUE INDEX active_request ON leases(set_id,request_id) WHERE removed_at IS NULL;
CREATE INDEX live_runs ON pilot_runs(device_id) WHERE retired_at IS NULL;
ALTER TABLE pilot_runs ADD COLUMN network boolean NOT NULL DEFAULT false;
CREATE UNIQUE INDEX one_pinned_pilot ON pilot_runs ((true)) WHERE retired_at IS NULL AND NOT network;
ALTER TABLE pilot_runs ADD COLUMN authorized_at timestamptz;
UPDATE pilot_runs SET authorized_at=offered_at WHERE offered_at IS NOT NULL;
ALTER TABLE leases ADD COLUMN placement jsonb;
ALTER TABLE device_sessions ADD COLUMN round_trip_ms integer CHECK(round_trip_ms>=0);
ALTER TABLE accounts ADD COLUMN concurrency_limit integer NOT NULL DEFAULT 32 CHECK(concurrency_limit>0);
ALTER TABLE github_requests ADD COLUMN first_seen timestamptz NOT NULL DEFAULT now();
ALTER TABLE github_requests ADD COLUMN available_epoch bigint;
ALTER TABLE github_requests ADD COLUMN available_until timestamptz;
ALTER TABLE scale_sets ADD COLUMN listener_epoch bigint NOT NULL DEFAULT 0;
ALTER TABLE scale_sets ADD COLUMN listener_pid integer;
ALTER TABLE scale_sets ADD COLUMN stats_at timestamptz;
ALTER TABLE scale_sets ADD COLUMN observed_epoch integer;
ALTER TABLE scale_sets ADD COLUMN discover boolean NOT NULL DEFAULT false;
ALTER TABLE scale_sets ADD COLUMN available integer NOT NULL DEFAULT 0 CHECK(available>=0);
ALTER TABLE scale_sets ADD COLUMN wait_reason text;
ALTER TABLE scale_sets ADD COLUMN waiting_since timestamptz;
ALTER TABLE allocator_epoch ADD COLUMN owner_pid integer;

-- Session locks use one bigint key per worker, zero for the allocator.
-- An epoch alone cannot detect a broken connection before the next election.
CREATE FUNCTION owns_worker(worker bigint, owner_pid integer) RETURNS boolean
LANGUAGE sql VOLATILE AS $$
 SELECT EXISTS (SELECT FROM pg_locks WHERE locktype='advisory' AND granted
   AND pid=owner_pid AND objsubid=1 AND classid=(worker >> 32)::oid
   AND objid=(worker & 4294967295)::oid AND mode='ExclusiveLock')
$$;
