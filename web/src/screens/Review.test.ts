import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
import { tick } from 'svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { Limits } from '../lib/api/limits';
import { error, inReview, item, serve } from '../lib/state/activity.fixtures';
import { auth } from '../lib/state/auth.svelte';
import { limits } from '../lib/state/limits.svelte';
import { reload, review } from '../lib/state/review.svelte';
import { load as loadRules } from '../lib/state/rules.svelte';
import { toast } from '../lib/state/toast.svelte';
import Review from './Review.svelte';

// The state lives in module scope and a mounted screen cannot be given fresh modules, so each test starts it over.
beforeEach(() => {
  Object.assign(review, { list: [], next: null, total: 0, undecided: 0, loaded: false, error: '' });
  limits.value = null;
  auth.user = { id: 1, email: 'ana@example.com', role: 'owner' };
});
afterEach(() => vi.unstubAllGlobals());

const queue = (ids: number[]) => ({ items: ids.map(inReview), next_cursor: null, total: ids.length, undecided: 0 });

it('a failed load is an alert, and Retry asks again', async () => {
  const calls = serve(() => [500, error('internal', 'Something went wrong.')]);
  render(Review);
  const alert = await screen.findByRole('alert');
  expect(alert.textContent).toContain('Something went wrong.');
  expect(screen.queryByText('All clear')).toBeNull();

  await fireEvent.click(within(alert).getByRole('button', { name: 'Retry' }));
  expect(calls.map((c) => c.call).filter((c) => c !== 'GET /api/limits')).toEqual(['GET /api/review', 'GET /api/review']);
});

it('an empty queue is all clear', async () => {
  serve(() => [200, queue([])]);
  render(Review);
  expect(await screen.findByText('All clear')).toBeTruthy();
  expect(screen.getByRole('link', { name: 'Back to activity' })).toBeTruthy();
});

describe('the month’s AI allowance', () => {
  const nov1 = Date.UTC(2026, 10, 1) / 1000;
  const nov = new Date(nov1 * 1000).toLocaleDateString([], { day: 'numeric', month: 'long', timeZone: 'UTC' });
  const plan = (paused: boolean, upgrade: string | null, more: Limits['more'] = upgrade ? 'plan' : null): Limits => ({
    mailboxes: null,
    ai_emails: { used: 3000, limit: 3000, month: '2026-10', resets_at: nov1, counted: true, paused },
    first_cleanup: null,
    more,
    upgrade_url: upgrade,
    payment_due: false,
  });
  const daemon = (l: Limits) => serve((call) => (call === 'GET /api/limits' ? [200, l] : [200, queue([8])]));

  it.each([
    ['with an upgrade from the hosted service', '#/settings/plan', ['Add your own model key', 'upgrade']],
    ['with only the own key when it gives none', null, ['Add your own model key']],
  ])('used up, says why email waits here, %s', async (_name, upgrade, links) => {
    daemon(plan(true, upgrade));
    render(Review);
    const banner = await screen.findByRole('status');
    expect(banner.textContent).toContain(`This month's AI-sorted emails are used up, so until ${nov} the emails that need AI wait here for you.`);
    expect(within(banner).getAllByRole('link').map((a) => [a.textContent, a.getAttribute('href')])).toEqual(
      links.map((name) => [name, name === 'upgrade' ? upgrade : '#/settings']),
    );
    expect(await screen.findByRole('article')).toBeTruthy(); // the queue is shown below it
  });

  it.each([
    ['owner', "Add your own model key to have AI sort new mail again. Your last payment failed, so your plan can't be made larger yet. Update the payment method on Plan and billing first.", ['#/settings', '#/plan']],
    ['admin', "Add your own model key to have AI sort new mail again. The last payment for your team's plan failed, so the plan can't be made larger yet. Ask an Owner of your team to update the payment method first.", ['#/settings']],
    ['member', 'To have AI sort new mail again sooner, ask an Owner or Admin of your team.', []],
  ] as const)('used up while a payment is due, tells an %s to buy nothing before it is paid', async (role, said, links) => {
    auth.user = { id: 1, email: 'ana@example.com', role };
    daemon({ ...plan(true, null), payment_due: true });
    render(Review);
    const banner = await screen.findByRole('status');
    expect(banner.textContent!.replace(/\s+/g, ' ').trim().endsWith('keep sorting. ' + said)).toBe(true);
    expect(within(banner).queryAllByRole('link').map((a) => a.getAttribute('href'))).toEqual(links);
  });

  it.each([
    ['owner', 'seats', null, 'Add your own model key or add seats on Plan and billing to have AI sort new mail again.', ['#/settings', '#/plan']],
    ['owner', 'plan', '#/plan', 'Add your own model key or upgrade to have AI sort new mail again.', ['#/settings', '#/plan']],
    ['owner', null, null, 'Add your own model key to have AI sort new mail again.', ['#/settings']],
    ['admin', 'plan', null, 'Add your own model key, or ask an Owner of your team for a larger plan or more seats, to have AI sort new mail again.', ['#/settings']],
    ['admin', 'seats', null, 'Add your own model key, or ask an Owner of your team for a larger plan or more seats, to have AI sort new mail again.', ['#/settings']],
    ['member', 'seats', null, 'To have AI sort new mail again sooner, ask an Owner or Admin of your team.', []],
  ] as const)('used up, tells an %s what they can do (more: %s)', async (role, more, upgrade, said, links) => {
    auth.user = { id: 1, email: 'ana@example.com', role };
    daemon(plan(true, upgrade, more));
    render(Review);
    const banner = await screen.findByRole('status');
    expect(banner.textContent!.replace(/\s+/g, ' ').trim().endsWith('keep sorting. ' + said)).toBe(true);
    expect(within(banner).queryAllByRole('link').map((a) => a.getAttribute('href'))).toEqual(links);
  });

  it('is not mentioned while there is some left', async () => {
    daemon(plan(false, '#/settings/plan'));
    render(Review);
    await screen.findByRole('article');
    expect(screen.queryByRole('status')).toBeNull();
  });
});

