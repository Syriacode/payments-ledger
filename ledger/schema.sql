-- The ledger's tables. Migrate() runs this at startup, so every statement
-- must be safe to run again.

CREATE TABLE IF NOT EXISTS accounts (
    id             BIGSERIAL PRIMARY KEY,
    name           TEXT NOT NULL UNIQUE,
    allow_negative BOOLEAN NOT NULL DEFAULT false,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS transfers (
    id              BIGSERIAL PRIMARY KEY,
    -- UNIQUE: one key can make only one transfer, even when requests race.
    idempotency_key TEXT NOT NULL UNIQUE,
    -- Fingerprint of the request, to spot a key reused for a different payment.
    request_hash    TEXT NOT NULL,
    from_account    BIGINT NOT NULL REFERENCES accounts (id),
    to_account      BIGINT NOT NULL REFERENCES accounts (id),
    amount          BIGINT NOT NULL CHECK (amount > 0),
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS entries (
    id          BIGSERIAL PRIMARY KEY,
    transfer_id BIGINT NOT NULL REFERENCES transfers (id),
    account_id  BIGINT NOT NULL REFERENCES accounts (id),
    amount      BIGINT NOT NULL CHECK (amount <> 0),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- A balance is the sum of one account's entries, so look them up by account.
CREATE INDEX IF NOT EXISTS entries_account_id_idx ON entries (account_id);

-- Money coming in from outside is taken from this account, so it may go below zero.
INSERT INTO accounts (name, allow_negative)
VALUES ('external', true)
ON CONFLICT (name) DO NOTHING;
