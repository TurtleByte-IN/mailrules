-- +goose Up
-- Plans to end (MAI-412). When an account deletion takes the whole team with it, what the team
-- pays for must end at the billing service too. The transaction that deletes the account writes
-- the wish here, and the daemon has the billing module carry it out until it says it is done,
-- however long that takes. So nothing here goes with the team: the row has no foreign key.
--
-- The row stays for good, with the team's number: a payment that was under way at the deletion
-- may become a subscription days later, and the row says that nobody is there to use it.
CREATE TABLE plan_ends (
  tenant_id     INTEGER PRIMARY KEY,
  at_period_end BOOLEAN NOT NULL,           -- the people may still come back: stop the next charge only
  since         INTEGER NOT NULL,           -- when the team was left: no charge after it is wanted
  records       TEXT NOT NULL DEFAULT '[]', -- JSON array of the billing module's plan records; empty once done
  state         TEXT NOT NULL DEFAULT '',   -- the billing module's own, as it last returned it
  version       INTEGER NOT NULL DEFAULT 0, -- goes up each time it is queued again
  attempts      INTEGER NOT NULL DEFAULT 0, -- the module's failures in a row
  next_at       INTEGER                     -- when the module is next asked; NULL = nothing left to do
);
CREATE INDEX plan_ends_next ON plan_ends(next_at);

-- +goose Down
DROP TABLE plan_ends;
