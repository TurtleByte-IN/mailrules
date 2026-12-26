-- +goose Up
-- Plans to end (MAI-412). When an account deletion takes the whole team with it, what the team
-- pays for must end at the billing service too. The transaction that deletes the account writes
-- the wish here, and the daemon has the billing module carry it out until it says it is done,
-- however long that takes. So nothing here goes with the team: the row has no foreign key.
--
-- The row stays for good, with the team's number: a payment that was under way at the deletion
-- may become a subscription days later, and the row says that nobody is there to use it. A team
-- that never opened a checkout has none.
CREATE TABLE plan_ends (
  tenant_id INTEGER PRIMARY KEY,
  made      INTEGER NOT NULL,           -- the tenant's created_at: with it the number names one team for ever
  wish      TEXT NOT NULL,              -- another one each time it is queued: an answer closes only its own
  since     INTEGER NOT NULL,           -- when the team was left, in milliseconds
  gone_at   INTEGER,                    -- since when nobody can come back, in milliseconds; NULL = they still may: stop the next charge only
  came_back BOOLEAN NOT NULL DEFAULT FALSE, -- somebody did: what was stopped is to go on, then the row goes
  records   TEXT NOT NULL DEFAULT '[]', -- JSON array of the billing module's records; empty once done
  state     TEXT NOT NULL DEFAULT '',   -- the billing module's own, as it last gave it
  attempts  INTEGER NOT NULL DEFAULT 0, -- the module's failures in a row
  next_at   INTEGER,                    -- when the module is next asked; NULL = nothing left to do
  failing_since INTEGER,                -- the first of the module's failures since it last succeeded; NULL = none
  report_at INTEGER NOT NULL DEFAULT 0  -- from when an error is to say (again) that it hangs; 0 = none did yet
);
CREATE INDEX plan_ends_next ON plan_ends(next_at);

-- checkout: the billing module's record of the checkouts the tenant opened, which may be paid with
-- no plan reported yet. NULL = it never opened one; '' = not known, for a tenant older than this.
ALTER TABLE tenants ADD COLUMN checkout TEXT;
UPDATE tenants SET checkout = '' WHERE id <> 1;

-- The teams that were left before this and wait for their removal, from the moment they were left.
-- One whose last person deleted their own account let go of its organisation: nobody comes back.
INSERT INTO plan_ends (tenant_id, made, wish, since, gone_at, records, next_at)
SELECT t.id, t.created_at, '', f.at * 1000 + 999, CASE WHEN t.external_id IS NULL THEN f.at * 1000 + 999 END,
  CASE WHEN p.record <> '' THEN json_array(p.record) ELSE '[]' END, CASE WHEN p.record <> '' THEN f.at END
FROM tenants t
JOIN (SELECT u.tenant_id, MAX(o.forgotten_at) AS at FROM forgotten o JOIN users u ON u.id = o.user_id GROUP BY u.tenant_id) f ON f.tenant_id = t.id
LEFT JOIN plans p ON p.tenant_id = t.id
WHERE t.id <> 1 AND NOT EXISTS (SELECT 1 FROM users u WHERE u.tenant_id = t.id AND u.id NOT IN (SELECT user_id FROM forgotten));

-- +goose Down
ALTER TABLE tenants DROP COLUMN checkout;
DROP TABLE plan_ends;
