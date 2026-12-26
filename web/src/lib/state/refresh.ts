import { accounts, load as loadAccounts } from './accounts.svelte';
import { activity, loadStats, reload as reloadActivity } from './activity.svelte';
import { limits, load as loadLimits } from './limits.svelte';
import { load as loadNotifications, notifications } from './notifications.svelte';
import { load as loadOverview, overview } from './overview.svelte';
import { load as loadPlan } from './plan.svelte';
import { load as loadQuestions } from './questions.svelte';
import { reload as reloadReview, review } from './review.svelte';
import { load as loadRules, rules } from './rules.svelte';
import { load as loadSettings, settings } from './settings.svelte';
import { load as loadUsage, usage } from './usage.svelte';

/**
 * Reads again what the page has loaded and events keep up to date, after the event stream was broken: what
 * happened meanwhile may never be told (the daemon was restarted, a plan was bought). Lists are read
 * as far down as they were. Cleanup is left out: it asks for a check or a sort that is running by itself.
 */
export function refresh() {
  loadSettings();
  if (settings.value.features.billing) loadPlan();
  if (limits.value) loadLimits();
  if (accounts.loaded) loadAccounts();
  if (rules.loaded) loadRules();
  if (review.loaded) reloadReview();
  if (activity.loaded) reloadActivity();
  if (activity.stats) loadStats();
  if (overview.stats) loadOverview();
  if (usage.status === 'ready') loadUsage();
  if (notifications.loaded) loadNotifications();
  loadQuestions();
}
