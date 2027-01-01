-- +goose Up
-- Cleanup that runs by itself (MAI-506). A schedule is one person's: every hour, or every day at
-- a time in their time zone, it sorts the mail the chosen rules match in the chosen mailboxes and
-- folders. An id is never used again (AUTOINCREMENT): a schedule's past runs stay on record.
CREATE TABLE cleanup_schedules (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  tenant_id   INTEGER NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
  user_id     INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE, -- whose it is: it reaches only the mailboxes they see
  rule_ids    TEXT NOT NULL,               -- JSON array; only these rules act
  account_ids TEXT NOT NULL,               -- JSON array
  folders     TEXT NOT NULL,               -- JSON array of folder names
  every       TEXT NOT NULL,               -- hour | day
  at          TEXT NOT NULL DEFAULT '',    -- HH:MM in time_zone, for day
  time_zone   TEXT NOT NULL,               -- IANA name
  max_moves   INTEGER NOT NULL,            -- a run that would take more moves nothing and pauses
  status      TEXT NOT NULL,               -- on | paused
  reason      TEXT NOT NULL DEFAULT '',    -- why it paused by itself: limit | rules | dry_run | mailboxes; '' = the person did
  held        INTEGER NOT NULL DEFAULT 0,  -- for limit: how many emails the run would have taken
  fingerprint TEXT NOT NULL,               -- the chosen rules as they were when the person checked the emails
  senders     TEXT NOT NULL DEFAULT '',    -- the "always keep" senders as the last run knew them
  dry_run     BOOLEAN NOT NULL,            -- it was switched on, or has run, in dry-run: leaving dry-run pauses it
  next_at     INTEGER NOT NULL,            -- when it runs next, while on
  created_at  INTEGER NOT NULL
);
CREATE INDEX cleanup_schedules_next ON cleanup_schedules(next_at) WHERE status = 'on';
CREATE INDEX cleanup_schedules_user ON cleanup_schedules(user_id);

-- One run of a schedule. Its emails are in its batches (batches.schedule_run_id).
CREATE TABLE cleanup_schedule_runs (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  tenant_id   INTEGER NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
  schedule_id INTEGER NOT NULL REFERENCES cleanup_schedules(id) ON DELETE CASCADE,
  started_at  INTEGER NOT NULL,
  status      TEXT NOT NULL,               -- running | done | stopped (over the limit) | failed | interrupted (MailRules stopped)
  dry_run     BOOLEAN NOT NULL DEFAULT FALSE,
  matched     INTEGER NOT NULL DEFAULT 0,  -- emails that were due
  undecided   INTEGER NOT NULL DEFAULT 0,  -- emails the AI model could not be asked about
  offline     TEXT NOT NULL DEFAULT '[]'   -- JSON array of the mailboxes that could not be reached
);
CREATE INDEX cleanup_schedule_runs_schedule ON cleanup_schedule_runs(schedule_id, id);

-- What a schedule knows of an email, so that no run reads, or sends to a model, mail it has
-- settled. An email that moves out of the folder leaves its row behind, which the next run
-- deletes, except one never to be taken: it is known again by its Message-ID.
CREATE TABLE cleanup_seen (
  tenant_id   INTEGER NOT NULL,
  schedule_id INTEGER NOT NULL REFERENCES cleanup_schedules(id) ON DELETE CASCADE,
  account_id  INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
  folder      TEXT NOT NULL,
  uidvalidity INTEGER NOT NULL,
  uid         INTEGER NOT NULL,
  message_id  TEXT NOT NULL DEFAULT '',
  state       TEXT NOT NULL,               -- wait (look again at next_at) | due | dry (due, and on record in dry-run) | kept (by an "always keep" sender) | done | never
  next_at     INTEGER NOT NULL DEFAULT 0,
  asked       TEXT NOT NULL DEFAULT '[]',  -- JSON array of the rules that are through with it: the model said no, or they acted
  answer      TEXT NOT NULL DEFAULT '',    -- JSON: the model's yes, used when the email is taken
  PRIMARY KEY (schedule_id, account_id, folder, uidvalidity, uid)
);
CREATE INDEX cleanup_seen_account ON cleanup_seen(account_id);

-- The run a cleanup batch belongs to; NULL = a manual one. No foreign key: a schedule can be
-- deleted and its batches stay, and can still be undone.
ALTER TABLE batches ADD COLUMN schedule_run_id INTEGER;
CREATE INDEX batches_schedule_run ON batches(schedule_run_id) WHERE schedule_run_id IS NOT NULL;

-- +goose Down
DROP INDEX batches_schedule_run;
ALTER TABLE batches DROP COLUMN schedule_run_id;
DROP TABLE cleanup_seen;
DROP TABLE cleanup_schedule_runs;
DROP TABLE cleanup_schedules;
