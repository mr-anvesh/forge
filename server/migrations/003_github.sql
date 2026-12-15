-- Phase C tracks discovery separately from the eventual VM/lease ledger.
ALTER TABLE repositories ADD COLUMN full_name text;
ALTER TABLE repositories ADD COLUMN access_paused boolean NOT NULL DEFAULT false;
ALTER TABLE scale_sets ADD COLUMN assigned integer NOT NULL DEFAULT 0 CHECK (assigned >= 0);
ALTER TABLE scale_sets ADD COLUMN running integer NOT NULL DEFAULT 0 CHECK (running >= 0);
ALTER TABLE scale_sets ADD COLUMN last_poll_at timestamptz;

CREATE TABLE github_requests (
    set_id bigint NOT NULL REFERENCES scale_sets,
    request_id bigint NOT NULL,
    scale_job_id text NOT NULL,
    run_id bigint NOT NULL,
    state text NOT NULL CHECK (state IN ('available','pending','acquired','declined','assigned','running','completed')),
    grant_key text,
    acquire_result boolean,
    runner_id bigint,
    runner_name text,
    result text,
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY(set_id, request_id)
);
-- Retain an uncertain intent until a subsequent GitHub event resolves it.
CREATE UNIQUE INDEX github_active_grant ON github_requests(grant_key)
    WHERE grant_key IS NOT NULL AND state NOT IN ('completed','declined');
CREATE TABLE github_jobs (
    repository_id bigint NOT NULL REFERENCES repositories,
    run_id bigint NOT NULL,
    attempt integer NOT NULL CHECK (attempt > 0),
    job_id bigint NOT NULL,
    arch text NOT NULL CHECK (arch IN ('arm64','x64')),
    status text NOT NULL,
    conclusion text,
    runner_id bigint,
    runner_name text,
    started_at timestamptz,
    completed_at timestamptz,
    checked_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY(repository_id,run_id,attempt,job_id)
);
CREATE INDEX github_open_jobs ON github_jobs(repository_id, checked_at) WHERE status <> 'completed';
CREATE TABLE github_deliveries (
    delivery_id text PRIMARY KEY,
    event text NOT NULL,
    received_at timestamptz NOT NULL DEFAULT now()
);
