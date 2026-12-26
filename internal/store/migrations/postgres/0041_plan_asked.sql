-- +goose Up
-- The plans an Owner asked for, as sqlite/0041_plan_asked.sql describes them. The table's policy and
-- grants cover the new column.
ALTER TABLE plans ADD COLUMN asked TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE plans DROP COLUMN asked;
