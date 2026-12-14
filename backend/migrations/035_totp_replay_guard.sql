-- TOTP replay protection (RFC 6238 §5.2): the last accepted time step per
-- admin. A code is only accepted for a step strictly greater than this, so
-- one observed code cannot mint a second session or satisfy a later step-up.
-- The migration runner re-executes every file on startup.

ALTER TABLE admins ADD COLUMN IF NOT EXISTS totp_last_used_step BIGINT;
