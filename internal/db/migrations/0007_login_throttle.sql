-- Login throttle shared by all instances (M7): one row per failed attempt
-- and key (client IP or user), evaluated as a sliding window. Rows older
-- than the window are deleted by the session cleanup loop.
CREATE TABLE login_failures (
    key text NOT NULL,
    at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX login_failures_key_at_idx ON login_failures (key, at);
