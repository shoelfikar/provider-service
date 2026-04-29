-- +goose Up
CREATE TABLE provider_credentials (
    provider text PRIMARY KEY,
    -- AES-256-GCM of a JSON object with every credential of the provider, after
    -- the nonce. The key is not in the database.
    sealed bytea NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now()
);