describe('emails the model failed for', () => {
  const failed = (ids: number[]) => ({ ...queue(ids), undecided: ids.length });

  it.each([
    [[8], 'The AI model could not be reached, so 1 of these emails was not sorted.', '1 email will be sorted again.'],
    [[8, 9], 'The AI model could not be reached, so 2 of these emails were not sorted.', '2 emails will be sorted again.'],
  ])('says how many, and has them sorted again: %j', async (ids, notice, said) => {
    let asked = false;
    const calls = serve((call) => {
      if (call === 'POST /api/review/decide-again') {
        asked = true;
        return [200, { queued: ids.length }];
      }
      return [200, asked ? queue([]) : failed(ids)];
    });
    render(Review);
    const banner = await screen.findByRole('status');
    expect(banner.textContent?.trim()).toContain(notice);
    await fireEvent.click(within(banner).getByRole('button', { name: 'Sort again' }));
    expect(await screen.findByText('All clear')).toBeTruthy();
    expect(calls.map((c) => c.call)).toContain('POST /api/review/decide-again');
    expect(toast.text).toBe(said);
    expect(screen.queryByRole('button', { name: 'Sort again' })).toBeNull();
  });

  it('are not mentioned when there are none', async () => {
    serve(() => [200, queue([8])]);
    render(Review);
    await screen.findByRole('article');
    expect(screen.queryByRole('button', { name: 'Sort again' })).toBeNull();
  });
});

it('shows an email with its answers', async () => {
  serve(() => [200, queue([8])]);
  render(Review);
  const card = within(await screen.findByRole('article'));
  expect(card.getByText('Priya Nair')).toBeTruthy(); // the sender's name, when the email had one
  expect(card.getByText('Best guess: Recruiters · 0.58')).toBeTruthy();
  for (const name of ['Yes, Recruiters', 'Keep in Inbox', 'Apply']) expect(card.getByRole('button', { name })).toBeTruthy();
});

