import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import App from '../../App.svelte';
import { close } from '../api/events';
import { stats } from './activity.fixtures';
import { accounts } from './accounts.svelte';
import { overview } from './overview.svelte';
import { settings } from './settings.svelte';
import { KEY, star } from './star.svelte';

const placeholder = JSON.parse(JSON.stringify(settings.value));
const mailbox = { id: 1, label: 'me@icloud.com', preset: 'icloud', host: 'imap.example.com', port: 993, tls_mode: 'implicit', username: 'me@icloud.com', watch_folder: 'INBOX',
  status: 'live', last_error: '', last_event_at: null, last_mail_at: null, capabilities: [], can_move: true, folder_count: 2, created_at: 1, shared: false, mine: true,
  cert_fingerprint: '', one_click: false, module: false, plan_ended: false };

beforeEach(() => {
  localStorage.clear();
  location.hash = '#/';
  Object.assign(star, { done: false, sorted: 0 });
  Object.assign(settings, { value: JSON.parse(JSON.stringify(placeholder)), loaded: false });
  Object.assign(accounts, { list: [], loaded: false });
  Object.assign(overview, { stats: null, latest: [], error: '' });
  vi.stubGlobal('EventSource', class { readyState = 0; addEventListener() {} close() {} });
});
afterEach(() => {
  close();
  vi.unstubAllGlobals();
});

type Daemon = { mode?: 'selfhost' | 'cloud'; dryRun?: boolean; status?: string; acted?: number; answered?: Promise<void> };
/** The app against a daemon that is well: self-hosted, live, and with 132 emails acted on. */
function open({ mode = 'selfhost', dryRun = false, status = 'live', acted = 132, answered }: Daemon = {}) {
  const urls: string[] = [];
  vi.stubGlobal('fetch', vi.fn(async (url: string) => {
    urls.push(url);
    if (url.endsWith('/settings')) await answered;
    const body: Record<string, unknown> = {
      '/stats/summary': { ...stats, counts: { ...stats.counts, acted } },
      '/auth/me': { user: { id: 1, email: 'ana@example.com', role: 'owner' }, members: 1 },
      '/settings': { ...placeholder, dry_run: dryRun, server: { ...placeholder.server, mode } },
      '/accounts': { items: [{ ...mailbox, status }] },
    };
    return new Response(JSON.stringify(body[url.replace(/^\/api/, '').replace(/\?.*/, '')] ?? { items: [], total: 0, undecided: 0, next_cursor: null, questions: [] }));
  }));
  render(App);
  return urls;
}
const links = () => screen.queryAllByRole('link', { name: 'Star on GitHub' });
const request = () => screen.queryByText(/MailRules sorted/);
const settle = () => new Promise((r) => setTimeout(r, 50));

it('asks for a star on Overview once it has sorted mail, and never again once closed; the star at the end of the page stays', async () => {
  const urls = open();
  expect((await screen.findByText(/MailRules sorted/)).textContent).toBe('MailRules sorted 132 emails for you in the last 30 days');
  expect(links().map((l) => l.getAttribute('href'))).toEqual(Array(2).fill('https://github.com/TurtleByte-IN/mailrules'));
  // The daemon alone is asked: nothing goes to GitHub.
  expect(urls.every((u) => u.startsWith('/api/'))).toBe(true);

  await fireEvent.click(screen.getByRole('button', { name: "Don't ask again" }));
  await waitFor(() => expect(request()).toBeNull());
  expect(links()).toHaveLength(1);
  expect(localStorage.getItem(KEY)).toBe('done');
  expect(document.activeElement?.getAttribute('aria-label')).toBe("Where today's mail went");
});

it('shows no star before the settings have arrived, nor ever on the hosted service', async () => {
  let arrive = () => {};
  open({ mode: 'cloud', answered: new Promise((r) => (arrive = r)) });
  await screen.findByText('Processed today');
  await settle();
  expect(links()).toHaveLength(0);
  arrive();
  await waitFor(() => expect(settings.loaded).toBe(true));
  await settle();
  expect(links()).toHaveLength(0);
  expect(request()).toBeNull();
});

it.each<[string, Daemon]>([
  ['in dry-run', { dryRun: true }],
  ['while a mailbox needs attention', { status: 'auth_failed' }],
  ['before it acted on an email', { acted: 0 }],
])('does not ask %s', async (_, daemon) => {
  open(daemon);
  await waitFor(() => expect(links()).toHaveLength(1));
  await settle();
  expect(request()).toBeNull();
});
