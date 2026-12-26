// The one EventSource for the app (GET /api/events). State modules subscribe by event
// name and patch their own data.
// The shell calls open() after sign-in. EventSource reconnects by itself and sends
// Last-Event-ID, so the daemon replays what was missed; but not what happened before it was
// restarted, nor more than it keeps. So after a break what the page shows is also read again
// (onReconnect).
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
  'usage.updated': true,
  'notifications.changed': true,
  'questions.changed': true,
  'plan.changed': true,
};

const handlers = new Map<string, Set<(data: never) => void>>();
let source: EventSource | undefined;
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
  if (source) return;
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
      open();
    }, wait);
    wait = Math.min(wait * 2, LONGEST_RETRY_MS);
  });
}

export function close() {
  clearTimeout(retry);
  source?.close();
  source = undefined;
  broken = false;
  wait = RETRY_MS;
}
