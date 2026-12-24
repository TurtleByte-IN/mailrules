-- +goose Up
-- Seats the billing service agreed to (MAI-395, MAI-396). A change it accepted is reported later,
-- so plans.seats, the seats last reported, can be behind it.
-- seats_agreed: the seats the subscription had when the billing service last answered a change; NULL
-- when plans.seats is newer. seats_agreed_at: when that was, in milliseconds: only a report of a
-- later moment replaces it.
ALTER TABLE plans ADD COLUMN seats_agreed INTEGER;
ALTER TABLE plans ADD COLUMN seats_agreed_at INTEGER;
-- freed: how many seats were freed, or may have been bought for an invitation not kept, since the
-- check was queued. version goes up for a report too, which must not look like another freed seat.
-- cover: an invitation was kept on the strength of seats_agreed while the billing service did not
-- answer; the worker makes sure the subscription has a seat for everyone.
ALTER TABLE seat_checks ADD COLUMN freed INTEGER NOT NULL DEFAULT 1;
ALTER TABLE seat_checks ADD COLUMN cover BOOLEAN NOT NULL DEFAULT FALSE;

-- +goose Down
ALTER TABLE seat_checks DROP COLUMN cover;
ALTER TABLE seat_checks DROP COLUMN freed;
ALTER TABLE plans DROP COLUMN seats_agreed_at;
ALTER TABLE plans DROP COLUMN seats_agreed;
