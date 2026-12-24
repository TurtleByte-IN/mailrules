-- +goose Up
-- The seats an Owner chose while a check waited, as sqlite/0041_seats_kept.sql describes them. The
-- table's policy and grants cover the new column.
ALTER TABLE seat_checks ADD COLUMN kept TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE seat_checks DROP COLUMN kept;
