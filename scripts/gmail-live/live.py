"""MAI-157's live test: the Gmail tile on a real mailbox that is not empty.

  LIVE_ADDRESS, LIVE_PASSWORD   the mailbox and its app password (from Doppler; never printed)
  python3 -I live.py <mailrules binary>            Gmail
  python3 -I live.py <mailrules binary> rehearse   a local Dovecot on 127.0.0.1:31143 instead

It touches only emails it put there itself, found by their own Message-ID, and removes them by UID.
It compares every folder, every email and every flag before and after, and stops before anything
is moved unless the dry run was clean. It prints counts, never an email of the mailbox.
"""
import http.cookiejar, imaplib, json, os, re, shutil, ssl, subprocess, sys, tempfile, time, urllib.request, urllib.error, uuid

BIN, REHEARSE = sys.argv[1], len(sys.argv) > 2
USER, PW = os.environ['LIVE_ADDRESS'], os.environ['LIVE_PASSWORD']
PORT = 18157
BASE = f'http://127.0.0.1:{PORT}'
RUN = uuid.uuid4().hex
OURS = '"MailRules Trash"'
imaplib._MAXLINE = 50_000_000
results, mine = [], {}  # mine: key -> (subject, message id)


def ok(what, good, more=''):
    results.append(bool(good))
    print(('ok   ' if good else 'FAIL ') + what + (f' ({more})' if more else ''), flush=True)
    return bool(good)


class Stop(Exception):
    pass


class Api:
    def __init__(self):
        self.jar = http.cookiejar.CookieJar()
        self.o = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(self.jar))

    def __call__(self, method, path, body=None):
        h = {'Content-Type': 'application/json'}
        h.update({'X-CSRF-Token': c.value for c in self.jar if c.name == 'mailrules_csrf'})
        r = urllib.request.Request(BASE + path, method=method, headers=h, data=json.dumps(body).encode() if body is not None else None)
        try:
            with self.o.open(r, timeout=90) as a:
                t = a.read()
                return a.status, json.loads(t) if t else None
        except urllib.error.HTTPError as e:
            t = e.read().decode().replace(PW, '***')
            try:
                return e.code, json.loads(t)
            except ValueError:
                return e.code, t[:300]


def imap():
    if REHEARSE:
        m = imaplib.IMAP4('127.0.0.1', 31143)
        c = ssl.create_default_context()
        c.check_hostname, c.verify_mode = False, ssl.CERT_NONE
        m.starttls(c)
    else:
        m = imaplib.IMAP4_SSL('imap.gmail.com', 993)
    m.login(USER, PW)
    return m


def folders(m):
    """{name as the server writes it: flags}, only those that can hold emails"""
    f = {}
    for line in m.list()[1]:
        flags, name = re.match(rb'\((.*?)\) (?:"[^"]*"|NIL) (.+)$', line).groups()
        if b'\\Noselect' not in flags and b'\\NonExistent' not in flags:
            f[name.decode()] = flags.decode().split()
    return f


def role(f, r):
    return next((n for n, flags in f.items() if '\\' + r in flags), None)


def uids(m, folder, key):
    """Our own email's UIDs in the folder, by its Message-ID, read back to be sure."""
    if m.select(folder, readonly=True)[0] != 'OK':
        return []
    out = []
    for u in m.uid('SEARCH', 'HEADER', 'Message-ID', f'"{mine[key][1]}"')[1][0].split():
        head = m.uid('FETCH', u, '(BODY.PEEK[HEADER.FIELDS (MESSAGE-ID)])')[1][0]
        if isinstance(head, tuple) and mine[key][1].encode() in head[1]:
            out.append(u)
    return out


def snapshot(m):
    """{folder: {uid: flags}}: read only, no content"""
    s = {}
    for name in folders(m):
        typ, n = m.select(name, readonly=True)
        if typ != 'OK':
            raise Stop(f'cannot read a folder')
        s[name] = {}
        if int(n[0]):
            for row in m.uid('FETCH', '1:*', '(FLAGS)')[1]:
                g = re.search(rb'UID (\d+)', row), re.search(rb'FLAGS \((.*?)\)', row)
                if all(g):
                    s[name][g[0].group(1)] = frozenset(g[1].group(1).split()) - {b'\\Recent'}
    return s


def until(f, seconds=90):
    end = time.time() + seconds
    while time.time() < end:
        v = f()
        if v:
            return v
        time.sleep(2)
    return f()


