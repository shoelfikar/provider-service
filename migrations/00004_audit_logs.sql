-- +goose Up
-- Who changed method_routes and provider_credentials. Rows are only added.
CREATE TABLE audit_logs (
    -- Version 7, so the newest row has the highest ID.
    id uuid PRIMARY KEY,
    -- now() is when the transaction started, and it may have waited since then.
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    -- A provider.v1.AuditLog as JSON, without the ID and the time. It names
    -- credentials, but has no value of them.
    entry jsonb NOT NULL
);
