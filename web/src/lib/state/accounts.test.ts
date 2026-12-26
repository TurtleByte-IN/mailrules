import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { Account, TestResult } from '../api/accounts';
import { dispatch } from '../api/events';
import { accounts, connect, load, reconnect, reconnectsByForm, reconnectURL, remove, setPaused, statuses, test, testSummary } from './accounts.svelte';
import { toast } from './toast.svelte';

type Reply = [status: number, body?: unknown];

/** Stubs fetch with one reply per "METHOD /api/path"; any other request fails the test. */
function serve(routes: Record<string, Reply>) {
  const f = vi.fn(async (url: string, init: RequestInit) => {
    const r = routes[`${init.method} ${url}`];
    if (!r) throw new Error(`unexpected ${init.method} ${url}`);
    return new Response(r[1] === undefined ? null : JSON.stringify(r[1]), { status: r[0] });
  });
  vi.stubGlobal('fetch', f);
  return f;
}

const acct = (over: Partial<Account> = {}): Account => ({
  id: 1,
  label: 'me@icloud.com',
  preset: 'icloud',
  host: 'imap.mail.me.com',
  port: 993,
  tls_mode: 'implicit',
  username: 'me',
  watch_folder: 'INBOX',
  status: 'live',
  last_error: '',
  last_event_at: 1791270000, last_mail_at: null,
  capabilities: ['IMAP4rev1', 'IDLE', 'MOVE'],
  can_move: true,
  folder_count: 14,
  created_at: 1791260000,
  shared: false,
  mine: true,
  cert_fingerprint: '',
  one_click: false,
  module: false, plan_ended: false,
  ...over,
});

beforeEach(() => Object.assign(accounts, { list: [acct(), acct({ id: 2, label: 'work@fastmail.com', preset: 'fastmail' })], loaded: true, error: '' }));
afterEach(() => vi.unstubAllGlobals());

describe('load', () => {
  it('takes the list from the daemon', async () => {
    serve({ 'GET /api/accounts': [200, { items: [acct({ id: 7 })] }] });
    await load();
    expect(accounts).toMatchObject({ list: [{ id: 7 }], loaded: true, error: '' });
  });

  it('keeps a real empty list apart from a failed load, and recovers on retry', async () => {
    Object.assign(accounts, { list: [], loaded: false });
    serve({ 'GET /api/accounts': [500, { error: { code: 'internal', message: 'Something went wrong.' } }] });
    await load();
    expect(accounts).toMatchObject({ list: [], loaded: false, error: 'Something went wrong.' });

    serve({ 'GET /api/accounts': [200, { items: [] }] });
    await load();
    expect(accounts).toMatchObject({ list: [], loaded: true, error: '' });
  });

  it('reports a daemon that cannot be reached', async () => {
    vi.stubGlobal('fetch', vi.fn().mockRejectedValue(new TypeError('Failed to fetch')));
    await load();
    expect(accounts.error).toBe('The daemon did not answer.');
  });
});

describe('a change of the plan', () => {
  const [ended, runs] = ['Your MailRules plan ended. Subscribe on Plan and billing.', 'Deleted when your MailRules plan ended. Reconnect to sort again.'];

  it('reads the mailboxes again, as what a stopped one says follows the plan', async () => {
    accounts.list = [acct({ status: 'reconnect_needed', plan_ended: true, last_error: ended })];
    vi.stubGlobal('fetch', vi.fn(async (url: string) => new Response(JSON.stringify(url === '/api/accounts' ? { items: [acct({ status: 'reconnect_needed', plan_ended: true, last_error: runs })] } : {}))));
    dispatch('plan.changed', {});
    await vi.waitFor(() => expect(accounts.list[0].last_error).toBe(runs));
  });

  it('does not ask for them before they were loaded', () => {
    accounts.loaded = false;
    const f = vi.fn().mockRejectedValue(new TypeError('Failed to fetch'));
    vi.stubGlobal('fetch', f);
    dispatch('plan.changed', {});
    expect(f.mock.calls.map((c) => c[0])).not.toContain('/api/accounts');
  });
});

