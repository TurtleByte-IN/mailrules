-- +goose Up
-- One daemon at a time works on a plan to end (MAI-476). Two at once asked the billing module the
-- same, and the answer of the second wrote over what the first had noted there, such as that a
-- cancellation is ours to take back. Whoever asks first claims the row; queueing it again leaves
-- the claim as it is. It lapses, so a daemon that dies holds up the row only for a few minutes.
ALTER TABLE plan_ends ADD COLUMN claim TEXT NOT NULL DEFAULT '';             -- whose it is now, another one each time; '' = nobody's
ALTER TABLE plan_ends ADD COLUMN claimed_until INTEGER NOT NULL DEFAULT 0;   -- the unix second it lapses at

-- +goose Down
ALTER TABLE plan_ends DROP COLUMN claimed_until;
ALTER TABLE plan_ends DROP COLUMN claim;
