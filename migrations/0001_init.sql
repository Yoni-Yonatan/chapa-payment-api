-- 0001_init.sql - payments and payouts move from JSON files to PostgreSQL.
--
-- Money is ALWAYS an integer number of cents (bigint): never numeric, never a
-- float, so no rounding can ever lose or invent a cent. 20100 = 201.00 ETB.
--
-- These tables replace the old payments.json / payouts.json files. The columns
-- mirror the Go structs (Payment, Payout) one-for-one, and the rules the old
-- in-memory stores enforced are now enforced by the database:
--
--   * a reference is unique  -> PRIMARY KEY (a double send is impossible)
--   * amount > 0             -> CHECK
--   * status is one of three -> CHECK
--
-- "paid is final" is deliberately NOT a constraint here: it is enforced by the
-- UPDATE predicate in the store (UPDATE ... WHERE reference = $1 AND status
-- <> 'paid'), inside a transaction that locks the row with SELECT ... FOR
-- UPDATE. A CHECK cannot express "never leaves paid".

CREATE TABLE IF NOT EXISTS payments (
    -- Our own reference. Sent to Chapa as merchant_reference and used as the
    -- URL path when verifying. PRIMARY KEY gives us the unique index that makes
    -- a duplicate reference a database error, not just a Go check.
    reference       text        NOT NULL,

    -- Chapa's own id. Empty until initialize/charge/verify has answered.
    chapa_reference text        NOT NULL DEFAULT '',

    amount          bigint      NOT NULL,
    currency        text        NOT NULL,
    status          text        NOT NULL DEFAULT 'pending',

    checkout_url    text        NOT NULL DEFAULT '',
    customer_email  text        NOT NULL DEFAULT '',

    -- Direct-charge fields; empty for a hosted checkout payment.
    payment_method  text        NOT NULL DEFAULT '',
    customer_phone  text        NOT NULL DEFAULT '',
    auth_type       text        NOT NULL DEFAULT '',

    -- Written from Go (time.Now().UTC()), not from the database clock, so the
    -- JSON we return is byte-for-byte what the old store produced.
    created_at      timestamptz NOT NULL,
    updated_at      timestamptz NOT NULL,

    CONSTRAINT payments_pkey            PRIMARY KEY (reference),
    CONSTRAINT payments_amount_positive CHECK (amount > 0),
    CONSTRAINT payments_status_valid    CHECK (status IN ('pending', 'paid', 'failed')),
    CONSTRAINT payments_currency_present CHECK (currency <> ''),
    -- Mirrors the Go rule (merchant_reference is capped at 20 characters).
    CONSTRAINT payments_reference_len   CHECK (char_length(reference) <= 20)
);

CREATE TABLE IF NOT EXISTS payouts (
    reference       text        NOT NULL,
    chapa_reference text        NOT NULL DEFAULT '',

    amount          bigint      NOT NULL,
    currency        text        NOT NULL DEFAULT 'ETB',
    status          text        NOT NULL DEFAULT 'pending',

    account_name    text        NOT NULL DEFAULT '',
    account_number  text        NOT NULL DEFAULT '',
    bank_slug       text        NOT NULL DEFAULT '',
    bank_name       text        NOT NULL DEFAULT '',

    -- Chapa's own raw status (SUCCESS, PENDING, REVERSED...), kept for support
    -- and reconciliation. Our own status is what the rest of the code acts on.
    chapa_status    text        NOT NULL DEFAULT '',
    reason          text        NOT NULL DEFAULT '',

    created_at      timestamptz NOT NULL,
    updated_at      timestamptz NOT NULL,

    CONSTRAINT payouts_pkey             PRIMARY KEY (reference),
    CONSTRAINT payouts_amount_positive  CHECK (amount > 0),
    CONSTRAINT payouts_status_valid     CHECK (status IN ('pending', 'paid', 'failed')),
    CONSTRAINT payouts_currency_present CHECK (currency <> ''),
    CONSTRAINT payouts_reference_len    CHECK (char_length(reference) <= 20)
);

-- Support lookups: the Chapa dashboard shows Chapa's id, not ours, so when a
-- customer disputes a payment the search usually starts from chapa_reference.
CREATE INDEX IF NOT EXISTS payments_chapa_reference_idx ON payments (chapa_reference);
CREATE INDEX IF NOT EXISTS payouts_chapa_reference_idx  ON payouts  (chapa_reference);
