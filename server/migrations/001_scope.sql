CREATE TABLE users (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    github_id bigint NOT NULL UNIQUE
);
CREATE TABLE accounts (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name text NOT NULL
);
CREATE TABLE memberships (
    account_id bigint REFERENCES accounts,
    user_id bigint REFERENCES users,
    role text NOT NULL CHECK (role IN ('admin', 'member')),
    PRIMARY KEY (account_id, user_id)
);
CREATE TABLE installations (
    github_id bigint PRIMARY KEY,
    suspended_at timestamptz
);
CREATE TABLE repositories (
    github_id bigint PRIMARY KEY,
    installation_id bigint NOT NULL REFERENCES installations,
    account_id bigint NOT NULL REFERENCES accounts,
    concurrency_limit integer NOT NULL CHECK (concurrency_limit > 0)
);
CREATE TABLE budgets (
    repository_id bigint PRIMARY KEY REFERENCES repositories,
    limit_microcredits bigint NOT NULL CHECK (limit_microcredits >= 0)
);
CREATE TABLE scale_sets (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    repository_id bigint NOT NULL REFERENCES repositories,
    arch text NOT NULL CHECK (arch IN ('arm64','x64')),
    github_id bigint NOT NULL,
    retired_at timestamptz
);
CREATE UNIQUE INDEX active_set ON scale_sets (repository_id, arch)
    WHERE retired_at IS NULL;
