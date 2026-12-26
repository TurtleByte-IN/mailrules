import { expect, it, vi } from 'vitest';
import { auth } from './auth.svelte';
import { limits } from './limits.svelte';
import { mailboxReturn, reason, setupReturn, startOneClick } from './oneclick';

it.each([
  ['', {}],
  ['added=7', { added: 7 }],
  ['reconnected=3', { reconnected: 3 }],
  ['mailbox_error=exists', { error: 'This mailbox is already connected.' }],
  ['mailbox_error=mismatch', { error: "You signed in as another address than this mailbox's. Reconnect, and sign in as the mailbox's own address." }],
  ['mailbox_error=workspace_only', { error: 'Personal Gmail connects with an app password. Google sign-in is only for Google Workspace accounts whose admin trusts MailRules, so no mailbox was connected.', gmailAppPassword: true }],
  ['mailbox_error=unverified', { error: "Microsoft took the sign-in but won't open the mailbox, so it wasn't connected. For an Outlook.com, Hotmail, Live or MSN address, open Outlook.com, go to Settings → Mail → Forwarding and IMAP, verify your account there, then connect again. For a work address, ask your IT admin to switch IMAP on for your mailbox, then connect again." }],
  ['mailbox_error=something_new', { error: "That sign-in didn't go through, so no mailbox was connected. Try again." }],
  ['added=x', {}],
])('reads %j', (query, want) => {
  expect(JSON.parse(JSON.stringify(mailboxReturn(query)))).toEqual(want);
});

it.each([
  ['owner', 'Choose a larger plan or more seats on Plan and billing, or remove a mailbox or a teammate first.'],
  ['admin', 'Ask an Owner of your team for more room.'],
  ['member', 'Ask an Owner of your team for more room.'],
] as const)('tells a returning %s with no place what they can do', (role, todo) => {
  auth.user = { ...auth.user!, role };
  expect(mailboxReturn('mailbox_error=no_place').error).toBe('Your plan has no room for this mailbox, so it stays stopped. ' + todo);
  auth.user = null;
});

it('tells a returning owner with no place that a payment due comes first, once the limits say so', () => {
  auth.user = { ...auth.user!, role: 'owner' };
  expect(mailboxReturn('mailbox_error=no_place').needsLimits).toBe('no_place');
  limits.value = { mailboxes: null, ai_emails: null, first_cleanup: null, more: null, upgrade_url: null, payment_due: true };
  expect(reason('no_place')).toBe("Your plan has no room for this mailbox, so it stays stopped. Your last payment failed, so your plan can't be made larger yet. Update the payment method on Plan and billing, or remove a mailbox or a teammate first.");
  auth.user = { ...auth.user!, role: 'admin' };
  expect(mailboxReturn('mailbox_error=no_place')).toEqual({ error: 'Your plan has no room for this mailbox, so it stays stopped. Ask an Owner of your team for more room.' });
  auth.user = null;
  limits.value = null;
});

const room = "Your plan has no room for another mailbox, so this one wasn't connected. ";
const over = "Your plan has ended, so the mailbox wasn't connected. ";
it.each([
  ['owner', 'mailbox_limit', null, room + 'Remove a mailbox to connect another.'],
  ['owner', 'mailbox_limit', 5, room + 'Add a seat on Plan and billing for more room, or remove a mailbox first.'],
  ['admin', 'mailbox_limit', null, room + 'Ask an Owner of your team for more room, or remove a mailbox of your own first.'],
  ['member', 'mailbox_limit', null, room + 'Ask an Owner of your team for more room, or remove a mailbox of your own first.'],
  ['owner', 'plan_ended', null, over + 'Subscribe on Plan and billing to connect it.'],
  ['admin', 'plan_ended', null, over + 'Ask an Owner of your team to subscribe, then connect it again.'],
  ['member', 'plan_ended', null, over + 'Ask an Owner of your team to subscribe, then connect it again.'],
] as const)('tells an %s refused with %s (a seat gives %s) what they can do', (role, code, seat_gives, said) => {
  auth.user = { ...auth.user!, role };
  limits.value = { mailboxes: { used: 10, limit: 10, refusal: 'Full.', seat_gives }, ai_emails: null, first_cleanup: null, more: null, upgrade_url: null, payment_due: false };
  const back = mailboxReturn('mailbox_error=' + code);
  expect(back.error).toBe(said);
  expect(!!back.needsLimits).toBe(role === 'owner' && code === 'mailbox_limit');
  auth.user = null;
  limits.value = null;
});

it('takes the answer to a sign-in started from setup back to setup, once', () => {
  vi.stubGlobal('location', { ...window.location, assign: vi.fn() });
  startOneClick('/api/oauth/start?provider=gmail', 'setup');
  expect(window.location.assign).toHaveBeenCalledWith('/api/oauth/start?provider=gmail');
  expect(setupReturn('#/accounts?added=7')).toBe('#/setup?added=7');
  // The note is used up: the next answer stays on Mailboxes.
  expect(setupReturn('#/accounts?added=8')).toBeUndefined();
  vi.unstubAllGlobals();
});

it.each([
  ['#/accounts?mailbox_error=exists', '#/setup?mailbox_error=exists'],
  ['#/accounts?reconnected=3', undefined],
  ['#/accounts', undefined],
  ['#/rules?added=7', undefined],
])('from setup, %s opens %s', (hash, want) => {
  sessionStorage.setItem('mailrules.oneclick.return', 'setup');
  expect(setupReturn(hash)).toBe(want);
  sessionStorage.clear();
});

it('leaves the answer to a sign-in started from Mailboxes on Mailboxes, even after one from setup was given up', () => {
  vi.stubGlobal('location', { ...window.location, assign: vi.fn() });
  startOneClick('/a', 'setup');
  startOneClick('/a', 'accounts');
  expect(setupReturn('#/accounts?added=7')).toBeUndefined();
  vi.unstubAllGlobals();
});
