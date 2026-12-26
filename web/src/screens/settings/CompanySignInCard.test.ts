import { render, screen } from '@testing-library/svelte';
import { afterEach, expect, it } from 'vitest';
import { plan } from '../../lib/state/plan.svelte';
import CompanySignInCard from './CompanySignInCard.svelte';

afterEach(() => (plan.value = null));

const first = "Your last payment failed, so your plan can't be changed yet. Update the payment method on Plan and billing, then ";
it.each([
  ['pro', 10, 'It is part of the Team plan: included from 10 seats, or as an add-on for $180 a month below that. ', 'Choose Team on Plan and billing.', first + 'choose Team there.'],
  ['pro', null, 'It is part of the Team plan, as an add-on for $180 a month. ', 'Choose Team on Plan and billing.', first + 'choose Team there.'],
  ['team', 10, 'It comes with the Team plan from 10 seats, and your plan has 3. ', 'Add it on Plan and billing for $180 a month, or buy more seats.', first + 'add it there for $180 a month, or buy more seats.'],
  ['team', null, '', 'Add it to your Team plan on Plan and billing, for $180 a month.', 'It is an add-on to your Team plan, for $180 a month. ' + first + 'add it there.'],
])('says on %s (included from %s seats) how to get it, and what comes first while a payment is due', async (id, included_seats, what, how, due) => {
  const on = (status: string) =>
    (plan.value = { plan: id, status, interval: 'month', seats: 3, company_sign_in: { allowed: false, add_on: false, included_seats, ends_at: null },
      plans: [{ id: 'team', company_sign_in: { included_seats, prices: { month: '$180 a month' } } }] } as unknown as typeof plan.value);
  on('active');
  render(CompanySignInCard);
  expect(screen.getByText(what + how)).toBeTruthy();
  on('past_due');
  expect(await screen.findByText(what + due)).toBeTruthy();
});
