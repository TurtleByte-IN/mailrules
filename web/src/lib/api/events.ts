// The one EventSource for the app (GET /api/events). State modules subscribe by event
// name and patch their own data.
// The shell calls open() after sign-in. EventSource reconnects by itself and sends
// Last-Event-ID, so the daemon replays what was missed; but not what happened before it was
// restarted, nor more than it keeps. So after a break what the page shows is also read again
// (onReconnect).
// Only a page that is on screen holds a stream: over plain HTTP/1.1 a browser opens six connections to a
// site, all tabs together, and a stream takes one for as long as it is open. With six held, by other tabs or
// by pages left behind that the browser keeps for its Back button, nothing of the app would load any more.
// A page that is shown again opens its stream again and reads what it missed, as after any other break.
import type { components } from './schema';

type Schemas = components['schemas'];

export interface Events {
  'message.processed': Schemas['EventMessageProcessed'];
  'message.review': Schemas['EventMessageReview'];
  'action.undone': Schemas['EventActionUndone'];
  'account.status': Schemas['EventAccountStatus'];
  'batch.progress': Schemas['EventBatchProgress'];
  'check.progress': Schemas['CleanupCheck'];
  'rules.changed': Schemas['EventEmpty'];
  'schedules.changed': Schemas['EventEmpty'];
  'usage.updated': Schemas['EventEmpty'];
  'notifications.changed': Schemas['EventEmpty'];
  'questions.changed': Schemas['EventEmpty'];
  'plan.changed': Schemas['EventEmpty'];
}

// A record, not an array, so the compiler fails when an event is added above and not here.
const names: Record<keyof Events, true> = {
  'message.processed': true,
  'message.review': true,
  'action.undone': true,
  'account.status': true,
  'batch.progress': true,
  'check.progress': true,
  'rules.changed': true,
  'schedules.changed': true,
  'usage.updated': true,
  'notifications.changed': true,
  'questions.changed': true,
  'plan.changed': true,
};

const handlers = new Map<string, Set<(data: never) => void>>();
let source: EventSource | undefined;
// Whether the app wants a stream: between open() and close().
let wanted = false;
let retry: ReturnType<typeof setTimeout> | undefined;
// Whether something may have been missed since the stream was first asked for.
let broken = false;
const afterBreak = new Set<() => void>();

const RETRY_MS = 3000;
const LONGEST_RETRY_MS = 60_000;
let wait = RETRY_MS;

/** Listen for one event; returns the function that stops listening. */
export function subscribe<K extends keyof Events>(name: K, handler: (data: Events[K]) => void) {
  const set = handlers.get(name) ?? new Set();
  handlers.set(name, set);
  set.add(handler);
  return () => void set.delete(handler);
}

/** Hand one event to its subscribers. open() feeds this; tests call it directly. */
export function dispatch<K extends keyof Events>(name: K, data: Events[K]) {
  for (const h of handlers.get(name) ?? []) h(data as never);
}

/** Runs `fn` each time the stream is open again after a break; returns the function that stops it. */
export function onReconnect(fn: () => void) {
  afterBreak.add(fn);
  return () => void afterBreak.delete(fn);
}

export function open() {
  if (wanted) return;
  wanted = true;
  // Opened out of sight, the stream starts when the page is shown: later than what the page loads now.
  broken = document.hidden;
  connect();
}

function connect() {
  if (source || !wanted || document.hidden) return;
  const s = (source = new EventSource('/api/events'));
  for (const name of Object.keys(names) as (keyof Events)[]) {
    s.addEventListener(name, (e) => dispatch(name, JSON.parse((e as MessageEvent).data)));
  }
  s.addEventListener('open', () => {
    wait = RETRY_MS;
    if (!broken) return;
    broken = false;
    for (const fn of afterBreak) fn();
  });
  s.addEventListener('error', () => {
    broken = true;
    // It connects again by itself after a lost connection, but gives up for good when it is answered with
    // an error, as by the proxy in front of a daemon that is restarting.
    if (source !== s || s.readyState !== 2 /* CLOSED */) return;
    retry = setTimeout(() => {
      source = undefined;
      connect();
    }, wait);
    wait = Math.min(wait * 2, LONGEST_RETRY_MS);
  });
}

function disconnect() {
  clearTimeout(retry);
  source?.close();
  source = undefined;
  wait = RETRY_MS;
}

export function close() {
  wanted = false;
  disconnect();
  broken = false;
}

function pause() {
  if (!source) return;
  disconnect();
  broken = true;
}

document.addEventListener('visibilitychange', () => (document.hidden ? pause() : connect()));
// Leaving the page for another address; `pageshow` is coming back to it with the Back button.
addEventListener('pagehide', pause);
addEventListener('pageshow', connect);
