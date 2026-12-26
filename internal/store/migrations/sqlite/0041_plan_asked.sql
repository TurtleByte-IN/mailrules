-- +goose Up
-- asked: the plans an Owner asked the billing service to move to, as JSON
-- ([{"plan", "seats", "at", "agreed"}]), each written before the mailboxes are counted for it
-- (MAI-407). plans.plan is the one last reported, which can be behind: no mailbox starts past what a
-- plan in here allows. at is in milliseconds. A report of a later moment empties it.
ALTER TABLE plans ADD COLUMN asked TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE plans DROP COLUMN asked;
