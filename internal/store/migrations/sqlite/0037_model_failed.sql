-- +goose Up
-- Whether a decision is MailRules giving up on an email because the decision model could not
-- be asked (MAI-366): what "Sort again" in Needs review covers. Those given up on before
-- this are known by the reason the pipeline wrote.
ALTER TABLE decisions ADD COLUMN model_failed INTEGER NOT NULL DEFAULT 0;
UPDATE decisions SET model_failed = 1 WHERE reason LIKE 'Gave up after % retries: decide: the decision model failed: %';

-- +goose Down
ALTER TABLE decisions DROP COLUMN model_failed;
