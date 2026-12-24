-- +goose Up
-- Seats the billing service agreed to, as sqlite/0039_seats_agreed.sql describes them. The tables'
-- policies and grants cover the new columns.
ALTER TABLE plans ADD COLUMN seats_agreed BIGINT;
ALTER TABLE plans ADD COLUMN seats_agreed_at BIGINT;
ALTER TABLE seat_checks ADD COLUMN freed BIGINT NOT NULL DEFAULT 1;
ALTER TABLE seat_checks ADD COLUMN cover BOOLEAN NOT NULL DEFAULT FALSE;

-- +goose Down
ALTER TABLE seat_checks DROP COLUMN cover;
ALTER TABLE seat_checks DROP COLUMN freed;
ALTER TABLE plans DROP COLUMN seats_agreed_at;
ALTER TABLE plans DROP COLUMN seats_agreed;
