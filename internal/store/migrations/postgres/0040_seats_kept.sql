-- +goose Up
-- The seats an Owner chose while a check waited and the interval agreed to, as
-- sqlite/0040_seats_kept.sql describes them. The tables' policies and grants cover the new columns.
ALTER TABLE seat_checks ADD COLUMN kept TEXT NOT NULL DEFAULT '';
ALTER TABLE plans ADD COLUMN interval_agreed TEXT;

-- +goose Down
ALTER TABLE plans DROP COLUMN interval_agreed;
ALTER TABLE seat_checks DROP COLUMN kept;
