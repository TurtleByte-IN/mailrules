import * as activityApi from '../api/activity';
import { hosted, settings } from './settings.svelte';

// The request to star MailRules on GitHub. Only self-hosted MailRules asks. Nothing here talks to
// GitHub: the star is a plain link, and the answer stays in this browser's localStorage.

export const KEY = 'mailrules.star';

function answered() {
  try {
    return localStorage.getItem(KEY) !== null;
  } catch {
    // Storage can be off (private mode): then it is asked again after a reload.
    return false;
  }
}

export const star = $state({
  /** Whether the request was closed, or a star link pressed, in this browser. It is then over for good. */
  done: answered(),
  /** Emails MailRules acted on in the last 30 days, dry-run left out; 0 until known. */
  sorted: 0,
});

/** Settings that have not arrived read as self-hosted, so this waits for them: the hosted service must never show a star. */
export const starShown = () => settings.loaded && !hosted();

export function finish() {
  star.done = true;
  try {
    localStorage.setItem(KEY, 'done');
  } catch {
    // Not saved; it still counts until the page is reloaded.
  }
}

export async function loadSorted() {
  try {
    star.sorted = (await activityApi.summary('month')).counts.acted;
  } catch {
    // No number, no request. Overview reports on its own numbers.
  }
}
