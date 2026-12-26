#!/bin/sh
# Rehearses live.py on a local Dovecot with Gmail's folders and some other mail in it, then breaks
# it on purpose (faults.py) and checks that nothing is left behind. Takes several minutes.
# Needs Docker, Go and Python 3. Leaves nothing behind.
#
# The real run, on a Gmail account with 2-Step Verification and an app password:
#   LIVE_ADDRESS=... LIVE_PASSWORD=... python3 -I scripts/gmail-live/live.py <mailrules binary>
# Take both from the secret store, never type them into the command. It handles only emails it
# puts there itself, and compares every folder, email and flag before and after.
set -eu
here=$(cd "$(dirname "$0")" && pwd)
tmp=$(mktemp -d)
box=mailrules-gmail-rehearsal
trap 'docker stop "$box" >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT
(cd "$here/../.." && CGO_ENABLED=0 go build -o "$tmp/mailrules" ./cmd/mailrules)
docker run -d --rm --name "$box" -e USER_PASSWORD=rehearsal -p 127.0.0.1:31143:31143 \
  -v "$here/gmail.conf:/etc/dovecot/conf.d/gmail.conf:ro" dovecot/dovecot:latest >/dev/null
sleep 5
python3 -I "$here/seed.py"
LIVE_ADDRESS=rehearsal@example.com LIVE_PASSWORD=rehearsal python3 -I "$here/live.py" "$tmp/mailrules" rehearse
python3 -I "$here/faults.py" "$tmp/mailrules"
