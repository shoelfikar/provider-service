-- +goose Up
CREATE TABLE method_routes (
    method text NOT NULL,
    provider text NOT NULL,
    -- The first provider with payments switched on takes a new attempt.
    position int NOT NULL,
    payments boolean NOT NULL,
    refunds boolean NOT NULL,
    PRIMARY KEY (method, provider)
);
