-- +goose Up
-- kept: the numbers of seats an Owner chose while the check waited, as JSON
-- ([{"interval", "seats", "freed"}]), each written before the billing service is asked for it
-- (MAI-408, MAI-424). Its answer may be lost: a subscription that turns out to have one of them is not
-- lowered. freed is the check's when it was chosen: a seat freed later is given back all the same.
ALTER TABLE seat_checks ADD COLUMN kept TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE seat_checks DROP COLUMN kept;
