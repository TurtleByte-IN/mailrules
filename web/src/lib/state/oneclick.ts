// Where a one-click sign-in sends the browser back to: #/accounts?added=<id> (the wizard
// goes on at Rules), ?reconnected=<id>, or ?mailbox_error=<code> when it failed. The
// codes are ext.Mailbox* in the daemon.

import { isOwner } from './auth.svelte';
import { limits } from './limits.svelte';

const failed = "That sign-in didn't go through, so no mailbox was connected. Try again.";

const messages: Record<string, string> = {
  refused: failed,
  unavailable: "We couldn't reach the provider's sign-in. Try again in a minute.",
  exists: 'This mailbox is already connected.',
  mismatch: "You signed in as another address than this mailbox's. Reconnect, and sign in as the mailbox's own address.",
  connect_failed: "The mail server didn't accept the sign-in, so the mailbox wasn't connected. Check that IMAP is switched on for the account, then try again.",
  unverified:
    "Microsoft took the sign-in but won't open the mailbox, so it wasn't connected. For an Outlook.com, Hotmail, Live or MSN address, open Outlook.com, go to Settings → Mail → Forwarding and IMAP, verify your account there, then connect again. For a work address, ask your IT admin to switch IMAP on for your mailbox, then connect again.",
  workspace_only:
    'Personal Gmail connects with an app password. Google sign-in is only for Google Workspace accounts whose admin trusts MailRules, so no mailbox was connected.',
};

/**
 * Why a mailbox whose owner is back stays stopped, with what the signed-in person can do about it. Only the
 * loaded limits tell whether a payment is due, until which no plan can be made larger.
 */
const noPlace = () =>
  'Your plan has no room for this mailbox, so it stays stopped. ' +
  (!isOwner()
    ? 'Ask an Owner of your team for more room.'
    : limits.value?.payment_due
      ? "Your last payment failed, so your plan can't be made larger yet. Update the payment method on Plan and billing, or remove a mailbox or a teammate first."
      : 'Choose a larger plan or more seats on Plan and billing, or remove a mailbox or a teammate first.');

/** Why the plan took no new mailbox, with what the signed-in person can do. Only the loaded limits tell whether a seat makes room. */
const noRoom = () =>
  "Your plan has no room for another mailbox, so this one wasn't connected. " +
  (!isOwner()
    ? 'Ask an Owner of your team for more room, or remove a mailbox of your own first.'
    : limits.value?.mailboxes?.seat_gives
      ? 'Add a seat on Plan and billing for more room, or remove a mailbox first.'
      : 'Remove a mailbox to connect another.');

const planEnded = () =>
  "Your plan has ended, so the mailbox wasn't connected. " +
  (isOwner() ? 'Subscribe on Plan and billing to connect it.' : 'Ask an Owner of your team to subscribe, then connect it again.');

const byRole: Record<string, () => string> = { no_place: noPlace, mailbox_limit: noRoom, plan_ended: planEnded };

/** Why a sign-in failed, by the code it came back with, as a sentence for the signed-in person. */
export const reason = (code: string) => (Object.hasOwn(byRole, code) ? byRole[code]() : Object.hasOwn(messages, code) ? messages[code] : failed);

export interface MailboxReturn {
  /** The mailbox just added: the wizard opens at its Rules step for it. */
  added?: number;
  /** The mailbox just signed in again. */
  reconnected?: number;
  /** Why the sign-in failed, as a sentence to show (a code it does not know reads as refused). */
  error?: string;
  /** The code of an error that says to an Owner what they can buy: load the limits, then ask `reason` again, before it is shown. */
  needsLimits?: string;
  /** A personal Google account tried the Google Workspace sign-in: the wizard opens at Gmail's app-password guide. */
  gmailAppPassword?: boolean;
}

/** Reads what a one-click sign-in came back with from the route's query string. */
export function mailboxReturn(query: string): MailboxReturn {
  const q = new URLSearchParams(query);
  const code = q.get('mailbox_error');
  return {
    added: Number(q.get('added')) || undefined,
    reconnected: Number(q.get('reconnected')) || undefined,
    error: code === null ? undefined : reason(code),
    needsLimits: code && ['mailbox_limit', 'no_place'].includes(code) && isOwner() ? code : undefined,
    gmailAppPassword: code === 'workspace_only' || undefined,
  };
}

// The daemon always sends the browser back to #/accounts (ext.Host.MailboxAdded/MailboxFailed). A sign-in
// started from first-run setup leaves a note in this tab's session storage, which survives the trip to the
// provider, so the app takes the answer on to /setup instead.
const hintKey = 'mailrules.oneclick.return';

/** Leaves for the provider's sign-in at `url`, noting where the answer should go: first-run setup or Mailboxes. */
export function startOneClick(url: string, from: 'setup' | 'accounts') {
  try {
    if (from === 'setup') sessionStorage.setItem(hintKey, 'setup');
    else sessionStorage.removeItem(hintKey);
  } catch {
    // No session storage: the answer lands on Mailboxes, which also goes on at Rules.
  }
  window.location.assign(url);
}

/**
 * For the address the app opens at (`hash`, as location.hash): when it is a one-click answer
 * (#/accounts?…) to a sign-in started from setup, the same answer at #/setup; otherwise undefined.
 * The note is used once.
 */
export function setupReturn(hash: string): string | undefined {
  const m = /^#\/accounts\?(.+)$/.exec(hash);
  if (!m) return undefined;
  const r = mailboxReturn(m[1]);
  if (!r.added && !r.error) return undefined;
  try {
    const from = sessionStorage.getItem(hintKey);
    sessionStorage.removeItem(hintKey);
    return from === 'setup' ? '#/setup?' + m[1] : undefined;
  } catch {
    return undefined;
  }
}
