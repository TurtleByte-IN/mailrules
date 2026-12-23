import { subscribe } from '../api/events';
import * as planApi from '../api/plan';
import { load as loadLimits } from './limits.svelte';
import { load as loadSettings } from './settings.svelte';

/**
 * The tenant's plan, in a build that sells plans; null elsewhere and until loaded. `waiting` is
 * true from a completed checkout or an asked change until the daemon reports another plan than the one
 * it was asked from (waitFrom): the plan screen says it waits until then.
 */
export const plan = $state<{ value: planApi.PlanInfo | null; error: string; waiting: boolean }>({ value: null, error: '', waiting: false });

// What a purchase or a change can alter. The status and the dates are left out: a payment retried, or a
// late report about an earlier subscription, is not the answer waited for.
const bought = (p: planApi.PlanInfo) => JSON.stringify([p.plan, p.interval, p.seats, p.subscribed, p.company_sign_in?.add_on]);
let from = '';

function settle() {
  if (plan.waiting && plan.value && bought(plan.value) !== from) plan.waiting = false;
}

/**
 * Waits for the billing service to report another plan than `before`, the one in force when the person
 * asked. The report may have landed already, before the checkout said it completed: then nothing is
 * waited for.
 */
export function waitFrom(before: planApi.PlanInfo) {
  from = bought(before);
  plan.waiting = true;
  settle();
  return load();
}

// The latest load wins: an answer read before the plan changed never replaces one read after.
let asked = 0;

export async function load() {
  const mine = ++asked;
  try {
    const value = await planApi.get();
    if (mine !== asked) return;
    plan.value = value;
    plan.error = '';
    settle();
  } catch (e) {
    if (mine === asked) plan.error = (e instanceof Error && e.message) || 'The daemon did not answer.';
  }
}

/** The plan has ended: nothing is sorted and the daemon refuses changes (403 plan_ended). */
export const readOnly = () => plan.value?.read_only === true;

// The plan changed: what it allows (features in the settings, the limits) changed with it.
subscribe('plan.changed', () => {
  load();
  loadSettings();
  loadLimits();
});
