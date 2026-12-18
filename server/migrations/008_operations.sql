-- Existing quotes retain measured-v1. New quotes pin the model and cutoff
-- before GitHub selects a job. No historical ledger rows are rewritten.
ALTER TABLE credit_holds ADD COLUMN policy text NOT NULL DEFAULT 'measured-v1';
ALTER TABLE credit_holds ADD COLUMN history_cutoff timestamptz;
ALTER TABLE github_jobs ADD COLUMN workflow_name text;
ALTER TABLE github_jobs ADD COLUMN job_name text;
ALTER TABLE github_jobs ADD COLUMN head_sha text;
ALTER TABLE devices ADD COLUMN draining boolean NOT NULL DEFAULT false;
ALTER TABLE leases ADD COLUMN startup_path text CHECK(startup_path IN ('warm','preparing','cold'));
ALTER TABLE repositories ADD COLUMN reconciliation_seconds integer NOT NULL DEFAULT 3600
    CHECK(reconciliation_seconds BETWEEN 60 AND 604800);

-- A trace is an operator's classification of a specific workflow revision,
-- expanded matrix name and input/cache cohort. A new revision starts cold.
CREATE TABLE workload_traces (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    repository_id bigint NOT NULL REFERENCES repositories,
    workflow_name text NOT NULL, head_sha text NOT NULL, job_name text NOT NULL,
    variant text NOT NULL, inputs text NOT NULL,
    component text NOT NULL CHECK(component IN ('compile','javascript','compression','memory','disk','crypto','general')),
    fraction integer NOT NULL CHECK(fraction BETWEEN 0 AND 100),
    reference_seconds integer NOT NULL CHECK(reference_seconds BETWEEN 1 AND 86400),
    actor bigint NOT NULL REFERENCES users, created_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX workload_lookup ON workload_traces(repository_id,head_sha,created_at DESC);
CREATE TABLE usage_prices (
    lease_id uuid PRIMARY KEY REFERENCES credit_holds,
    trace_id bigint REFERENCES workload_traces,
    environment jsonb NOT NULL,
    calculation jsonb NOT NULL,
    complete boolean NOT NULL
);
CREATE INDEX usage_samples ON usage_prices(trace_id) WHERE complete;
CREATE TRIGGER immutable_trace BEFORE UPDATE OR DELETE ON workload_traces
    FOR EACH ROW EXECUTE FUNCTION reject_history_change();
CREATE TRIGGER immutable_usage BEFORE UPDATE OR DELETE ON usage_prices
    FOR EACH ROW EXECUTE FUNCTION reject_history_change();

-- Audit legacy operator actions as well as dashboard writes. Only project
-- the fields we need. In particular never copy tokens or device inventories.
CREATE TABLE audit_events (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    occurred_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    actor text NOT NULL, action text NOT NULL, subject text NOT NULL,
    before_value jsonb, after_value jsonb
);
CREATE TRIGGER immutable_audit BEFORE UPDATE OR DELETE ON audit_events
    FOR EACH ROW EXECUTE FUNCTION reject_history_change();

CREATE FUNCTION audit_change() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    prior jsonb;
    next_value jsonb;
    who text := coalesce(nullif(current_setting('forge.actor',true),''),'database:'||session_user);
    target text;
    event text := TG_TABLE_NAME||'.'||lower(TG_OP);
BEGIN
    IF TG_TABLE_NAME='devices' THEN
        target := NEW.id;
        IF TG_OP='INSERT' THEN
            IF NEW.token_hash IS NULL THEN RETURN NEW; END IF;
            event := 'device.approved';
        ELSE
            prior := jsonb_build_object('draining',OLD.draining,'revoked',OLD.revoked_at,'account',OLD.account_id,'calibration',OLD.calibration_id);
        END IF;
        next_value := jsonb_build_object('draining',NEW.draining,'revoked',NEW.revoked_at,'account',NEW.account_id,'calibration',NEW.calibration_id);
    ELSIF TG_TABLE_NAME='ledger_transactions' THEN
        IF NEW.kind NOT IN ('grant','reversal') THEN RETURN NEW; END IF;
        who := 'user:'||NEW.actor;
        event := NEW.kind;
        target := NEW.id::text;
        next_value := jsonb_build_object('credit',NEW.credit,'debit',NEW.debit,'amount',NEW.amount,'reverses',NEW.reverses,'reason',NEW.reason);
    ELSE
        prior := to_jsonb(OLD);
        next_value := to_jsonb(NEW);
        target := coalesce(next_value->>'repository_id',prior->>'repository_id',next_value->>'github_id',
                           prior->>'github_id',next_value->>'account_id',prior->>'account_id');
    END IF;
    IF prior IS DISTINCT FROM next_value THEN
        INSERT INTO audit_events(actor,action,subject,before_value,after_value)
        VALUES(who,event,target,prior,next_value);
    END IF;
    RETURN NULL;
END $$;
CREATE TRIGGER audit_membership AFTER INSERT OR UPDATE OR DELETE ON memberships FOR EACH ROW EXECUTE FUNCTION audit_change();
CREATE TRIGGER audit_budget AFTER INSERT OR UPDATE OR DELETE ON budgets FOR EACH ROW EXECUTE FUNCTION audit_change();
CREATE TRIGGER audit_repository AFTER INSERT OR UPDATE ON repositories FOR EACH ROW EXECUTE FUNCTION audit_change();
CREATE TRIGGER audit_device AFTER INSERT OR UPDATE OF draining,revoked_at,calibration_id,account_id ON devices FOR EACH ROW EXECUTE FUNCTION audit_change();
CREATE TRIGGER audit_credit AFTER INSERT ON ledger_transactions FOR EACH ROW EXECUTE FUNCTION audit_change();

-- Record each observed warm-pool deficit once, using server receipt time.
ALTER TABLE device_sessions ADD COLUMN refill_since timestamptz;
ALTER TABLE device_sessions ADD COLUMN refill_count bigint NOT NULL DEFAULT 0;
ALTER TABLE device_sessions ADD COLUMN refill_seconds double precision NOT NULL DEFAULT 0;
CREATE FUNCTION measure_refill() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    target bigint;
BEGIN
    IF NEW.last_seq=OLD.last_seq OR NEW.inventory_seq IS DISTINCT FROM NEW.last_seq THEN RETURN NEW; END IF;
    target := least((NEW.inventory#>>'{limits,warm}')::bigint,
        (NEW.heartbeat->>'capacity')::int-(NEW.heartbeat->>'claimed')::int);
    IF NEW.inventory->>'accepting' IS DISTINCT FROM 'true' OR target<=0 OR NEW.last_seen_at-OLD.last_seen_at>interval '45 seconds' THEN
        NEW.refill_since := NULL;
    ELSIF (NEW.heartbeat->>'ready')::int<target THEN
        NEW.refill_since := coalesce(OLD.refill_since,NEW.last_seen_at);
    ELSIF OLD.refill_since IS NOT NULL THEN
        NEW.refill_count := OLD.refill_count+1;
        NEW.refill_seconds := OLD.refill_seconds+greatest(0,extract(epoch FROM NEW.last_seen_at-OLD.refill_since));
        NEW.refill_since := NULL;
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER track_refill BEFORE UPDATE OF heartbeat ON device_sessions FOR EACH ROW EXECUTE FUNCTION measure_refill();

-- Transient failure codes only. Keep out of inventory, ledger and backups.
CREATE UNLOGGED TABLE runner_diagnostics (
    device_id text PRIMARY KEY REFERENCES devices,
    code text NOT NULL CHECK(code IN ('inventory','clone','boot','health_check','cleanup','runner_probe','runner_launch')),
    recorded_at timestamptz NOT NULL DEFAULT now()
);
