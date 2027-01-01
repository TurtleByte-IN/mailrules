-- +goose Up
-- One daemon at a time works on a plan to end (MAI-476), as sqlite/0043_plan_end_claims.sql
-- describes it. The table's grants and policies cover the new columns.
ALTER TABLE plan_ends ADD COLUMN claim TEXT NOT NULL DEFAULT '';
ALTER TABLE plan_ends ADD COLUMN claimed_until BIGINT NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE plan_ends DROP COLUMN claimed_until;
ALTER TABLE plan_ends DROP COLUMN claim;
