-- No eligibility or credit is conferred by migrating an existing installation.
INSERT INTO accounts(id,name) OVERRIDING SYSTEM VALUE VALUES(0,'Forge issuance');
ALTER TABLE devices ADD COLUMN account_id bigint REFERENCES accounts CHECK(account_id > 0);
ALTER TABLE device_sessions ADD COLUMN inventory_revision bigint NOT NULL DEFAULT 0;
ALTER TABLE device_sessions ADD COLUMN inventory_seq bigint;
ALTER TABLE github_jobs ADD COLUMN rest_confirmed boolean NOT NULL DEFAULT false;
ALTER TABLE budgets ADD COLUMN runtime_seconds integer CHECK(runtime_seconds > 0);
ALTER TABLE budgets ADD COLUMN cap_per_minute bigint CHECK(cap_per_minute > 0);

CREATE TABLE allocator_epoch (
    singleton boolean PRIMARY KEY DEFAULT true CHECK(singleton),
    epoch integer NOT NULL CHECK(epoch > 0)
);
INSERT INTO allocator_epoch(epoch) VALUES(1);

-- A new reference or suite requires a new version. Only operator-approved
-- measurements belong here. The agent cannot set its own price.
CREATE TABLE pricing_versions (
    id text PRIMARY KEY,
    model text NOT NULL,
    suite text NOT NULL,
    reference_ns jsonb NOT NULL CHECK(jsonb_typeof(reference_ns)='object')
);
CREATE TABLE calibrations (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    device_id text NOT NULL REFERENCES devices,
    version text NOT NULL REFERENCES pricing_versions,
    arch text NOT NULL CHECK(arch IN ('x64','arm64')),
    driver text NOT NULL,
    template text NOT NULL,
    vcpu integer NOT NULL CHECK(vcpu=2),
    memory_mib integer NOT NULL CHECK(memory_mib=4096),
    disk_gib integer NOT NULL CHECK(disk_gib=40),
    concurrency integer NOT NULL CHECK(concurrency BETWEEN 1 AND 32),
    median_ns jsonb NOT NULL CHECK(jsonb_typeof(median_ns)='object'),
    measured_at timestamptz NOT NULL,
    valid_until timestamptz NOT NULL CHECK(valid_until>measured_at),
    UNIQUE(device_id,id)
);
ALTER TABLE devices ADD COLUMN calibration_id bigint;
ALTER TABLE devices ADD FOREIGN KEY(id,calibration_id) REFERENCES calibrations(device_id,id);

CREATE TABLE device_slots (
    device_id text REFERENCES devices,
    slot integer CHECK(slot BETWEEN 0 AND 31),
    generation integer NOT NULL DEFAULT 0 CHECK(generation>=0),
    PRIMARY KEY(device_id,slot)
);
-- The request is the acquisition intent, not the REST attempt identity.
CREATE TABLE leases (
    id uuid PRIMARY KEY,
    set_id bigint NOT NULL,
    request_id bigint NOT NULL,
    UNIQUE(set_id,request_id),
    FOREIGN KEY(set_id,request_id) REFERENCES github_requests,
    repository_id bigint NOT NULL REFERENCES repositories,
    device_id text NOT NULL,
    slot integer NOT NULL,
    FOREIGN KEY(device_id,slot) REFERENCES device_slots,
    generation integer NOT NULL CHECK(generation>0),
    UNIQUE(device_id,slot,generation),
    leader_epoch integer NOT NULL CHECK(leader_epoch>0),
    session_epoch integer NOT NULL,
    FOREIGN KEY(device_id,session_epoch) REFERENCES device_sessions,
    inventory_revision bigint NOT NULL CHECK(inventory_revision>0),
    runner_name text NOT NULL UNIQUE,
    reserved_at timestamptz NOT NULL,
    offer_by timestamptz NOT NULL,
    startup_by timestamptz NOT NULL,
    register_by timestamptz NOT NULL,
    runtime_by timestamptz NOT NULL,
    reconcile_by timestamptz NOT NULL,
    CHECK(reserved_at<offer_by AND offer_by<startup_by AND startup_by<register_by
        AND register_by<runtime_by AND runtime_by<reconcile_by),
    removed_at timestamptz
);
CREATE UNIQUE INDEX occupied_slot ON leases(device_id,slot) WHERE removed_at IS NULL;
CREATE INDEX occupied_repo ON leases(repository_id) WHERE removed_at IS NULL;