def put(m, k):
    mine[k] = (f'MailRules check {RUN} {k}', f'<{uuid.uuid4().hex}.{RUN}@mailrules-check.invalid>')
    text = (f'From: MailRules check <check@mailrules-check.invalid>\r\nTo: {USER}\r\nSubject: {mine[k][0]}\r\nDate: {time.strftime("%a, %d %b %Y %H:%M:%S +0000", time.gmtime())}\r\n'
            f'Message-ID: {mine[k][1]}\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nA made-up email of a MailRules check.\r\n')
    return m.append('INBOX', None, None, text.encode())[0] == 'OK'


def take_out(m, trash):
    """Remove our own emails for good, by UID, each read back by its Message-ID first."""
    for name in [n for n in folders(m) if n != trash]:
        for k in mine:
            for u in uids(m, name, k):
                m.select(name)
                m.uid('MOVE', u, trash)
    for k in mine:
        for u in uids(m, trash, k):
            m.select(trash)
            m.uid('STORE', u, '+FLAGS.SILENT', '(\\Deleted)')
            m.uid('EXPUNGE', u)
    return [n for n in folders(m) for k in mine if uids(m, n, k)]


data = tempfile.mkdtemp(prefix='gmail-live-')
log = open(os.path.join(data, 'log'), 'w')
env = {'PATH': os.environ['PATH'], 'HOME': data, 'MAILRULES_DATA_DIR': data + '/data', 'MAILRULES_LISTEN': f'127.0.0.1:{PORT}'}
daemon, m, before, trash = None, None, None, None
try:
    # 1. Look at the mailbox before MailRules knows it.
    m = imap()
    caps = m.capability()[1][0].decode().split()
    if not {'UIDPLUS', 'MOVE'} <= set(caps):
        raise Stop('the server lacks UIDPLUS or MOVE: our emails could not be removed one by one')
    f = folders(m)
    trash, everything = role(f, 'Trash'), role(f, 'All')
    if OURS in f or 'MailRules Trash' in f:
        raise Stop('this mailbox has a "MailRules Trash" folder already: MailRules is in use on it')
    ok('the server has All Mail and no Archive folder', everything and trash and not role(f, 'Archive'))
    before = snapshot(m)
    print(f'     before: {len(before)} folders, {len(before[everything])} emails in All Mail, {len(before["INBOX"])} in the inbox')

    # 2. A fresh MailRules with this mailbox.
    daemon = subprocess.Popen([BIN, 'serve'], env=env, stdout=log, stderr=log)
    api = Api()

    def up():
        try:
            return api('GET', '/api/auth/me')[0]
        except OSError:
            return None
    until(up, 30)
    s, d = api('POST', '/api/auth/setup', {'email': 'check@example.com', 'password': uuid.uuid4().hex})
    ok('a fresh MailRules is set up', s == 201, '' if s == 201 else str(d))
    ok('dry-run is on in a fresh install', api('GET', '/api/settings')[1].get('dry_run') is True)
    account = {'preset': 'gmail', 'username': USER, 'password': PW}
    if REHEARSE:
        account.update(preset='generic', host='127.0.0.1', port=31143, tls_mode='starttls')
    s, d = api('POST', '/api/accounts/test', account)
    if REHEARSE and 'fingerprint' in json.dumps(d):
        account['cert_fingerprint'] = re.search(r'"fingerprint": "([^"]+)"', json.dumps(d)).group(1)
        s, d = api('POST', '/api/accounts/test', account)
    ok('Test connection', s == 200, f"can move {d.get('can_move')}" if s == 200 else json.dumps(d)[:200])
    s, d = api('POST', '/api/accounts/test', dict(account, password='abcd efgh ijkl mnop'))
    ok('a wrong app password is refused with a reason', s >= 400, str((d.get('error') or {}).get('message')))
    s, acc = api('POST', '/api/accounts', account)
    if not ok('the mailbox is connected', s == 201, '' if s == 201 else str(acc)):
        raise Stop('not connected')
    ok('it goes live', until(lambda: next((a for a in api('GET', '/api/accounts')[1]['items'] if a['status'] == 'live'), None)))

    # 3. Rules that can only match this run's own random subjects.
    names = {'dry': 'archive', 'archive': 'archive', 'trash': 'trash', 'trash2': 'trash'}
    s, d = api('POST', '/api/rules/batch', {'rules': [
        {'name': f'check {k}', 'conditions': {'all': [{'field': 'subject', 'op': 'contains', 'value': f'MailRules check {RUN} {k}'}]}, 'actions': [{'type': a}]}
        for k, a in sorted(names.items(), key=lambda x: -len(x[0]))]})
    ok('rules made only of conditions are saved', s == 201, '' if s == 201 else str(d)[:300])
    rules = api('GET', '/api/rules')[1]['items']
    only = len(rules) == len(names) and all(RUN in json.dumps(r['conditions']) for r in rules)
    if not ok("every rule names this run's random mark, and there is no other rule", only):
        raise Stop('rules')
    senders = api('GET', '/api/senders')[1].get('items', [])
    if not ok('no sender rule exists', not [x for x in senders if x.get('rule')], f'{len(senders)} senders known'):
        raise Stop('sender rules')

    def item(k):
        return next((i for i in api('GET', '/api/activity?limit=100')[1]['items'] if i['subject'] == mine[k][0] and i['decision']), None)

    # 4. The dry run first. Nothing may move.
    put(m, 'dry')
    seen = until(lambda: item('dry'))
    a = ok('dry-run: the new email is decided', seen, seen and seen['outcome'])
    b = ok('dry-run: it stays in the inbox', len(uids(m, 'INBOX', 'dry')) == 1)
    now = snapshot(m)
    same = all(now.get(n, {}).get(u) == fl for n, us in before.items() for u, fl in us.items())
    c = ok('dry-run: every email that was there is where it was, flags too', same and set(now) == set(before))
    if not (a and b and c and all(results)):
        raise Stop('the dry run was not clean: nothing is moved')

    # 5. For real, on our own emails.
    s, d = api('PATCH', '/api/settings', {'dry_run': False})
    ok('dry-run is switched off', s == 200, '' if s == 200 else str(d))
    put(m, 'archive'), put(m, 'trash'), put(m, 'keep')
    for k, where in (('archive', everything), ('trash', OURS), ('trash2', trash)):
        if k == 'trash2':  # the second way: the provider's own Trash
            s, d = api('PATCH', '/api/settings', {'trash_to_folder': False})
            ok("trash goes to the provider's own Trash from now on", s == 200, '' if s == 200 else str(d))
            put(m, k)
        it = until(lambda: (lambda i: i if i and i['undoable'] else None)(item(k)))
        ok(f'{k}: MailRules acted', it, it and it['outcome'] or json.dumps(item(k))[:300])
        ok(f'{k}: gone from the inbox on the server', until(lambda: not uids(m, 'INBOX', k), 30))
        ok(f'{k}: in {where} on the server', until(lambda: len(uids(m, where, k)) == 1, 30))
        if it:
            s, d = api('POST', f"/api/messages/{it['id']}/undo")
            ok(f'{k}: undo of this one email, by its id', s == 200 and not d.get('failed'), '' if s == 200 else str(d)[:300])
            ok(f'{k}: back in the inbox on the server', until(lambda: len(uids(m, 'INBOX', k)) == 1, 30))
            time.sleep(6)
            ok(f'{k}: it stays there, not sorted again', len(uids(m, 'INBOX', k)) == 1)
    ok('an email no rule is about stays in the inbox', len(uids(m, 'INBOX', 'keep')) == 1)
    acted = [i for i in api('GET', '/api/activity?limit=100')[1]['items'] if i['actions'] and RUN not in i['subject']]
    ok('MailRules acted on no email but ours', not acted, f'{len(acted)} others')
