import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { beforeEach, expect, it, vi } from 'vitest';
import type { Schedule, ScheduleCheck } from '../../lib/api/schedules';
import { accounts } from '../../lib/state/accounts.svelte';
import { rules } from '../../lib/state/rules.svelte';
import { schedules } from '../../lib/state/schedules.svelte';
import { settings } from '../../lib/state/settings.svelte';
import Schedules from './Schedules.svelte';

const NOW = 1790000000;
const config = { rule_ids: [5], account_ids: [7], folders: ['INBOX'], every: 'hour' as const, at: '', time_zone: 'UTC', limit: 50 };
const schedule = (over: Partial<Schedule> = {}): Schedule => ({ ...config, id: 1, status: 'on', reason: '', held: 0, next_at: NOW + 600, created_at: NOW, runs: [], ...over });
const row = (index: number) => ({ index, account_id: 7, folder: 'INBOX', from: `no-reply${index}@codes.example`, subject: `Your code ${index}`, received_at: NOW - 90000, rule_id: 5, rule_name: 'Login codes', actions: [{ type: 'trash' as const }], reason: '' });
const check = (over: Partial<ScheduleCheck> = {}): ScheduleCheck => ({ ...config, id: '9', schedule_id: null, status: 'ready', error: '', done: 2, total: 2, dry_run: false, next_at: NOW + 600, listed: 2, left: 0, offline: [], kept: null, rows: [row(0), row(1)], ...over });

let routes: Record<string, [number, unknown?]>;
let sent: Record<string, any>;

beforeEach(() => {
  Object.assign(schedules, { list: [], loaded: false, error: '' });
  Object.assign(accounts, { list: [{ id: 7, label: 'me@icloud.com', status: 'live' }], loaded: true });
  const rule = { id: 5, name: 'Login codes', enabled: true, actions: [{ type: 'trash' }], conditions: { all: [{ field: 'from_domain', op: 'eq', value: 'codes.example' }, { field: 'age_hours', op: 'gt', value: 24 }] } };
  Object.assign(rules, { list: [rule, { ...rule, id: 6, name: 'Offers', conditions: {} }], loaded: true });
  Object.assign(settings.value, { dry_run: false, trash_to_folder: true });
  sent = {};
  routes = {
    'GET /api/cleanup/schedules': [200, { items: [] }],
    'GET /api/accounts/7/folders': [200, { items: [{ name: 'INBOX', delimiter: '/', special_use: '' }, { name: 'Codes', delimiter: '/', special_use: '' }, { name: 'MailRules Trash', delimiter: '/', special_use: '' }] }],
    'POST /api/cleanup/schedules/check': [202, { check: check({ status: 'running', rows: [] }) }],
    'GET /api/cleanup/schedules/check': [200, { check: check() }],
    'DELETE /api/cleanup/schedules/check': [204],
    'POST /api/cleanup/schedules': [200, { schedule: schedule() }],
  };
  vi.stubGlobal('fetch', vi.fn(async (url: string, init?: RequestInit) => {
    const key = (init?.method ?? 'GET') + ' ' + url;
    if (init?.body) sent[key] = JSON.parse(init.body as string);
    const [status, body] = routes[key] ?? [404, { error: { code: 'not_found', message: key } }];
    return new Response(body === undefined ? null : JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } });
  }));
});

it('a schedule is switched on only from a check of its emails; an unticked one is left out', async () => {
  render(Schedules);
  await fireEvent.click(await screen.findByRole('button', { name: 'Set up a schedule' }));
  expect(screen.getByText('No age condition. This can move mail that just arrived.')).toBeTruthy();
  expect(await screen.findByLabelText('Codes')).toBeTruthy();
  expect(screen.queryByLabelText('MailRules Trash')).toBeNull();

  await fireEvent.click(screen.getByRole('button', { name: 'Check emails' }));
  expect(screen.getByRole('alert').textContent).toContain('Pick at least one rule, mailbox and folder.');
  await fireEvent.click(screen.getByLabelText(/^Login codes/));
  await fireEvent.click(screen.getByRole('button', { name: 'Check emails' }));
  await fireEvent.click(await screen.findByLabelText(/Your code 1/, {}, { timeout: 3000 }));
  expect(sent['POST /api/cleanup/schedules/check']).toMatchObject({ rule_ids: [5], account_ids: [7], folders: ['INBOX'], every: 'hour', limit: 50 });

  await fireEvent.click(screen.getByRole('button', { name: /^Turn on: 1 email moves to MailRules Trash at/ }));
  await waitFor(() => expect(sent['POST /api/cleanup/schedules']).toEqual({ check_id: '9', exclude: [1], allow_once: false }));
  expect(await screen.findByText(/^Schedule on\. Next run/)).toBeTruthy();
});

it('a run over the limit is looked at before it is allowed once', async () => {
  routes['GET /api/cleanup/schedules'] = [200, { items: [schedule({ status: 'paused', reason: 'limit', held: 2, limit: 1, next_at: null })] }];
  routes['GET /api/cleanup/schedules/check'] = [200, { check: check({ limit: 1, schedule_id: 1 }) }];
  render(Schedules);
  expect(await screen.findByText('2 emails would have moved. Nothing moved.')).toBeTruthy();
  expect(screen.queryByRole('button', { name: 'Resume' })).toBeNull();
  await fireEvent.click(screen.getByRole('button', { name: 'Look at the 2 emails' }));
  await fireEvent.click(await screen.findByRole('button', { name: 'Allow once: 2 emails move to MailRules Trash' }, { timeout: 3000 }));
  await waitFor(() => expect(sent['POST /api/cleanup/schedules']).toMatchObject({ allow_once: true }));
});

it('a changed rule pauses a schedule with the reason, and Resume checks again', async () => {
  routes['GET /api/cleanup/schedules'] = [200, { items: [schedule({ status: 'paused', reason: 'rules', next_at: null })] }];
  render(Schedules);
  expect(await screen.findByText('A rule changed. Check the emails again before resuming.')).toBeTruthy();
  await fireEvent.click(screen.getByRole('button', { name: 'Resume' }));
  expect(await screen.findByRole('button', { name: /^Resume: 2 emails move/ }, { timeout: 3000 })).toBeTruthy();
  expect(sent['POST /api/cleanup/schedules/check']).toMatchObject({ schedule_id: 1 });
});
