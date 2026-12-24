-- +goose Up
-- kept: the numbers of seats an Owner chose while the check waited, as JSON
-- ([{"record", "interval", "seats"}]), each written before the billing service is asked for it
-- (MAI-408, MAI-424). Its answer may be lost: a subscription that turns out to have one of them is not
-- lowered. record is the plan's then: the choice is of that subscription and no other. A seat freed
-- later empties kept, and is given back all the same.
ALTER TABLE seat_checks ADD COLUMN kept TEXT NOT NULL DEFAULT '';
-- interval_agreed: the interval the billing service last agreed to, as plans.seats_agreed; NULL when
-- plans.interval is newer, '' when another plan than plans.plan was agreed to.
ALTER TABLE plans ADD COLUMN interval_agreed TEXT;

-- +goose Down
ALTER TABLE plans DROP COLUMN interval_agreed;
ALTER TABLE seat_checks DROP COLUMN kept;