except Stop as e:
    ok('stopped: ' + str(e), False)
except Exception as e:
    ok(f'broke off: {type(e).__name__}: ' + str(e).replace(PW, '***')[:200], False)
finally:
    if daemon:
        daemon.terminate()
        daemon.wait(20)
    if m and before is not None:
        try:
            m = imap()
            left = take_out(m, trash)
            ok('our own emails are all gone again', not left, ', '.join(left))
            f = folders(m)
            made = [n for n in f if n not in before]
            for n in made:
                if n.strip('"') == 'MailRules Trash' and m.select(n, readonly=True)[1][0] == b'0':
                    m.select('INBOX', readonly=True)
                    m.delete(n)
            after = snapshot(m)
            ok('the folders are the same as before', set(after) == set(before), f'{len(after)} folders')
            lost = sum(1 for n, us in before.items() for u in us if u not in after.get(n, {}))
            changed = sum(1 for n, us in before.items() for u, fl in us.items() if u in after.get(n, {}) and after[n][u] != fl)
            new = sum(1 for n, us in after.items() for u in us if u not in before.get(n, {}))
            ok('every email that was there is where it was, with the same flags', not lost and not changed, f'{lost} missing, {changed} changed, {new} new meanwhile')
            print(f'     after: {len(after)} folders, {len(after[everything])} emails in All Mail, {len(after["INBOX"])} in the inbox')
            m.logout()
        except Exception as e:
            ok(f'cleaning up: {type(e).__name__}: ' + str(e).replace(PW, '***')[:200], False)
    log.close()
    if not all(results):
        for line in open(os.path.join(data, 'log')).read().replace(PW, '***').splitlines()[-15:]:
            print('  log', line[:220])
    shutil.rmtree(data, ignore_errors=True)
print(f'{sum(results)} of {len(results)} passed')
sys.exit(0 if results and all(results) else 1)
