---
title: Install
description: Run MailRules with Docker, Docker Compose, Homebrew, a release binary or a systemd service, and upgrade it later.
order: 10
---

MailRules is one program, `mailrules`, with the web UI built in. Every release is published three ways:

- a Docker image, `ghcr.io/turtlebyte-in/mailrules`, for amd64 and arm64, tagged with the version (for example `0.1.0`, without the `v`) and `latest`;
- archives for Linux and macOS on amd64 and arm64, with a `checksums.txt`, on the [Releases page](https://github.com/TurtleByte-IN/mailrules/releases);
- a Homebrew cask in the tap [TurtleByte-IN/homebrew-tap](https://github.com/TurtleByte-IN/homebrew-tap), for macOS and Linux.

Pick one of the methods below. Whichever you choose, MailRules listens on `127.0.0.1:8080`, so open <http://127.0.0.1:8080> on the same machine to continue with [First run](./first-run.md).

## Docker

```bash
docker run -d --name mailrules --restart unless-stopped \
  --read-only --tmpfs /tmp -p 127.0.0.1:8080:8080 \
  -e MAILRULES_COOKIE_SECURE=false -v mailrules-data:/data \
  ghcr.io/turtlebyte-in/mailrules:latest
```

- `latest` is the newest release. To upgrade only when you choose, pin a version tag instead, for example `ghcr.io/turtlebyte-in/mailrules:0.3.0` (the version without the `v`), and change it when you upgrade.
- The image is distroless and runs as a non-root user (uid 65532). Its root filesystem can be read-only: everything MailRules writes goes to `/data`, here the volume `mailrules-data`.
- Inside the container the daemon listens on every interface, and `-p 127.0.0.1:8080:8080` publishes the port to this machine only.
- `MAILRULES_COOKIE_SECURE=false` lets you stay signed in over plain HTTP at `http://127.0.0.1:8080`. Change it to `true` once a TLS reverse proxy is in front; see [Security](./security.md#putting-mailrules-behind-a-reverse-proxy).
- Pass other settings with more `-e NAME=value` options, or with `--env-file`. All of them are in the [settings reference](./settings.md). Model keys can also be entered in the browser instead.
- **Proton Mail does not work from Docker.** Proton Mail Bridge listens on the machine's own address, `127.0.0.1`, and inside a container that address is the container itself, so MailRules cannot reach Bridge there. The same holds for Docker Compose. To sort Proton Mail, use the [Homebrew](#homebrew-macos-and-linux) or [single binary](#single-binary) install on the machine Bridge runs on; see [Proton Mail](./first-run.md#proton-mail).

The image has no shell. To run a `mailrules` command against the running container, use `docker exec`:

```bash
docker exec mailrules /mailrules dry-run
```

## Docker Compose

The compose file is `deploy/docker-compose.yml` in the repository, so you need a checkout:

```bash
git clone https://github.com/TurtleByte-IN/mailrules.git
cd mailrules
```

To run the published image, put this line in `deploy/.env` and start it:

```bash
MAILRULES_IMAGE=ghcr.io/turtlebyte-in/mailrules:latest
```

As with `docker run`, pin a version tag in place of `latest` to upgrade only when you choose.

```bash
docker compose -f deploy/docker-compose.yml up -d
```

To build the image from the checkout instead, leave `MAILRULES_IMAGE` unset and add `--build`. Pass `VERSION` so the build reports the release it was made from (for example `0.1.1`) rather than `dev`:

```bash
VERSION=$(make -s version) docker compose -f deploy/docker-compose.yml up -d --build
```

What the compose file sets up:

- The port is published to `127.0.0.1` only. If port 8080 is taken, put `MAILRULES_PORT=8090` (or any free port) in `deploy/.env`.
- Data lives in the `mailrules-data` volume.
- The container runs with a read-only root filesystem, no capabilities and `no-new-privileges`.
- `MAILRULES_COOKIE_SECURE` defaults to `false`, for the same reason as with `docker run`. Set it to `true` in `deploy/.env` once a TLS reverse proxy is in front.
- As with `docker run`, MailRules in the container cannot reach Proton Mail Bridge on this machine (see [Docker](#docker)).
- It can reach an Ollama server on this machine, at `http://host.docker.internal:11434`. On Linux, Ollama needs one setting for that: see [MailRules in Docker, Ollama on the same computer](./models.md#mailrules-in-docker-ollama-on-the-same-computer).

Put your settings in `deploy/.env`, never in the compose file itself. Compose passes on only the variables listed in the `environment:` section of `deploy/docker-compose.yml`. That is every setting in the [settings reference](./settings.md) except `MAILRULES_LISTEN`: inside the container MailRules must listen on `0.0.0.0:8080` for the published port to work, so change the port on your machine with `MAILRULES_PORT` instead.

The `_FILE` settings (`MAILRULES_MASTER_KEY_FILE`, `MAILRULES_SMTP_PASSWORD_FILE`) name a path inside the container, which has a read-only filesystem, so mount the file there first or MailRules will not start. The compose file has a commented `secrets:` example that mounts a key file at `/run/secrets/master_key`.

Run commands with `exec`:

```bash
docker compose -f deploy/docker-compose.yml exec mailrules /mailrules dry-run
```

## Homebrew (macOS and Linux)

```bash
brew install --cask turtlebyte-in/tap/mailrules
mailrules serve
```

After v0.5.0, the macOS program is signed by its maker (Developer ID "Tilak Kumar", team `DS9S458A25`) and notarized by Apple, so macOS opens it without a warning. The first time it runs, macOS asks Apple about it, so the Mac must be online.

`mailrules serve` runs in the foreground; stop it with Ctrl-C. It keeps its data in `./data`, relative to the directory you start it from, so start it from the same directory every time, or set a fixed data directory (see [Choosing a data directory](#choosing-a-data-directory)):

```bash
MAILRULES_DATA_DIR="$HOME/.local/share/mailrules" mailrules serve
```

Homebrew does not set MailRules up as a background service. Run it in a terminal, or under a service manager of your choice.

## Single binary

Download the archive for your system and `checksums.txt` from the [Releases page](https://github.com/TurtleByte-IN/mailrules/releases). Archives are named `mailrules_<version>_<os>_<arch>.tar.gz`, where `<os>` is `linux` or `darwin` (macOS) and `<arch>` is `amd64` or `arm64`. These commands find the latest release and the archive for the machine you run them on:

```bash
VERSION=$(curl -fsSLI -o /dev/null -w '%{url_effective}' https://github.com/TurtleByte-IN/mailrules/releases/latest | sed 's|.*/tag/v||')
OS=$(uname -s | tr '[:upper:]' '[:lower:]')
ARCH=$(uname -m | sed -e 's/x86_64/amd64/' -e 's/aarch64/arm64/')
ARCHIVE="mailrules_${VERSION}_${OS}_${ARCH}.tar.gz"
URL="https://github.com/TurtleByte-IN/mailrules/releases/download/v${VERSION}"
curl -fLO "$URL/$ARCHIVE"
curl -fLO "$URL/checksums.txt"
sha256sum --ignore-missing -c checksums.txt
tar xzf "$ARCHIVE"
./mailrules serve
```

To install an older release instead, set `VERSION` to it without the `v` (for example `VERSION=0.2.0`) and skip the first line.

On macOS, check the archive with `shasum -a 256 --ignore-missing -c checksums.txt` instead. The check must print `OK` for the archive you downloaded; if it does not, do not run the binary.

The archive holds the `mailrules` binary with the web UI built in, `LICENSE`, `README.md` and the systemd unit `deploy/mailrules.service`.

On macOS, releases after v0.5.0 are signed and notarized by Apple, and open as they are. v0.5.0 and older are not signed: macOS refuses to open one that was downloaded with a browser until you remove its quarantine attribute:

```bash
xattr -d com.apple.quarantine mailrules
```

As with Homebrew, the data directory is `./data` unless you set `MAILRULES_DATA_DIR`. `mailrules version` prints the version.

## Build from source

You need Go 1.27 or newer and Node.js 24 (for the web UI).

```bash
git clone https://github.com/TurtleByte-IN/mailrules.git
cd mailrules
make build
./bin/mailrules serve
```

`make build` builds the web UI and embeds it in `bin/mailrules`.

## Run as a systemd service (Linux)

`deploy/mailrules.service` is a hardened systemd unit. It runs MailRules as its own system user, keeps its data in `/var/lib/mailrules`, and listens on `127.0.0.1:8080`. From an unpacked release archive:

```bash
sudo useradd --system --home-dir /var/lib/mailrules --shell /usr/sbin/nologin mailrules
sudo install -m 0755 mailrules /usr/local/bin/mailrules
sudo install -m 0644 deploy/mailrules.service /etc/systemd/system/mailrules.service
sudo systemctl daemon-reload && sudo systemctl enable --now mailrules
```

From a source checkout, install `bin/mailrules` instead of `mailrules`.

Put settings in `/etc/mailrules/env`, one `NAME=value` per line, owned by root with mode `0600`, then `sudo systemctl restart mailrules`. The logs are in the journal: `journalctl -u mailrules`.

To run a `mailrules` command against the service's data, run it as the service user with the same data directory:

```bash
sudo -u mailrules MAILRULES_DATA_DIR=/var/lib/mailrules /usr/local/bin/mailrules dry-run
```

If `/etc/mailrules/env` sets `MAILRULES_MASTER_KEY_FILE`, pass that too to commands that read stored passwords, such as `mailrules accounts test`.

The service is reachable from the server itself only. To open the UI from your own computer, use an SSH tunnel (`ssh -L 8080:127.0.0.1:8080 your-server`, then open <http://127.0.0.1:8080>), or put a reverse proxy with TLS in front as described in [Security](./security.md#putting-mailrules-behind-a-reverse-proxy).

## Choosing a data directory

The data directory holds the database and the master key that encrypts your mailbox passwords and model keys. See [Backup and the master key](./backup.md) for what is in it.

| How you run it | Data directory |
| --- | --- |
| Docker and Docker Compose | `/data` in the container, the `mailrules-data` volume |
| systemd unit | `/var/lib/mailrules` |
| Homebrew, release binary, source build | `./data`, relative to the directory you start it from |

Set `MAILRULES_DATA_DIR` (or `--data-dir`) to choose another one. Use an absolute path when you run the binary yourself, so it does not depend on the directory you start from. The directory is created with mode `0700` if it does not exist. Keep it on a local disk: the database is SQLite in WAL mode, which does not work reliably on network file systems.

The Settings screen shows the data directory in use, in the Self-hosting card.

## The hosted build's database (Postgres)

Self-hosting keeps the SQLite database in the data directory and needs none of this. The hosted service keeps every team in one Postgres database (16 or later) instead, with row-level security: each query runs for one team, and the database itself returns no other team's rows. It uses three logins, so that the program serving the web app owns no table and cannot change the schema:

| Login | Member of | Used by |
| --- | --- | --- |
| the owner | none; it needs `CREATEROLE` | `mailrules migrate` only. It owns the tables and creates the group roles `mailrules_app`, `mailrules_worker` and `mailrules_definer` the first time. |
| the app login | `mailrules_app` | `mailrules serve`, through `MAILRULES_DATABASE_URL` |
| the worker login | `mailrules_worker` | the mailbox workers in `mailrules serve`, through `MAILRULES_WORKER_DATABASE_URL`. It cannot read password hashes or sessions. Leave the URL empty to use the app login. |

Set it up once, as a database superuser:

```sql
CREATE ROLE mailrules_owner LOGIN CREATEROLE PASSWORD '…';
CREATE DATABASE mailrules OWNER mailrules_owner;
```

Then create the schema as the owner, and the two logins once the group roles exist:

```bash
MAILRULES_MIGRATE_DATABASE_URL='postgres://mailrules_owner:…@db:5432/mailrules?sslmode=require' mailrules migrate
```

```sql
CREATE ROLE mailrules_web LOGIN PASSWORD '…' IN ROLE mailrules_app;
CREATE ROLE mailrules_mailboxes LOGIN PASSWORD '…' IN ROLE mailrules_worker;
```

Start `mailrules serve` with `MAILRULES_DATABASE_URL` and `MAILRULES_WORKER_DATABASE_URL` set to those two logins, and the master key in `MAILRULES_MASTER_KEY`, the same for every copy of the program, so that no copy generates a key of its own. On an upgrade, run `mailrules migrate` with the new version before starting it: on Postgres, `mailrules serve` never changes the schema, and it stops with a message while the schema is not the one it was built for. See [Settings](./settings.md#database-hosted-build) for the three variables.

While `mailrules migrate` runs, copies of the previous version that are already running keep working: they compare the schema only when they start. Their queries on a table being changed wait until the migration is done. From then on a copy of the previous version that stops cannot start again, so replace all of them soon after migrating. An email the previous version gives up on after the migration to 37 has no **Sort again** and waits for an answer.

Four database functions work across teams, such as the one that finds the team an email address belongs to at sign-in. Schema version 38 closes them to everyone but `mailrules_app` and `mailrules_worker`. Before that, every login that could connect to the database could call them, unless a superuser had run the migrations. Version 38 does not take back a right to call them that someone gave another login directly: `\df+ mailrules_*` in `psql` lists who has one.

### Going back: the order of the steps

No `mailrules` command undoes a migration, and a version does not start on a database from a newer one. To go back to an earlier version, do this, in this order:

1. While the newer version still serves, settle [the removals of members](#going-back-while-a-members-removal-is-unsettled) that are under way. The version you go back to may not be able to.
2. Stop every copy of the newer version, and look once more for such removals.
3. Take the schema back, one version at a time, from the one the database is at to the one the earlier version was built for: [from 44](#going-back-from-schema-version-44), [from 43](#going-back-from-schema-version-43), [from 42](#going-back-from-schema-version-42), [from 41](#going-back-from-schema-version-41), [from 40](#going-back-from-schema-version-40), [from 39](#going-back-from-schema-version-39), [from 38](#going-back-from-schema-version-38), [from 37](#going-back-from-schema-version-37). One backup before the first of them is enough. Leave out this step when the two versions have the same schema.
4. Start the earlier version. If the schema is still too new for it, it stops with a message that names both versions.

TurtleByte's hosted build 0.2.23 was built for schema 41. Back to it from a database at 44 there are three steps on the schema, from 44, from 43 and from 42. The hosted build 0.2.20 was built for schema 39: back to it there are five, from 44, from 43, from 42, from 41 and from 40.

Keep every copy of the newer version stopped from step 2 on. Where every start migrates first, as in the hosted service, one that starts again brings the newer schema back.

### Going back while a member's removal is unsettled

A newer version finishes a removal, or an account deletion, that the sign-in service did not confirm. Until it has, it keeps a mark in the `settings` table (a key that begins with `leaving.`) that versions before it cannot read. The marks came without a migration: the version just before them has the same schema, 39, so it starts and says nothing. For a team with such a mark it then fails to remove a member, to change a role, to let a member delete their account, and to send the emails about the plan's end, whose later deletions wait too. Signing in, invitations and sorting go on, and so do other teams. It stays that way until the mark is cleared or the newer version is back. A self-hosted MailRules has no sign-in service and never has a mark.

**TurtleByte's hosted build, going back to 0.2.20.** That version reads the marks, but the marks must be settled before you go back to it too: do steps 1 to 3 below, and do not clear marks as in step 4. Its job that tidies up after deleted accounts does not look at the marks. When the person a team's organisation was made for has deleted their account and nobody else is in it at the sign-in service, that job deletes the organisation about 70 minutes after the start, though another person's removal still needs it as proof. That removal then never settles. If you have to go back with marks left, version 0.2.20 settles them itself as soon as the sign-in service answers; if it has not within the hour, stop it, run `mailrules migrate` with the newer version and start that again. An organisation whose external id the newer version changed (it begins with `was:`) is safe both ways: 0.2.20 leaves it alone, and the newer version deletes it later, when it is due.

1. While the newer version serves, see whether there are marks. This changes nothing. Run it as a login that bypasses row security, such as the one for the backup [below](#going-back-from-schema-version-39); any other gets an error, not an empty list:

   ```sql
   BEGIN READ ONLY;
   SET LOCAL row_security = off;
   SELECT s.tenant_id, split_part(s.key, '.', 2) AS user_id, u.email, u.role,
          split_part(s.value, ' ', 2) = split_part(s.key, '.', 2) AS own_account
   FROM settings s LEFT JOIN users u ON u.id::text = split_part(s.key, '.', 2)
   WHERE s.key LIKE 'leaving.%' ORDER BY 1, 2;
   COMMIT;
   ```

2. If it lists someone, leave the newer version running and ask again after a few minutes. It settles a removal within about 6 minutes once the sign-in service answers, and one that is just under way ends by itself.
3. Stop every copy of the newer version and ask once more, since a removal may have begun meanwhile. With no rows the marks are settled: take the schema back if the version you go back to needs that, as [above](#going-back-the-order-of-the-steps), and start it. If it lists someone, start the newer version again and go back to step 2.
4. If there are still rows, you cannot wait, and the version you go back to cannot read the marks, keep the list and clear the marks as the owner of the tables, with every copy still stopped. Run `psql "$MAILRULES_MIGRATE_DATABASE_URL" -v ON_ERROR_STOP=1 -f clear-leaving.sql`:

   ```sql
   BEGIN;
   SET LOCAL lock_timeout = '10s';
   ALTER TABLE settings NO FORCE ROW LEVEL SECURITY;
   DELETE FROM settings WHERE key LIKE 'leaving.%' RETURNING tenant_id, key;
   ALTER TABLE settings FORCE ROW LEVEL SECURITY;
   COMMIT;
   ```

5. Take the schema back if needed and start the previous version, then look up each person on the list at the sign-in service. A cleared mark makes them a member in full again here, with their role, though the service may have let go of them. If it still has them in the team, nothing is left to do. If it has not, have an Owner of the team remove them on Members: that works though they are gone at the service. Someone who was alone in their team has nobody to do that; the sign-in service's own deletion notice finishes theirs, if it comes after the mark is cleared.

### Going back from schema version 44

The version before schema 44 does not start on a database at 44 ("it is at version 44, from a newer build than this one (43)"). Stop every copy of the newer version, take a backup as in step 2 of [Going back from schema version 40](#going-back-from-schema-version-40), and run this with `psql` as the owner of the tables, the login in `MAILRULES_MIGRATE_DATABASE_URL`, with `-v ON_ERROR_STOP=1`:

```sql
BEGIN;
SET LOCAL lock_timeout = '10s';
DO $$
BEGIN
  IF (SELECT max(version_id) FROM goose_db_version) <> 44 THEN
    RAISE EXCEPTION 'the schema is not at version 44: nothing was changed';
  END IF;
END
$$;
GRANT CREATE ON SCHEMA public TO mailrules_definer;
SET ROLE mailrules_definer;
CREATE OR REPLACE FUNCTION mailrules_tenants(kind text) RETURNS SETOF bigint
LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path = public, pg_temp AS $$
BEGIN
  CASE kind
    WHEN 'all' THEN RETURN QUERY SELECT id FROM tenants ORDER BY id;
    WHEN 'notices' THEN RETURN QUERY SELECT DISTINCT tenant_id FROM notices WHERE handed_at IS NULL ORDER BY 1;
    WHEN 'moves' THEN RETURN QUERY SELECT DISTINCT tenant_id FROM moves WHERE handed_at IS NULL ORDER BY 1;
    WHEN 'removed' THEN RETURN QUERY SELECT DISTINCT tenant_id FROM removed_mailboxes ORDER BY 1;
    WHEN 'forgotten' THEN RETURN QUERY SELECT DISTINCT tenant_id FROM forgotten ORDER BY 1;
    WHEN 'drafts' THEN RETURN QUERY SELECT DISTINCT tenant_id FROM draft_jobs ORDER BY 1;
    WHEN 'seats' THEN RETURN QUERY SELECT tenant_id FROM seat_checks ORDER BY 1;
    WHEN 'plan_ends' THEN RETURN QUERY SELECT tenant_id FROM plan_ends WHERE next_at IS NOT NULL ORDER BY 1;
    ELSE RAISE EXCEPTION 'mailrules_tenants: unknown kind %', kind;
  END CASE;
END
$$;
RESET ROLE;
REVOKE CREATE ON SCHEMA public FROM mailrules_definer;
DROP INDEX batches_schedule_run;
ALTER TABLE batches DROP COLUMN schedule_run_id;
DROP TABLE cleanup_seen;
DROP TABLE cleanup_schedule_runs;
DROP TABLE cleanup_schedules;
DELETE FROM goose_db_version WHERE version_id = 44;
COMMIT;
```

Then start the previous version, or go on with the next section if it was built for an earlier schema. What is lost: every [Cleanup that runs by itself](./undo-and-activity.md#cleanup-that-runs-by-itself), with the list of its runs and of the emails it was told to leave. No mail moves, and what its runs moved can still be undone under **Cleanup**. The previous version does not know an age in hours: a rule with one matches no mail there. But it moves the mail of a sender you sent to such a rule as soon as it arrives, so remove those sender rules under **Senders** first. To upgrade again, run `mailrules migrate` with the newer version as before; people then set their schedules up again. A self-hosted MailRules on SQLite goes back as from version 39.

### Going back from schema version 43

The version before schema 43 does not start on a database at 43 ("it is at version 43, from a newer build than this one (42)"). A database at 44 goes back to 43 first, as above. Stop every copy of the newer version, take a backup as in step 2 of [Going back from schema version 40](#going-back-from-schema-version-40), and run this with `psql` as the owner of the tables, the login in `MAILRULES_MIGRATE_DATABASE_URL`, with `-v ON_ERROR_STOP=1`:

```sql
BEGIN;
SET LOCAL lock_timeout = '10s';
DO $$
BEGIN
  IF (SELECT max(version_id) FROM goose_db_version) <> 43 THEN
    RAISE EXCEPTION 'the schema is not at version 43: nothing was changed';
  END IF;
END
$$;
ALTER TABLE plan_ends DROP COLUMN claimed_until, DROP COLUMN claim;
DELETE FROM goose_db_version WHERE version_id = 43;
COMMIT;
```

Then start the previous version, or go on with the next section if it was built for an earlier schema. Nothing is lost: the two columns only say which copy of MailRules is ending the plan of a deleted team at this moment. To upgrade again, run `mailrules migrate` with the newer version as before. A self-hosted MailRules on SQLite goes back as from version 39.

### Going back from schema version 42

The version before schema 42 does not start on a database at 42 ("it is at version 42, from a newer build than this one (41)"). A database at 43 goes back to 42 first, as above. This takes the database back to 41, in one transaction, without a restore.

1. While the newer version still serves, settle the removals first, as [above](#going-back-while-a-members-removal-is-unsettled), and see whether plans of deleted teams are still to be ended. This lists them, run as a login that bypasses row security:

   ```sql
   SELECT tenant_id, records FROM plan_ends WHERE next_at IS NOT NULL;
   ```

   If it lists any, read below before you go on. Then stop every copy of the newer version. It cannot work without what step 3 removes.
2. Take a backup, as in step 2 of [Going back from schema version 40](#going-back-from-schema-version-40).
3. Run this with `psql` as the owner of the tables, the login in `MAILRULES_MIGRATE_DATABASE_URL`. Put it in a file and run `psql "$MAILRULES_MIGRATE_DATABASE_URL" -v ON_ERROR_STOP=1 -f back-to-41.sql`:

   ```sql
   BEGIN;
   SET LOCAL lock_timeout = '10s';
   ALTER TABLE plan_ends NO FORCE ROW LEVEL SECURITY;
   DO $$
   BEGIN
     IF (SELECT max(version_id) FROM goose_db_version) <> 42 THEN
       RAISE EXCEPTION 'the schema is not at version 42: nothing was changed';
     END IF;
     IF EXISTS (SELECT FROM plan_ends WHERE next_at IS NOT NULL) THEN
       RAISE EXCEPTION 'plans of deleted teams are still to be ended at the billing service: nothing was changed';
     END IF;
   END
   $$;
   DROP TABLE plan_ends;
   ALTER TABLE tenants DROP COLUMN checkout;
   DELETE FROM goose_db_version WHERE version_id = 42;
   COMMIT;
   ```

4. Start the previous version, or go on with the next section if it was built for an earlier schema.

If step 3 stops with an error, nothing was changed. If it says that plans are still to be ended, those teams were deleted and may still be charged, and the previous version would never cancel them. Start the newer version again and wait until it has. A team stays on that list for three days after its plan ended, while MailRules looks for a late payment. To go back sooner, cancel their subscriptions at the billing service by hand (the list of step 1 names them), then leave the second check out.

What is lost: which teams were deleted, the billing service's numbers of the checkouts opened, and which cancellations MailRules itself had scheduled. Someone whose sign-in was deleted and who comes back after that keeps a plan that still ends with its period; they can subscribe again then. A payment that was under way when a team was deleted is then no longer cancelled if it goes through later. The previous version also does not end the plans of teams deleted while it runs. The function `mailrules_tenants` keeps a line about the removed table, which no earlier version uses.

To upgrade again, run `mailrules migrate` with the newer version as before. A self-hosted MailRules on SQLite goes back as from version 39.

### Going back from schema version 41

The version before schema 41 does not start on a database at 41 ("it is at version 41, from a newer build than this one (40)"), and no `mailrules` command undoes a migration. A database at 42 goes back to 41 first, as above. Stop every copy of the newer version, take a backup as in step 2 of [Going back from schema version 40](#going-back-from-schema-version-40), and run this with `psql` as the owner of the tables, the login in `MAILRULES_MIGRATE_DATABASE_URL`, with `-v ON_ERROR_STOP=1`:

```sql
BEGIN;
SET LOCAL lock_timeout = '10s';
DO $$
BEGIN
  IF (SELECT max(version_id) FROM goose_db_version) <> 41 THEN
    RAISE EXCEPTION 'the schema is not at version 41: nothing was changed';
  END IF;
END
$$;
ALTER TABLE plans DROP COLUMN asked;
DELETE FROM goose_db_version WHERE version_id = 41;
COMMIT;
```

Then start the previous version. What is lost: which smaller plan an Owner asked for that is not reported yet. A mailbox started before the report can then run on past that plan's limit. To upgrade again, run `mailrules migrate` with the newer version as before. A self-hosted MailRules on SQLite goes back as from version 39.

### Going back from schema version 40

The version before schema 40, such as the hosted 0.2.20, does not start on a database at 40 ("it is at version 40, from a newer build than this one (39)"). This takes the database back to 39, in one transaction, without a restore. A database at 41 goes back to 40 first, as above.

1. Settle the removals first, as [above](#going-back-while-a-members-removal-is-unsettled), and stop every copy of the newer version. It cannot work without what step 3 removes.
2. Take a backup as a login that bypasses row security: a superuser, or the owner after a superuser has run `ALTER ROLE mailrules_owner BYPASSRLS;`. Without that right the owner's `pg_dump` stops with "query would be affected by row-level security policy".

   ```bash
   pg_dump -Fc -f mailrules-40.dump 'postgres://postgres:…@db:5432/mailrules?sslmode=require'
   ```

3. Run this with `psql` as the owner of the tables, the login in `MAILRULES_MIGRATE_DATABASE_URL`. Put it in a file and run `psql "$MAILRULES_MIGRATE_DATABASE_URL" -v ON_ERROR_STOP=1 -f back-to-39.sql`. Keep the list it prints:

   ```sql
   BEGIN;
   SET LOCAL lock_timeout = '10s';
   DO $$
   BEGIN
     IF (SELECT max(version_id) FROM goose_db_version) <> 40 THEN
       RAISE EXCEPTION 'the schema is not at version 40: nothing was changed';
     END IF;
   END
   $$;
   ALTER TABLE seat_checks NO FORCE ROW LEVEL SECURITY;
   SELECT tenant_id, kept FROM seat_checks WHERE kept <> '' ORDER BY tenant_id;
   ALTER TABLE seat_checks FORCE ROW LEVEL SECURITY;
   ALTER TABLE seat_checks DROP COLUMN kept;
   DELETE FROM goose_db_version WHERE version_id = 40;
   COMMIT;
   ```

4. Start the previous version, or go on with the next section if it was built for an earlier schema.

If it stops with an error, nothing was changed: with a lock timeout, something still uses the database, so stop it and run the step again. Run a second time it changes nothing and says that the schema is not at version 40.

What is lost: the numbers of seats an Owner chose while a freed seat was still to be given back, when the billing service's answer did not arrive. The list step 3 prints has them, with the subscription (`record`) and the team. The previous version gives the freed seat back all the same, and so lowers such a team to the seats in use, though its Owner may have bought more. Compare those teams at the billing service after a few minutes; an Owner who still wants more seats chooses them again under Plan and billing.

To upgrade again, run `mailrules migrate` with the newer version as before.

A self-hosted MailRules on SQLite goes back as described under [Upgrading](#upgrading), with the backup of the data directory taken before the upgrade. The previous version also starts without that, on the database as it is: a self-hosted MailRules sells no plans, so it never writes to what version 40 added.

### Going back from schema version 39

The version before schema 39 does not start on a database at 39 ("it is at version 39, from a newer build than this one (38)"), and no `mailrules` command undoes a migration. This takes the database back to 38, in one transaction, without a restore. A database at 40 goes back to 39 first, as above.

1. Stop every copy of the newer version. It cannot work without what step 3 removes, and it would write what the previous version misreads.
2. Take a backup as a login that bypasses row security: a superuser, or the owner after a superuser has run `ALTER ROLE mailrules_owner BYPASSRLS;`. Without that right the owner's `pg_dump` stops with "query would be affected by row-level security policy".

   ```bash
   pg_dump -Fc -f mailrules-39.dump 'postgres://postgres:…@db:5432/mailrules?sslmode=require'
   ```

3. Run this with `psql` as the owner of the tables, the login in `MAILRULES_MIGRATE_DATABASE_URL`. Put it in a file and run `psql "$MAILRULES_MIGRATE_DATABASE_URL" -v ON_ERROR_STOP=1 -f back-to-38.sql`:

   ```sql
   BEGIN;
   SET LOCAL lock_timeout = '10s';
   DO $$
   BEGIN
     IF (SELECT max(version_id) FROM goose_db_version) <> 39 THEN
       RAISE EXCEPTION 'the schema is not at version 39: nothing was changed';
     END IF;
   END
   $$;
   ALTER TABLE seat_checks NO FORCE ROW LEVEL SECURITY;
   DELETE FROM seat_checks WHERE freed = 0;
   ALTER TABLE seat_checks FORCE ROW LEVEL SECURITY;
   ALTER TABLE seat_checks DROP COLUMN cover, DROP COLUMN freed;
   ALTER TABLE plans DROP COLUMN seats_agreed_at, DROP COLUMN seats_agreed;
   DELETE FROM goose_db_version WHERE version_id = 39;
   COMMIT;
   ```

4. Start the previous version.

Do not only drop the columns. A row in `seat_checks` with `freed` 0 says that a team may be missing a seat; to the previous version every row says that a seat was freed, so it would lower that team's paid seats to the people it has now and take away seats its Owner bought ahead. The `DELETE` removes those rows. It needs the line before it: the row rules hold for the owner of the tables too, unless that login may bypass them, and the `DELETE` would then find no rows and say nothing.

If it stops with an error, nothing was changed: with a lock timeout, something still uses the database, so stop it and run the step again. Run a second time it changes nothing and says that the schema is not at version 39.

What is lost: the number of seats the billing service last agreed to, until it reports the subscription again, and the reminder that a team may be missing a seat. Compare the paid seats of a team that invited someone while the billing service could not be reached. Seats that were freed are still given back, except for a team whose subscription is paused at that moment: the previous version forgets those, and they stay paid for until the team's next freed seat.

To upgrade again, run `mailrules migrate` with the newer version as before.

A self-hosted MailRules on SQLite goes back as described under [Upgrading](#upgrading): stop MailRules, put back the backup of the data directory taken before the upgrade, and start the previous version. What MailRules did since that backup is lost. The previous version also starts without that, on the database as it is: a self-hosted MailRules sells no plans, so it never writes to what version 39 added.

### Going back from schema version 38

The version before schema 38 does not start on a database at 38 ("it is at version 38, from a newer build than this one (37)"). Version 38 changed only who may call the four functions, and earlier versions work with that, so only the record of it has to go. A running copy compares the schema only when it starts, so the newer version can go on serving meanwhile, which keeps the outage short. A database at 39 goes back to 38 first, as above.

1. While the newer version serves, run this as the owner of the tables, with `psql "$MAILRULES_MIGRATE_DATABASE_URL" -v ON_ERROR_STOP=1 -f back-to-37.sql`:

   ```sql
   BEGIN;
   DO $$
   BEGIN
     IF (SELECT max(version_id) FROM goose_db_version) <> 38 THEN
       RAISE EXCEPTION 'the schema is not at version 38: nothing was changed';
     END IF;
   END
   $$;
   DELETE FROM goose_db_version WHERE version_id = 38;
   COMMIT;
   ```

2. Stop the newer version and start the previous one right after.

If `mailrules migrate` of the newer version runs in between, the database is at 38 again: run the SQL again. That also happens when the newer version restarts, where every start migrates first, as in the hosted service. To rule it out, stop every copy of the newer version before step 1; the app is then down until the previous version has started.

Nothing is lost, and the functions stay as version 38 left them. To upgrade again, run `mailrules migrate` with the newer version as before.

### Going back from schema version 37

The version before schema 37 does not start on a database at 37 ("it is at version 37, from a newer build than this one (36)"), and no `mailrules` command undoes a migration. This takes the database back to 36, in one transaction, without a restore. A database at 38 goes back to 37 first, as above.

1. Stop every copy of the newer version. It cannot work without what the next step removes.
2. Take a backup as a login that bypasses row security: a superuser, or the owner after a superuser has run `ALTER ROLE mailrules_owner BYPASSRLS;`. Without that right the owner's `pg_dump` stops with "query would be affected by row-level security policy".

   ```bash
   pg_dump -Fc -f mailrules-37.dump 'postgres://postgres:…@db:5432/mailrules?sslmode=require'
   ```

3. Run this with `psql` as the owner of the tables, the login in `MAILRULES_MIGRATE_DATABASE_URL`. Put it in a file and run `psql "$MAILRULES_MIGRATE_DATABASE_URL" -v ON_ERROR_STOP=1 -f back-to-36.sql`:

   ```sql
   BEGIN;
   SET LOCAL lock_timeout = '10s';
   DO $$
   BEGIN
     IF (SELECT max(version_id) FROM goose_db_version) <> 37 THEN
       RAISE EXCEPTION 'the schema is not at version 37: nothing was changed';
     END IF;
   END
   $$;
   ALTER TABLE decisions DROP COLUMN model_failed;
   DELETE FROM goose_db_version WHERE version_id = 37;
   COMMIT;
   ```

4. Start the previous version.

If it stops with an error, nothing was changed: with a lock timeout, something still uses the database, so stop it and run the step again. Only the mark that puts an email behind **Sort again** in Needs review is lost. The emails, their decisions and everything else stay, and an email that waits in Needs review can still be answered.

To upgrade again, run `mailrules migrate` with the newer version as before. It marks again the emails whose latest decision says that MailRules gave up because the decision model failed. One that was last sorted again while no model could be asked (none was set, or the month's allowance was used up) is not marked again, and waits for your answer.

## Upgrading

MailRules updates its database by itself the first time a new version starts, so upgrading is: back up, replace the program, restart. Back up the data directory first (see [Backup and the master key](./backup.md)); MailRules has no command to undo a database update, so the backup is how you would go back to the older version.

**Docker.** Pull the new tag, then remove and recreate the container with the same volume:

```bash
docker pull ghcr.io/turtlebyte-in/mailrules:<new-version>
docker stop mailrules && docker rm mailrules
# then the same docker run command as before, with the new tag
```

**Docker Compose with the published image.** Change the tag in `MAILRULES_IMAGE` in `deploy/.env` (or keep `latest`), then:

```bash
docker compose -f deploy/docker-compose.yml pull
docker compose -f deploy/docker-compose.yml up -d
```

**Docker Compose from a checkout.** Update the checkout and rebuild:

```bash
git pull
VERSION=$(make -s version) docker compose -f deploy/docker-compose.yml up -d --build
```

**Homebrew.**

```bash
brew upgrade --cask mailrules
```

Then stop `mailrules serve` and start it again.

**Release binary.** Download and check the new archive as above, replace the old `mailrules` binary, and restart it.

**systemd.** Download and check the new archive, then:

```bash
sudo install -m 0755 mailrules /usr/local/bin/mailrules
sudo systemctl restart mailrules
```

If a new release changes `deploy/mailrules.service`, install the new unit as well and run `sudo systemctl daemon-reload` before the restart.
