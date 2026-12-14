-- +goose Up
-- The setup-help emails of a hosted build (MAI-321): the last of the three a daemon took
-- for the tenant, 0 for none. A daemon raises it before it sends (store.ClaimSetupHelp), so
-- two daemons never send the same one, and a restart never sends one again.
ALTER TABLE tenants ADD COLUMN setup_help_step INTEGER NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE tenants DROP COLUMN setup_help_step;
