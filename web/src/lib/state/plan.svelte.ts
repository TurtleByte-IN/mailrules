import { subscribe } from '../api/events';
import * as planApi from '../api/plan';
import { load as loadLimits } from './limits.svelte';
import { load as loadSettings } from './settings.svelte';

/**
 * The tenant's plan, in a build that sells plans; null elsewhere and until loaded. `waiting` is
 * true from a completed checkout or an asked change until the daemon reports what was asked for
 * (waitFor): the plan screen says it waits until then.
 */
export const plan = $state<{ value: planApi.PlanInfo | null; error: string; waiting: boolean }>({ value: null, error: '', waiting: false });

/** What a purchase or a change asks for: a plan with its period and seats, or the company sign-in add-on on or off. */
export type Asked = planApi.PlanChoice | { add_on: boolean };

// What a purchase or a change can alter. The status and the dates are left out: a payment retried
// changes them, and is no answer to what was asked.
const terms = (p: planApi.PlanInfo) => JSON.stringify([p.plan, p.interval, p.seats, p.subscribed, p.company_sign_in?.add_on]);

const isWhatWasAsked = (p: planApi.PlanInfo, a: Asked) =>
  'add_on' in a
    ? p.company_sign_in?.add_on === a.add_on
    : p.subscribed && p.plan === a.plan && p.interval === a.interval && (a.seats === undefined || p.seats === a.seats);

// How long the notice stays once a subscription is reported that is not the one asked for. It may be
// about something else (a seat given back) with the answer still to come, or be the answer, slightly
// different (another seat count), after which nothing more comes.
const OTHER_ANSWER_MS = 5 * 60_000;

let wait: { before: planApi.PlanInfo; asked: Asked; timer?: ReturnType<typeof setTimeout> } | null = null;

function stopWaiting() {
  clearTimeout(wait?.timer);
  wait = null;
  plan.waiting = false;
}

function settle() {
  const now = plan.value;
  if (!wait || !now) return;
  if (isWhatWasAsked(now, wait.asked)) return stopWaiting();
  // A trial that ends is no answer to a checkout: only a subscription is.
  const subscription = now.subscribed || wait.before.subscribed;
  if (subscription && terms(now) !== terms(wait.before)) wait.timer ??= setTimeout(stopWaiting, OTHER_ANSWER_MS);
}

/**
 * Waits for the billing service to report `asked`; `before` is the plan in force when the person asked.
 * The report may have landed already, before the checkout said it completed: then nothing is waited for.
 */
export function waitFor(before: planApi.PlanInfo, asked: Asked) {
  stopWaiting();
  wait = { before, asked };
  plan.waiting = true;
  settle();
  return load();
}

// The latest load wins: an answer read before the plan changed never replaces one read after.
let loads = 0;

export async function load() {
  const mine = ++loads;
  try {
    const value = await planApi.get();
    if (mine !== loads) return;
    plan.value = value;
    plan.error = '';
    settle();
  } catch (e) {
    if (mine === loads) plan.error = (e instanceof Error && e.message) || 'The daemon did not answer.';
  }
}

/** The plan has ended: nothing is sorted and the daemon refuses changes (403 plan_ended). */
export const readOnly = () => plan.value?.read_only === true;

/** A payment is due: until it is made, the billing service refuses every change of the plan. */
export const paymentDue = () => plan.value?.status === 'past_due';

/**
 * An Owner's plan has ended, or is one for a single person (it has no seats), with other people, or
 * invitations, still in the team: Members is offered so that they can remove them, which that plan, or
 * a smaller one (409 downgrade_refused until then), needs.
 */
export const teamToShrink = () => plan.value?.seats == null && (plan.value?.seats_used ?? 0) > 1;

// The plan changed: what it allows (features in the settings, the limits) changed with it.
subscribe('plan.changed', () => {
  load();
  loadSettings();
  loadLimits();
});
