import { render, screen, waitFor } from '@testing-library/svelte';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import App from './App.svelte';
import { close } from './lib/api/events';
import { stats } from './lib/state/activity.fixtures';
import { settings } from './lib/state/settings.svelte';

// The page's stream: the browser connects it again after a break, here when the test says so.
const listeners = new Map<string, () => void>();
beforeEach(() =>
  vi.stubGlobal('EventSource', class {
    readyState = 0;
    addEventListener = (name: string, fn: () => void) => listeners.set(name, fn);
    close() {}
  }),
);
afterEach(() => {
  close();
  vi.unstubAllGlobals();
});

it("takes the ended plan's banner down once it connects again after a restart in which the plan was bought", async () => {
  let ended = true;
  const base = JSON.parse(JSON.stringify(settings.value));
  vi.stubGlobal('fetch', vi.fn(async (url: string) => {
    const path = url.replace(/^\/api/, '').replace(/\?.*/, '');
    const body: Record<string, unknown> = {
      '/stats/summary': stats,
      '/auth/me': { user: { id: 1, email: 'ana@example.com', role: 'owner' }, members: 1 },
      '/settings': { ...base, features: { ...base.features, billing: true } },
      '/plan': { plan: ended ? 'ended' : 'pro', status: ended ? null : 'active', read_only: ended, ended_at: ended ? 1791270000 : null, secrets_deleted: false, secrets_deleted_at: null, removed_at: null,
        trial_ends_at: 1791000000, plans: [], subscribed: !ended, seats: null, seats_used: 1 },
    };
    return new Response(JSON.stringify(body[path] ?? { items: [], total: 0, undecided: 0, next_cursor: null, questions: [] }));
  }));
  render(App);
  expect(await screen.findByText(/Your plan has ended/)).toBeTruthy();
  listeners.get('open')!();

  // The daemon goes away and the plan is bought: no event tells this page.
  listeners.get('error')!();
  ended = false;
  await new Promise((r) => setTimeout(r, 50));
  expect(screen.getByText(/Your plan has ended/)).toBeTruthy();
  listeners.get('open')!();
  await waitFor(() => expect(screen.queryByText(/Your plan has ended/)).toBeNull());
});
