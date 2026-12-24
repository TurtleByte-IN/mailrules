-- +goose Up
-- Nothing to do on SQLite, which has no roles and no such functions. On Postgres
-- (postgres/0038) the functions that work across tenants are closed to all but the app. Kept
-- so that both sets list the same versions.
SELECT 1;

-- +goose Down
SELECT 1;
