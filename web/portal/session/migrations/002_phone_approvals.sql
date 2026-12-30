-- Private approval mode only. Apply after 001 as the separately held migrator.
-- This migration creates no roles and grants no access.
CREATE TABLE portal.approval_phones (
    phone_id bytea PRIMARY KEY CHECK (octet_length(phone_id) = 32),
    generation text NOT NULL CHECK (length(generation) BETWEEN 32 AND 128),
    expires_at timestamptz NOT NULL,
    removed boolean NOT NULL DEFAULT false,
    revoked boolean NOT NULL DEFAULT false CHECK (NOT revoked OR removed),
    payload bytea NOT NULL CHECK (octet_length(payload) BETWEEN 28 AND 131072)
);

CREATE INDEX approval_phones_pending_removal
    ON portal.approval_phones (generation, phone_id) WHERE removed AND NOT revoked;

CREATE TABLE portal.approval_challenges (
    handle bytea PRIMARY KEY CHECK (octet_length(handle) = 32),
    generation text NOT NULL CHECK (length(generation) BETWEEN 32 AND 128),
    expires_at timestamptz NOT NULL,
    payload bytea NOT NULL CHECK (octet_length(payload) BETWEEN 28 AND 131072)
);