describe('Always do this', () => {
  const tooBroad = "Anyone can have an address at talentbridge.in, so a rule for the whole domain would catch mail from strangers. Make the rule for this sender's address instead.";
  /** The daemon with one email waiting; `broad` makes it refuse a rule for the whole domain. */
  const daemon = (broad = false) =>
    serve((call, body) =>
      call.startsWith('GET')
        ? [200, queue([8])]
        : broad && (body as { always_for?: string }).always_for === 'domain'
          ? [422, error('domain_too_broad', tooBroad, 'always_for')]
          : [200, { batch_id: 8, item: item({ id: 8 }) }],
    );
  const posts = (calls: { call: string; body?: unknown }[]) => calls.filter((c) => c.call.startsWith('POST')).map((c) => c.body);
  const tick = (card: ReturnType<typeof within>) => fireEvent.click(card.getByRole('checkbox', { name: 'Always do this for talentbridge.in' }));

  it('is left out of the answer while the box is not ticked', async () => {
    const calls = daemon();
    render(Review);
    const card = within(await screen.findByRole('article'));
    expect(card.queryByRole('radio')).toBeNull();
    await fireEvent.click(card.getByRole('button', { name: 'Yes, Recruiters' }));
    await waitFor(() => expect(posts(calls)).toEqual([{ rule_id: 3 }]));
  });

  it.each([
    ['the whole domain by default', '', 'domain'],
    ['the address when chosen', 'Only priya@talentbridge.in', 'address'],
  ])('covers %s', async (_name, choose, want) => {
    const calls = daemon();
    render(Review);
    const card = within(await screen.findByRole('article'));
    await tick(card);
    expect((card.getByRole('radio', { name: 'Everyone at talentbridge.in' }) as HTMLInputElement).checked).toBe(true);
    if (choose) await fireEvent.click(card.getByRole('radio', { name: choose }));
    await fireEvent.click(card.getByRole('button', { name: 'Keep in Inbox' }));
    await waitFor(() => expect(posts(calls)).toEqual([{ rule_id: null, always_for: want }]));
  });

  it('a refused domain shows why, falls back to the address and waits for the button', async () => {
    const calls = daemon(true);
    render(Review);
    const card = within(await screen.findByRole('article'));
    await tick(card);
    await fireEvent.click(card.getByRole('button', { name: 'Yes, Recruiters' }));

    expect((await card.findByRole('alert')).textContent).toBe(tooBroad);
    expect((card.getByRole('checkbox', { name: 'Always do this for talentbridge.in' }) as HTMLInputElement).checked).toBe(true);
    expect((card.getByRole('radio', { name: 'Only priya@talentbridge.in' }) as HTMLInputElement).checked).toBe(true);
    expect(posts(calls)).toEqual([{ rule_id: 3, always_for: 'domain' }]);

    await fireEvent.click(card.getByRole('button', { name: 'Yes, Recruiters' }));
    await waitFor(() => expect(posts(calls)[1]).toEqual({ rule_id: 3, always_for: 'address' }));
  });
});

it('offers a Member no sender rule and no new rule: those are the team’s', async () => {
  serve(() => [200, queue([8])]);
  auth.user = { id: 3, email: 'cy@example.com', role: 'member' };
  try {
    render(Review);
    const card = within(await screen.findByRole('article'));
    expect(card.queryByRole('checkbox', { name: /^Always do this/ })).toBeNull();
    expect(card.queryByRole('link', { name: 'Create a rule for emails like this' })).toBeNull();
    expect(card.getByRole('button', { name: 'Keep in Inbox' })).toBeTruthy();
  } finally {
    auth.user = null;
  }
});

it('keeps the rule picked for an email the model had no guess for when the rules and the queue are read again', async () => {
  const guess = inReview(8).decision!;
  const noGuess = () => ({ ...queue([8]), items: [{ ...inReview(8), decision: { ...guess, rule_id: null, rule_name: '' } }] });
  const three = [1, 2, 3].map((id) => ({ id, name: 'Rule ' + id }));
  let list = three;
  const calls = serve((call) => (call.startsWith('GET /api/rules') ? [200, { items: list }] : call === 'GET /api/limits' ? [500, error('internal', 'x')] : [200, noGuess()]));
  await loadRules();
  render(Review);
  const pick = (await screen.findByLabelText('or')) as HTMLSelectElement;
  expect(pick.value).toBe('1');
  await fireEvent.change(pick, { target: { value: '3' } });
  await loadRules();
  await reload();
  await tick();
  expect((screen.getByLabelText('or') as HTMLSelectElement).value).toBe('3');
  await fireEvent.click(screen.getByRole('button', { name: 'Apply' }));
  await waitFor(() => expect(calls.find((c) => c.call.startsWith('POST'))?.body).toMatchObject({ rule_id: 3 }));

  list = three.slice(0, 2); // the rule picked was deleted elsewhere
  await loadRules();
  await tick();
  expect((screen.queryByLabelText('or') as HTMLSelectElement | null)?.value ?? '1').toBe('1');
});
