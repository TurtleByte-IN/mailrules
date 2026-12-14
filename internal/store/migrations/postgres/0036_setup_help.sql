-- +goose Up
-- The setup-help emails (MAI-321), as sqlite/0036_setup_help.sql describes it.
-- tenants keeps its row security and grants (0023): a new column needs none of its own.
ALTER TABLE tenants ADD COLUMN setup_help_step INTEGER NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE tenants DROP COLUMN setup_help_step;
