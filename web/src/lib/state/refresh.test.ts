import { afterEach, expect, it, vi } from 'vitest';
import { accounts } from './accounts.svelte';
import { activity } from './activity.svelte';
import { item, serve } from './activity.fixtures';
import { limits } from './limits.svelte';
import { refresh } from './refresh';
import { review } from './review.svelte';
import { rules } from './rules.svelte';
import { settings } from './settings.svelte';

afterEach(() => vi.unstubAllGlobals());

const settle = () => new Promise((r) => setTimeout(r, 20));

it('asks only for what the page has loaded', async () => {
  const calls = serve(() => [500, { error: { code: 'internal', message: 'x' } }]);
  refresh();
  await settle();
  expect(calls.map((c) => c.call)).toEqual(['GET /api/settings']);

  calls.length = 0;
  settings.value.features.billing = true;
  settings.value.features.move_questions = true;
  Object.assign(limits, { value: { mailboxes: null } });
  accounts.loaded = rules.loaded = review.loaded = activity.loaded = true;
  refresh();
  await settle();
  expect(calls.map((c) => c.call.replace(/\?.*/, '')).sort()).toEqual([
    'GET /api/accounts', 'GET /api/activity', 'GET /api/activity/questions', 'GET /api/limits', 'GET /api/plan', 'GET /api/review', 'GET /api/rules', 'GET /api/settings']);
});

it('reads the feed and the queue as far down as they were', async () => {
  accounts.loaded = rules.loaded = false;
  review.loaded = activity.loaded = true;
  activity.list = [1, 2, 3].map((id) => item({ id }));
  review.list = [1, 2, 3].map((id) => item({ id }));
  const page = (from: string | null) => ({ items: from ? [item({ id: 7 }), item({ id: 6 })] : [item({ id: 9 }), item({ id: 8 })], next_cursor: from ? 'more' : 'second', total: 9, undecided: 0 });
  const calls = serve((call) => [200, /activity\b|review\b/.test(call) ? page(new URLSearchParams(call.split('?')[1]).get('cursor')) : {}]);
  refresh();
  await vi.waitFor(() => expect([activity.list, review.list].map((l) => l.map((r) => r.id))).toEqual([[9, 8, 7, 6], [9, 8, 7, 6]]));
  expect([activity.next, review.next]).toEqual(['more', 'more']);
  expect(calls.filter((c) => c.call.includes('cursor=more'))).toEqual([]);
});
