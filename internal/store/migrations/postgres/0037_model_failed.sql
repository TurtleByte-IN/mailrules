-- +goose Up
-- Whether a decision is a give-up on the decision model (MAI-366), as
-- sqlite/0037_model_failed.sql describes it. decisions keeps its row security and grants
-- (0023). The owner sets FORCE aside for the update, as in 0033.
ALTER TABLE decisions ADD COLUMN model_failed BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE decisions NO FORCE ROW LEVEL SECURITY;
UPDATE decisions SET model_failed = TRUE WHERE reason LIKE 'Gave up after % retries: decide: the decision model failed: %';
ALTER TABLE decisions FORCE ROW LEVEL SECURITY;

-- +goose Down
ALTER TABLE decisions DROP COLUMN model_failed;
