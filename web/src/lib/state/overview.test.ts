import { describe, expect, it } from 'vitest';
import type { Account } from '../api/accounts';
import { callsLine, health, healthLine, split } from './overview.svelte';
import { plan } from './plan.svelte';

const account = (over: Partial<Account> = {}): Account => ({
  id: 1, label: 'me@icloud.com', preset: 'icloud', host: 'imap.mail.me.com', port: 993, tls_mode: 'implicit', username: 'me@icloud.com', watch_folder: 'INBOX',
  status: 'live', last_error: '', last_event_at: 1000, last_mail_at: null, capabilities: ['IDLE'], can_move: true, folder_count: 14, created_at: 900, shared: false, mine: true, cert_fingerprint: '', one_click: false, module: false, plan_ended: false, ...over,
});

describe('split', () => {
  it.each([
    ['a normal day', { sorted: 29, inbox: 6, review: 3, trashed: 2 }],
    ['nothing yet', { sorted: 0, inbox: 0, review: 0, trashed: 0 }],
    ['only review', { sorted: 0, inbox: 0, review: 5, trashed: 0 }],
  ])('%s', (_name, went) => {
    const parts = split(went);
    expect(parts.map((p) => p.n)).toEqual([went.sorted, went.inbox, went.review, went.trashed]);
    const total = went.sorted + went.inbox + went.review + went.trashed;
    expect(Math.round(parts.reduce((a, p) => a + p.pct, 0))).toBe(total ? 100 : 0);
  });
});

it('callsLine adds a model up across purposes', () => {
  const m = (model: string, purpose: 'decide' | 'escalate', calls: number) => ({ provider: model, model, purpose, calls, tokens_in: 0, tokens_out: 0, cost_usd: 0 });
  expect(callsLine([m('jev', 'decide', 30), m('jev', 'escalate', 1), m('haiku', 'escalate', 3)])).toBe('jev 31 calls · haiku 3');
  expect(callsLine([])).toBe('no model calls');
});

it.each([
  [[], false, 'No mailbox connected yet'],
  [[account()], true, 'Your mailbox is live'],
  [[account(), account({ id: 2 })], true, 'All 2 mailboxes live'],
  [[account(), account({ id: 2, status: 'auth_failed' })], false, '1 mailbox needs attention'],
  [[account({ status: 'paused' }), account({ id: 2, status: 'error' })], false, '2 mailboxes need attention'],
])('healthLine(%#)', (list, ok, text) => expect(healthLine(list)).toEqual({ ok, text }));

it.each([
  ['live', 'test'],
  ['new', 'wait'],
  ['reconnecting', 'reconnect'],
  ['paused', 'resume'],
  ['auth_failed', 'go'],
  ['reconnect_needed', 'sign-in'],
  ['cert_changed', 'go'],
  ['error', 'reconnect'],
] as const)('a %s mailbox offers %s', (status, action) => expect(health(account({ status })).action).toBe(action));

it("offers a teammate's mailbox that needs reconnecting no Reconnect: only the person who added it can", () =>
  expect(health(account({ status: 'reconnect_needed', mine: false, shared: true }))).toEqual({
    detail: 'Sign-in revoked or expired. The person who added this mailbox needs to reconnect it.', chip: 'chip-trash' }));

it.each([
  ['one-click', true, true, 'Sign-in revoked or expired. Reconnect to sign in again.'],
  ["teammate's one-click", true, false, 'Sign-in revoked or expired. The person who added this mailbox needs to reconnect it.'],
  ['sign-in-form', false, true, 'Sign-in revoked or expired. Reconnect to sign in again.'],
  ["teammate's sign-in-form", false, false, 'Sign-in revoked or expired. The person who added this mailbox needs to reconnect it.'],
])("says that the plan's end stopped a %s mailbox only while no plan runs", (_, one_click, mine, reconnect) => {
  const a = account({ status: 'reconnect_needed', module: true, one_click, mine, last_error: 'Your MailRules plan ended.', plan_ended: true });
  plan.value = { read_only: true } as typeof plan.value;
  expect(health(a).detail).toBe('Your MailRules plan ended.');
  plan.value = { read_only: false } as typeof plan.value;
  expect(health(a).detail).toBe(reconnect);
  plan.value = null;
  expect(health(a).detail).toBe(reconnect);
});

it('offers nothing to do for a mailbox whose key service is unreachable: the daemon retries it', () =>
  expect(health(account({ status: 'key_unavailable' }))).toEqual({ detail: 'Key service unreachable · MailRules keeps trying, nothing to do', chip: 'chip-review' }));

it('shows the daemon\'s reason for a failed sign-in', () =>
  expect(health(account({ status: 'auth_failed', last_error: 'App password revoked.' })).detail).toBe('App password revoked.'));

it('a live mailbox says when its last email arrived, once one has', () => {
  expect(health(account({ last_mail_at: null })).detail).toBe('IDLE connected');
  expect(health(account({ last_mail_at: 1790000000 })).detail).toMatch(/^IDLE connected · last email .+, .+$/);
});

it('each part of the bar names the Activity filter that lists it', () =>
  expect(split({ sorted: 1, inbox: 1, review: 1, trashed: 1 }).map((p) => p.outcome)).toEqual(['sorted', 'inbox', 'review', 'trashed']));
