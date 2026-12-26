import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { Invitation, Member, Role } from '../lib/api/members';
import { dispatch } from '../lib/api/events';
import { error, serve } from '../lib/state/activity.fixtures';
import { auth } from '../lib/state/auth.svelte';
import { plan } from '../lib/state/plan.svelte';
import Members from './Members.svelte';

const member = (id: number, email: string, role: Role, you = false): Member => ({ id, email, role, joined_at: 1791000000, you });
const invitation = (id: number, email: string, role: Role = 'member'): Invitation => ({
  id, email, role, invited_by: 'ana@example.com', created_at: 1791000000, expires_at: 1791604800, accepted_at: null,
});

const people = [member(1, 'ana@example.com', 'owner'), member(2, 'ben@example.com', 'admin'), member(3, 'cy@example.com', 'member')];

/** A daemon with this team and these seats; `other` answers every call besides the two lists. */
function daemon(you: number, other: (call: string, body: unknown) => [number, unknown?] = () => [404], seats: { used: number; limit: number | null; max: number | null; price: string | null } = { used: 4, limit: 5, max: null, price: null }) {
  const team = { members: people.map((m) => ({ ...m, you: m.id === you })), seats };
  auth.user = { id: you, email: people[you - 1].email, role: people[you - 1].role };
  return serve((call, body) => {
    if (call === 'GET /api/members') return [200, team];
    if (call === 'GET /api/invitations') return [200, { invitations: [invitation(9, 'dee@example.com')] }];
    return other(call, body);
  });
}
const list = () => screen.findByRole('region', { name: 'Team members' });

afterEach(() => {
  vi.unstubAllGlobals();
  auth.user = null;
});

it('lists everyone with their role and joined date, marks you, and counts the seats', async () => {
  daemon(2);
  render(Members);
  const region = await list();
  expect(region.textContent).toContain('ana@example.com');
  expect(region.textContent).toContain('cy@example.com');
  expect(within(region).getByText('You').parentElement!.textContent).toContain('ben@example.com');
  expect(screen.getByText(/4 of 5 seats used/)).toBeTruthy();
});