describe('a list that was on its way', () => {
  /** Stubs fetch so that each GET of the list waits for its answer. */
  function slow() {
    const answers: ((list: Account[]) => void)[] = [];
    vi.stubGlobal('fetch', vi.fn((_: string, init: RequestInit) =>
      init.method === 'DELETE' ? Promise.resolve(new Response(null, { status: 204 })) : new Promise((done) => answers.push((items) => done(new Response(JSON.stringify({ items })))))));
    return answers;
  }

  it('never undoes what a mailbox became meanwhile, nor brings a removed one back', async () => {
    const answers = slow();
    const loading = load();
    dispatch('account.status', acct({ id: 1, status: 'error' }));
    await remove(2);
    dispatch('account.status', acct({ id: 2, status: 'live' })); // trails the removal
    answers[0]([acct({ id: 1, status: 'new' }), acct({ id: 2 }), acct({ id: 3 })]);
    await loading;
    expect(accounts.list.map((a) => [a.id, a.status])).toEqual([[1, 'error'], [3, 'live']]);
  });

  it('never replaces a list asked for after it', async () => {
    const answers = slow();
    const [first, second] = [load(), load()];
    answers[1]([acct({ id: 5 })]);
    await second;
    answers[0]([acct({ id: 4 })]);
    await first;
    expect(accounts.list.map((a) => a.id)).toEqual([5]);
  });
});

it('creates a mailbox, sending the password once and keeping none of it', async () => {
  const f = serve({ 'POST /api/accounts': [201, { account: acct({ id: 3, label: 'new@icloud.com', status: 'new' }) }] });
  const a = await connect({ preset: 'icloud', username: 'new@icloud.com', password: 'abcd-efgh-ijkl-mnop' });

  expect(JSON.parse(f.mock.calls[0][1].body as string)).toEqual({ preset: 'icloud', username: 'new@icloud.com', password: 'abcd-efgh-ijkl-mnop' });
  expect(a.id).toBe(3);
  expect(accounts.list.map((x) => x.id)).toEqual([1, 2, 3]);
  expect(toast.text).toBe('new@icloud.com is connected');
  expect(JSON.stringify([accounts, { ...localStorage }, { ...sessionStorage }])).not.toContain('abcd-efgh-ijkl-mnop');
});

it.each<[string, () => Promise<void>, string, unknown, Reply, string, (Account['status'] | undefined)[]]>([
  ['reconnect', () => reconnect(1), 'POST /api/accounts/1/reconnect', undefined, [200, { account: acct({ status: 'reconnecting' }) }], 'Reconnecting me@icloud.com', ['reconnecting', 'live']],
  ['pause', () => setPaused(1, true), 'PATCH /api/accounts/1', { paused: true }, [200, { account: acct({ status: 'paused' }) }], 'me@icloud.com paused', ['paused', 'live']],
  ['resume', () => setPaused(1, false), 'PATCH /api/accounts/1', { paused: false }, [200, { account: acct({ status: 'new' }) }], 'me@icloud.com resumed', ['new', 'live']],
  ['remove', () => remove(1), 'DELETE /api/accounts/1', undefined, [204], 'me@icloud.com removed', ['live']],
  ['test', () => test(1), 'POST /api/accounts/1/test', undefined, [200, { username: 'me', folders: [{ name: 'INBOX', delimiter: '/', special_use: '' }], can_move: true, idle: true }], 'Connected. 1 folders found. Push (IDLE) supported.', ['live', 'live']],
])('%s calls the daemon and shows the result', async (_name, run, route, body, reply, said, statusesAfter) => {
  const f = serve({ [route]: reply });
  await run();
  const sent = f.mock.calls[0][1].body;
  expect(sent === undefined ? undefined : JSON.parse(sent as string)).toEqual(body);
  expect(toast.text).toBe(said);
  expect(accounts.list.map((a) => a.status)).toEqual(statusesAfter);
});

it.each<[string, () => Promise<void>, string, Reply, string]>([
  ['reconnect of a paused mailbox', () => reconnect(1), 'POST /api/accounts/1/reconnect', [409, { error: { code: 'account_paused', message: 'This account is paused. Resume it first.' } }], 'This account is paused. Resume it first.'],
  ['remove of a mailbox that is gone', () => remove(1), 'DELETE /api/accounts/1', [404, { error: { code: 'not_found', message: 'No such account.' } }], 'No such account.'],
  ['test of a mailbox that refuses the stored login', () => test(1), 'POST /api/accounts/1/test', [422, { error: { code: 'auth_failed', message: 'The mail server refused the sign-in.' } }], 'The mail server refused the sign-in.'],
  ['pause answered by a proxy', () => setPaused(1, true), 'PATCH /api/accounts/1', [502], 'Something went wrong on the way to MailRules (error 502). Try again in a few minutes.'],
])('a failed %s shows the daemon message and changes nothing', async (_name, run, route, reply, said) => {
  serve({ [route]: reply });
  await run();
  expect(toast.text).toBe(said);
  expect(accounts.list).toEqual([acct(), acct({ id: 2, label: 'work@fastmail.com', preset: 'fastmail' })]);
});

