"""Breaks live.py on purpose, on the rehearsal mailbox, and checks what it leaves behind.

  python3 -I faults.py <mailrules binary>      (rehearse.sh runs it, after the normal rehearsal)

After each fault the mailbox must be as it was, MailRules stopped and the temporary folder gone,
and the output must hold no app password, no address and no name of a personal folder.
"""
import imaplib, os, re, signal, socket, ssl, subprocess, sys, tempfile, threading, time

BIN = os.path.abspath(sys.argv[1])
LIVE = os.path.join(os.path.dirname(os.path.abspath(__file__)), 'live.py')
USER, PW, PORT = 'rehearsal@example.com', 'rehearsal', 18157
PERSONAL = 'Private 4711'  # a folder's name that must never be printed
results = []


def ok(what, good, more=''):
    results.append(bool(good))
    print(('ok   ' if good else 'FAIL ') + what + (f' ({more})' if more and not good else ''), flush=True)


def imap():
    m = imaplib.IMAP4('127.0.0.1', 31143)
    c = ssl.create_default_context()
    c.check_hostname, c.verify_mode = False, ssl.CERT_NONE
    m.starttls(c)
    m.login(USER, PW)
    return m


def mailbox():
    """{folder: {uid: flags}}, read here and not with live.py's own code"""
    m, s = imap(), {}
    for line in m.list()[1]:
        flags, name = re.match(rb'\((.*?)\) (?:"[^"]*"|NIL) (.+)$', line).groups()
        if b'\\Noselect' in flags or b'\\NonExistent' in flags:
            continue
        name = name.decode()
        n = int(m.select(name, readonly=True)[1][0])
        rows = m.uid('FETCH', '1:*', '(FLAGS)')[1] if n else []
        s[name] = {re.search(rb'UID (\d+)', r).group(1): frozenset(re.search(rb'FLAGS \((.*?)\)', r).group(1).split()) - {b'\\Recent'} for r in rows}
    m.logout()
    return s


def marked(mark):
    """How many emails in the inbox carry the printed mark"""
    m = imap()
    m.select('INBOX', readonly=True)
    n = len(m.uid('SEARCH', 'SUBJECT', f'"{mark}"')[1][0].split())
    m.logout()
    return n


def gone(pid):
    try:
        os.kill(pid, 0)
        return False
    except ProcessLookupError:
        return True


def run(name, act=None, at=None, script=None, hang_up=False):
    """Run live.py; when it prints `at`, call act(live's pid, MailRules' pid, the mark)."""
    print(f'\n-- {name}', flush=True)
    before = mailbox()
    with tempfile.TemporaryDirectory() as work:
        tmp, pidfile, wrap = (os.path.join(work, x) for x in ('tmp', 'pid', 'mailrules'))
        os.mkdir(tmp)
        with open(wrap, 'w') as f:
            f.write(script(work) if script else f'#!/bin/sh\necho $$ > "{pidfile}"\nexec "{BIN}" "$@"\n')
        os.chmod(wrap, 0o755)
        env = {'PATH': os.environ['PATH'], 'TMPDIR': tmp, 'LIVE_ADDRESS': USER, 'LIVE_PASSWORD': PW}
        p = subprocess.Popen([sys.executable, '-I', LIVE, wrap, 'rehearse'], env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
        guard = threading.Timer(400, p.kill)
        guard.start()
        out, mark, acted = '', None, False
        for line in p.stdout:
            out += line
            g = re.search(r"run's mark: ([0-9a-f]{32})", line)
            mark = mark or (g and g.group(1))
            if at and not acted and at in line:
                acted = True
                ok('the printed mark finds the test emails', mark and marked(mark) > 0)
                if hang_up:
                    p.stdout.close()
                act(p.pid, int(open(pidfile).read()), mark)
                if hang_up:
                    break
        code = p.wait()
        guard.cancel()
        ok('the mark is printed before anything else', re.match(r"\s*the run's mark: [0-9a-f]{32}", out), out[:80])
        if at:
            ok('the fault was caused', acted)
        ok('it ends by itself, as failed', code == 1, f'exit {code}')
        ok('the temporary folder is deleted', not os.listdir(tmp))
        if os.path.exists(pidfile):
            ok('MailRules has stopped', gone(int(open(pidfile).read())))
        after = mailbox()
        ok('the mailbox is as it was: folders, emails and flags', after == before)
        leaks = [w for w, s in (('app password', PW + '\n'), ('address', USER), ('folder', PERSONAL), ('log', 'LOGLINE')) if s in out]
        ok('nothing personal is printed', not leaks, ', '.join(leaks))
        seen = os.path.join(work, 'seen')
        return out, open(seen).read() if os.path.exists(seen) else ''


m = imap()
m.create(f'"{PERSONAL}"')
m.append(f'"{PERSONAL}"', r'(\Seen)', None, b'From: a@example.com\r\nSubject: x\r\nMessage-ID: <private@example.com>\r\n\r\nx\r\n')
m.logout()

# 1. MailRules does not answer the request to stop: a halted process ignores it.
out, _ = run('MailRules hangs and does not stop', lambda live, daemon, mark: os.kill(daemon, signal.SIGSTOP), at='archive: MailRules acted')
ok('it says that MailRules had to be killed', 'had to be killed' in out)

# 2. The run is told to stop while test emails lie in three folders.
out, _ = run('SIGTERM in the middle', lambda live, daemon, mark: os.kill(live, signal.SIGTERM), at='trash: MailRules acted')
ok('it says why it stopped', 'SIGTERM' in out)
run('SIGHUP in the middle, with the terminal gone', lambda live, daemon, mark: os.kill(live, signal.SIGHUP), at='trash: MailRules acted', hang_up=True)

# 3. Something else answers instead of a fresh MailRules. It notes every request it gets.
STRANGER = '''#!%s
import http.server
print("LOGLINE folder %s", flush=True)
class H(http.server.BaseHTTPRequestHandler):
    def answer(self):
        body = self.rfile.read(int(self.headers.get("Content-Length") or 0)).decode()
        open(%r, "a").write(self.command + " " + self.path + " " + body + "\\n")
        self.send_response(200 if self.command == "GET" else 409); self.end_headers(); self.wfile.write(b"{}")
    do_GET = do_POST = do_PATCH = answer
    def log_message(self, *a): pass
http.server.HTTPServer(("127.0.0.1", %d), H).serve_forever()
'''
out, seen = run('the setup is not answered with 201', script=lambda work: STRANGER % (sys.executable, PERSONAL, os.path.join(work, 'seen'), PORT))
ok('the setup was asked for', '/api/auth/setup' in seen)
ok('the mailbox and its app password were never sent there', '/api/accounts' not in seen and USER not in seen)

taken = socket.create_server(('127.0.0.1', PORT))
out, _ = run('the port is taken')
taken.settimeout(0.2)
try:
    taken.accept()
    asked = True
except TimeoutError:
    asked = False
ok('whatever holds the port is not asked anything', not asked)
taken.close()

print(f'\n{sum(results)} of {len(results)} fault checks passed')
sys.exit(0 if all(results) else 1)