describe('an Admin', () => {
  it('changes a member’s role but not an Owner’s, and is offered no Owner role', async () => {
    const calls = daemon(2, (call) => (call === 'PATCH /api/members/3' ? [200, { member: member(3, 'cy@example.com', 'admin') }] : [404]));
    render(Members);
    await list();
    expect(screen.queryByLabelText('Role of ana@example.com')).toBeNull();
    const select = screen.getByLabelText('Role of cy@example.com') as HTMLSelectElement;
    expect([...select.options].map((o) => o.value)).toEqual(['admin', 'member']);
    expect([...(screen.getByLabelText('Role') as HTMLSelectElement).options].map((o) => o.value)).toEqual(['admin', 'member']);

    await fireEvent.change(select, { target: { value: 'admin' } });
    await waitFor(() => expect(calls.find((c) => c.call === 'PATCH /api/members/3')?.body).toEqual({ role: 'admin' }));
  });

  it('removes someone after confirming, but never themselves', async () => {
    const calls = daemon(2, (call) => (call === 'DELETE /api/members/3' ? [204] : [404]));
    render(Members);
    await list();
    expect(screen.queryByRole('button', { name: 'Remove ben@example.com' })).toBeNull();
    await fireEvent.click(screen.getByRole('button', { name: 'Remove cy@example.com' }));
    expect(calls.some((c) => c.call === 'DELETE /api/members/3')).toBe(false);
    await fireEvent.click(screen.getByRole('button', { name: 'Yes, remove them' }));
    await waitFor(() => expect(calls.some((c) => c.call === 'DELETE /api/members/3')).toBe(true));
  });

  it('invites by email with a role, and shows the daemon’s refusal as it is', async () => {
    let reply: [number, unknown] = [409, error('seat_limit', 'Every seat of your plan is taken. Add seats in Plan and billing, or remove someone.')];
    const calls = daemon(2, (call) => (call === 'POST /api/invitations' ? reply : [404]));
    render(Members);
    await list();
    await fireEvent.input(screen.getByLabelText('Email'), { target: { value: ' eve@example.com ' } });
    await fireEvent.change(screen.getByLabelText('Role'), { target: { value: 'admin' } });
    await fireEvent.click(screen.getByRole('button', { name: 'Send invitation' }));
    expect((await screen.findByRole('alert')).textContent).toBe('Every seat of your plan is taken. Add seats in Plan and billing, or remove someone.');
    expect(calls.find((c) => c.call === 'POST /api/invitations')?.body).toEqual({ email: 'eve@example.com', role: 'admin' });

    reply = [201, { invitation: invitation(10, 'eve@example.com', 'admin') }];
    await fireEvent.click(screen.getByRole('button', { name: 'Send invitation' }));
    const invites = screen.getByRole('region', { name: 'Invitations' });
    expect(await within(invites).findByText('eve@example.com')).toBeTruthy();
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('revokes an invitation, and offers the audit log as CSV and JSON', async () => {
    const calls = daemon(2, (call) => (call === 'DELETE /api/invitations/9' ? [204] : [404]));
    render(Members);
    await fireEvent.click(await screen.findByRole('button', { name: 'Revoke the invitation to dee@example.com' }));
    await waitFor(() => expect(screen.queryByText('dee@example.com')).toBeNull());
    expect(calls.some((c) => c.call === 'DELETE /api/invitations/9')).toBe(true);
    expect(screen.getByRole('link', { name: 'Download CSV' }).getAttribute('href')).toBe('/api/audit?format=csv');
    expect(screen.getByRole('link', { name: 'Download JSON' }).getAttribute('href')).toBe('/api/audit?format=json');
  });

  it('says an invitation past the paid seats adds one, at its price, and that removing gives it back', async () => {
    const calls = daemon(2, (call) => (call === 'POST /api/invitations' ? [201, { invitation: invitation(10, 'eve@example.com') }] : [404]), { used: 5, limit: 5, max: 20, price: '$8 a seat a month' });
    render(Members);
    await list();
    const form = screen.getByRole('button', { name: 'Add a seat and send' }).closest('form')!;
    expect(form.textContent).toContain('this invitation adds one to your plan at once: $8 a seat a month, charged now for the rest of the billing period');
    expect(form.textContent).toContain('credited on your next bill');
    await fireEvent.click(screen.getByRole('button', { name: 'Remove cy@example.com' }));
    expect(screen.getByRole('alertdialog').textContent).toContain("Your plan's seats then come down to those in use, credited on your next bill.");

    await fireEvent.input(screen.getByLabelText('Email'), { target: { value: 'eve@example.com' } });
    await fireEvent.click(screen.getByRole('button', { name: 'Add a seat and send' }));
    await waitFor(() => expect(calls.some((c) => c.call === 'POST /api/invitations')).toBe(true));
  });

  it.each([
    ['Owner', 1, "Every seat is taken, and your last payment failed, so no seat can be added yet. Update the payment method on Plan and billing, or revoke an invitation or remove a member first."],
    ['Admin', 2, "Every seat is taken, and the last payment for your team's plan failed, so no seat can be added yet. Ask an Owner of your team to update the payment method, or revoke an invitation or remove a member first."],
  ])('tells an %s that no seat can be added while a payment is due', async (_, you, said) => {
    plan.value = { plan: 'team', status: 'past_due', read_only: false, seats: 5 } as typeof plan.value;
    daemon(you, undefined, { used: 5, limit: 5, max: 20, price: '$8 a seat a month' });
    render(Members);
    await list();
    expect(screen.queryByRole('button', { name: 'Add a seat and send' })).toBeNull();
    const form = screen.getByRole('button', { name: 'Send invitation' }).closest('form')!;
    expect(form.textContent!.replace(/\s+/g, ' ')).toContain(said + ' An invitation expires after 7 days.');
    expect(form.textContent).not.toContain('charged now');
    plan.value = null;
  });

  it('offers no more seats once the team has the most its plan sells', async () => {
    daemon(2, undefined, { used: 20, limit: 20, max: 20, price: '$8 a seat a month' });
    render(Members);
    await screen.findByText(/20 of 20 seats used/);
    expect(screen.queryByRole('button', { name: 'Add a seat and send' })).toBeNull();
    expect(screen.getByRole('button', { name: 'Send invitation' }).closest('form')!.textContent).not.toContain('charged now');
  });

  it('says that an invitation adds a seat once the one just freed was given back', async () => {
    const seats = { used: 4, limit: 5, max: 20, price: '$8 a seat a month' };
    daemon(2, undefined, seats);
    render(Members);
    await list();
    expect(screen.getByRole('button', { name: 'Send invitation' })).toBeTruthy();
    seats.limit = 4;
    dispatch('plan.changed', {});
    const button = await screen.findByRole('button', { name: 'Add a seat and send' });
    expect(button.closest('form')!.textContent).toContain('charged now for the rest of the billing period');
  });

  it('says nothing of adding a seat while one is free', async () => {
    daemon(2, undefined, { used: 4, limit: 5, max: 20, price: '$8 a seat a month' });
    render(Members);
    await list();
    expect(screen.getByRole('button', { name: 'Send invitation' }).closest('form')!.textContent).toContain('The invitation takes a seat.');
  });
});

it('lets an Owner change an Owner and hand out the Owner role', async () => {
  daemon(1);
  render(Members);
  await list();
  expect(screen.getByLabelText('Role of ana@example.com')).toBeTruthy();
  expect([...(screen.getByLabelText('Role of cy@example.com') as HTMLSelectElement).options].map((o) => o.value)).toEqual(['owner', 'admin', 'member']);
});

it('shows a refused role change and puts the role back', async () => {
  daemon(1, () => [409, error('last_owner', 'Your team needs at least one Owner. Make someone else an Owner first.')]);
  render(Members);
  await list();
  const select = screen.getByLabelText('Role of ana@example.com') as HTMLSelectElement;
  await fireEvent.change(select, { target: { value: 'admin' } });
  expect((await screen.findByRole('alert')).textContent).toBe('Your team needs at least one Owner. Make someone else an Owner first.');
  expect(select.value).toBe('owner');
});

it('shows a Member the team read-only, and asks for no invitations', async () => {
  const calls = daemon(3);
  render(Members);
  await list();
  expect(screen.queryByRole('combobox')).toBeNull();
  expect(screen.queryByRole('button', { name: /^Remove/ })).toBeNull();
  expect(screen.queryByRole('region', { name: 'Invitations' })).toBeNull();
  expect(screen.queryByRole('link', { name: 'Download CSV' })).toBeNull();
  expect(screen.getByText('An Owner or Admin of your team invites people and changes roles.')).toBeTruthy();
  expect(calls.some((c) => c.call === 'GET /api/invitations')).toBe(false);
});

describe.each([
  ['has ended', { plan: 'ended', read_only: true, seats: null, seats_used: 4 }],
  ['is for one person, with more people in it', { plan: 'pro', read_only: false, seats: null, seats_used: 4 }],
] as const)('an Owner whose plan %s', (_what, current) => {
  afterEach(() => {
    plan.value = null;
  });

  it('can remove people and revoke invitations, and is offered nothing else', async () => {
    plan.value = current as unknown as typeof plan.value;
    const calls = daemon(1, (call) => (call.startsWith('DELETE ') ? [204] : [404]), { used: 4, limit: 1, max: null, price: null });
    render(Members);
    const region = await list();
    expect(screen.getByText(/^4 seats used, invitations waiting included\./)).toBeTruthy();
    expect(within(region).queryByRole('combobox')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Send invitation' })).toBeNull();
    expect(screen.queryByRole('region', { name: 'Audit log' })).toBeNull();

    await fireEvent.click(screen.getByRole('button', { name: 'Remove cy@example.com' }));
    expect(calls.some((c) => c.call.startsWith('DELETE '))).toBe(false);
    await fireEvent.click(screen.getByRole('button', { name: 'Yes, remove them' }));
    await waitFor(() => expect(calls.some((c) => c.call === 'DELETE /api/members/3')).toBe(true));
    await fireEvent.click(screen.getByRole('button', { name: 'Revoke the invitation to dee@example.com' }));
    await waitFor(() => expect(calls.some((c) => c.call === 'DELETE /api/invitations/9')).toBe(true));
  });
});