-- The immutable quote is also the hold. The calibration and its reference
-- are append-only, so the FK freezes the exact component ratios.
CREATE TABLE credit_holds (
    lease_id uuid PRIMARY KEY REFERENCES leases,
    quote_id uuid NOT NULL UNIQUE DEFAULT gen_random_uuid(),
    calibration_id bigint NOT NULL REFERENCES calibrations,
    payer bigint NOT NULL REFERENCES accounts CHECK(payer>0),
    contributor bigint NOT NULL REFERENCES accounts CHECK(contributor>0),
    runtime_seconds integer NOT NULL CHECK(runtime_seconds>0),
    cap_per_minute bigint NOT NULL CHECK(cap_per_minute>0),
    amount bigint NOT NULL CHECK(amount BETWEEN 1 AND 9007199254740991),
    CHECK(amount=ceil(runtime_seconds::numeric*cap_per_minute/60))
);

-- A single row stores both sides, including self-funding. Zero-valued
-- resolutions record the reason for returning a hold without any transfer.
CREATE TABLE ledger_transactions (
    id uuid PRIMARY KEY,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    kind text NOT NULL CHECK(kind IN ('grant','usage','no_start','host_failure','unknown','reversal')),
    debit bigint NOT NULL REFERENCES accounts,
    credit bigint NOT NULL REFERENCES accounts,
    amount bigint NOT NULL CHECK(amount>=0),
    lease_id uuid UNIQUE REFERENCES credit_holds,
    repository_id bigint,
    run_id bigint,
    attempt integer,
    job_id bigint,
    FOREIGN KEY(repository_id,run_id,attempt,job_id) REFERENCES github_jobs,
    UNIQUE(repository_id,run_id,attempt,job_id),
    started_at timestamptz,
    completed_at timestamptz,
    reverses uuid UNIQUE REFERENCES ledger_transactions,
    actor bigint REFERENCES users,
    reason text NOT NULL CHECK(reason<>''),
    CHECK((kind='reversal')=(reverses IS NOT NULL)),
    CHECK((kind IN ('grant','reversal'))=(actor IS NOT NULL)),
    CHECK((kind IN ('grant','reversal'))=(lease_id IS NULL)),
    CHECK((kind='usage' AND num_nonnulls(repository_id,run_id,attempt,job_id,started_at,completed_at)=6
           AND completed_at>=started_at)
       OR (kind<>'usage' AND num_nonnulls(repository_id,run_id,attempt,job_id,started_at,completed_at)=0)),
    CHECK(kind NOT IN ('no_start','host_failure','unknown') OR amount=0),
    CHECK(kind<>'grant' OR (debit=0 AND credit>0 AND amount>0))
);
CREATE INDEX ledger_debit ON ledger_transactions(debit);
CREATE INDEX ledger_credit ON ledger_transactions(credit);
CREATE VIEW postings AS
    SELECT id, debit AS account_id, -amount AS delta FROM ledger_transactions
    UNION ALL
    SELECT id, credit, amount FROM ledger_transactions;

CREATE VIEW open_holds AS
    SELECT h.*,l.repository_id FROM credit_holds h JOIN leases l ON l.id=h.lease_id
    WHERE NOT EXISTS(SELECT 1 FROM ledger_transactions t WHERE t.lease_id=h.lease_id);
CREATE VIEW account_balances AS
    SELECT a.id,
      coalesce((SELECT sum(delta) FROM postings WHERE account_id=a.id),0) AS balance,
      coalesce((SELECT sum(amount) FROM open_holds WHERE payer=a.id),0) AS held,
      coalesce((SELECT sum(amount) FROM open_holds WHERE contributor=a.id),0) AS pending,
      coalesce((SELECT sum(amount) FROM ledger_transactions WHERE kind='usage' AND debit=a.id),0) AS spent,
      coalesce((SELECT sum(amount) FROM ledger_transactions WHERE kind='usage' AND credit=a.id),0) AS earned
    FROM accounts a;
CREATE VIEW repository_spending AS
    SELECT b.repository_id,
      coalesce((SELECT sum(t.amount) FROM ledger_transactions t WHERE t.repository_id=b.repository_id
         AND NOT EXISTS(SELECT 1 FROM ledger_transactions r WHERE r.reverses=t.id)),0) AS spent,
      coalesce((SELECT sum(amount) FROM open_holds WHERE repository_id=b.repository_id),0) AS held
    FROM budgets b;

CREATE FUNCTION reject_history_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'append-only table %', TG_TABLE_NAME;
END $$;
CREATE TRIGGER immutable_prices BEFORE UPDATE OR DELETE ON pricing_versions
    FOR EACH ROW EXECUTE FUNCTION reject_history_change();
CREATE TRIGGER immutable_calibration BEFORE UPDATE OR DELETE ON calibrations
    FOR EACH ROW EXECUTE FUNCTION reject_history_change();
CREATE TRIGGER immutable_hold BEFORE UPDATE OR DELETE ON credit_holds
    FOR EACH ROW EXECUTE FUNCTION reject_history_change();
CREATE TRIGGER immutable_ledger BEFORE UPDATE OR DELETE ON ledger_transactions
    FOR EACH ROW EXECUTE FUNCTION reject_history_change();