it('follows account.status events for listed mailboxes only', () => {
  const warn = vi.spyOn(console, 'warn').mockImplementation(() => {});
  dispatch('account.status', acct({ id: 2, status: 'auth_failed', last_error: 'The mail server refused the sign-in.' }));
  dispatch('account.status', acct({ id: 9 }));
  expect(accounts.list.map((a) => [a.id, a.status])).toEqual([[1, 'live'], [2, 'auth_failed']]);
  // Svelte warns in dev when the value of an assignment to state is used (assignment_value_stale).
  expect(warn.mock.calls.flat().join(' ')).not.toContain('assignment_value_stale');
  warn.mockRestore();
});

it('has a label and a dot for every status in the contract', () => {
  expect(Object.keys(statuses).sort()).toEqual(['auth_failed', 'cert_changed', 'error', 'key_unavailable', 'live', 'new', 'paused', 'reconnect_needed', 'reconnecting']);
});

it("sends a one-click mailbox to its provider's sign-in to reconnect, when this build has one", () => {
  const gmail = { name: 'gmail' as const, label: 'Gmail', host: 'imap.gmail.com', port: 993, tls_mode: 'implicit' as const, help_url: '', local_part_login: false, secret_label: 'App password', password: true, form_url: null, workspace: null };
  accounts.presets = [{ ...gmail, one_click_url: '/api/oauth/start?provider=gmail' }];
  expect(reconnectURL(acct({ id: 4, preset: 'gmail', one_click: true }))).toBe('/api/oauth/start?provider=gmail&account=4');
  expect(reconnectURL(acct({ id: 4, preset: 'gmail', one_click: false }))).toBeUndefined();
  accounts.presets = [{ ...gmail, one_click_url: null }];
  expect(reconnectURL(acct({ id: 4, preset: 'gmail', one_click: true }))).toBeUndefined();
  accounts.presets = [];
});

it("reconnects a mailbox a module's sign-in form connected through that form, when this build has it", () => {
  const proton = { name: 'proton' as const, label: 'Proton Mail', host: '127.0.0.1', port: 1143, tls_mode: 'starttls' as const, help_url: '', local_part_login: false, secret_label: 'Bridge password', password: false, one_click_url: null, workspace: null };
  accounts.presets = [{ ...proton, form_url: '/api/proton/sign-in' }];
  expect(reconnectsByForm(acct({ preset: 'proton', module: true }))).toBe(true);
  expect(reconnectsByForm(acct({ preset: 'proton', module: false }))).toBe(false); // a Bridge of the person's own: its password
  expect(reconnectsByForm(acct({ preset: 'gmail', module: true, one_click: true }))).toBe(false);
  accounts.presets = [{ ...proton, password: true, form_url: null }];
  expect(reconnectsByForm(acct({ preset: 'proton', module: true }))).toBe(false);
  accounts.presets = [];
});

const folders = (...special: TestResult['folders'][number]['special_use'][]) =>
  [{ name: 'INBOX', delimiter: '/', special_use: '' as const }, ...special.map((s) => ({ name: s.slice(1), delimiter: '/', special_use: s }))];

it.each<[string, Omit<TestResult, 'username'>, string]>([
  ['everything', { folders: folders('\\Junk', '\\Trash', '\\Archive'), can_move: true, idle: true }, 'Connected. 4 folders found; Junk, Trash and Archive detected. Push (IDLE) supported.'],
  ['no special folders, no push', { folders: folders(), can_move: true, idle: false }, 'Connected. 1 folders found. No push here: new mail is checked for once a minute.'],
  ['cannot move', { folders: folders('\\Trash'), can_move: false, idle: true }, 'Connected. 2 folders found; Trash detected. Push (IDLE) supported. This server cannot move mail: rules can flag and mark it only.'],
])('testSummary: %s', (_name, r, said) => expect(testSummary({ username: 'me', ...r })).toBe(said));
