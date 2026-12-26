import type { ActivityItem, FixRequest } from '../api/activity';
import { subscribe } from '../api/events';
import { ApiError } from '../api/client';
import * as reviewApi from '../api/review';
import { failed, outcome, refused, upsert } from './activity.svelte';
import { badges } from './badges.svelte';
import { flash } from './toast.svelte';

export const review = $state({
  list: [] as ActivityItem[],
  /** Cursor of the next page; null at the end of the queue. */
  next: null as string | null,
  /** The size of the whole queue, loaded or not. */
  total: 0,
  /** How many of the whole queue `decideAgain` would take: the decision model failed for them. */
  undecided: 0,
  /** False until the first page has arrived. */
  loaded: false,
  error: '',
});

// The nav count is the size of the whole queue; every change to it goes through here.
function set(list: ActivityItem[], total: number) {
  review.list = list;
  review.total = badges['/review'] = total;
}

const drop = (id: number) => {
  if (review.list.some((x) => x.id === id)) set(review.list.filter((x) => x.id !== id), review.total - 1);
  if (review.undecided) recount();
};

// Which emails `decideAgain` takes depends on what a row does not tell (an action once tried, the mailbox's state), so
// the daemon counts them: once for all the changes of a moment.
let counting: ReturnType<typeof setTimeout> | undefined;
// Answers may come out of order when the daemon is slow: one asked for earlier than the one shown is dropped.
let asked = 0;
let shown = 0;
function showCount(ask: number, undecided: number) {
  if (ask < shown) return;
  shown = ask;
  review.undecided = undecided;
}
function recount() {
  if (!review.loaded || counting) return;
  counting = setTimeout(async () => {
    counting = undefined;
    const ask = ++asked;
    try {
      showCount(ask, (await reviewApi.counts()).undecided);
    } catch {
      // The count stays as it was until the next change or load.
    }
  }, 300);
}

/** The first page of the queue. */
export const load = () => read(0);

/** The queue as far down as it was read, again. */
export const reload = () => read(review.list.length);

async function read(atLeast: number) {
  const ask = ++asked;
  try {
    let page = await reviewApi.list();
    const items = page.items;
    while (page.next_cursor && items.length < atLeast) {
      page = await reviewApi.list(page.next_cursor);
      items.push(...page.items);
    }
    set(items, page.total);
    review.next = page.next_cursor;
    showCount(ask, page.undecided);
    review.loaded = true;
    review.error = '';
  } catch (e) {
    review.error = e instanceof Error ? e.message : String(e);
  }
}

export async function loadMore() {
  try {
    const page = await reviewApi.list(review.next);
    set([...review.list, ...page.items.filter((i) => !review.list.some((x) => x.id === i.id))], page.total);
    review.next = page.next_cursor;
  } catch (e) {
    failed(e);
  }
}

/** Has the emails the decision model failed for decided again; they leave the queue, and any that fail once more come back. */
export async function decideAgain() {
  try {
    const { queued } = await reviewApi.decideAgain();
    await load();
    flash(`${queued.toLocaleString()} ${queued === 1 ? 'email' : 'emails'} will be sorted again.`);
  } catch (e) {
    failed(e);
  }
}

/**
 * ruleId null means keep in Inbox; alwaysFor also stores a sender rule for the address or the whole domain.
 * Resolves with the daemon's message when it refuses the domain, and with '' otherwise.
 */
export async function resolve(id: number, ruleId: number | null, alwaysFor?: FixRequest['always_for']) {
  try {
    const { item } = await reviewApi.resolve(id, { rule_id: ruleId, always_for: alwaysFor });
    drop(id);
    // The daemon also sends this row as message.processed; applying it twice is harmless.
    upsert(item);
    flash(ruleId === null ? 'Kept in Inbox' : 'Done: ' + outcome(item));
    return '';
  } catch (e) {
    // Moved or deleted in another mail app: the daemon took it off the queue, and says so.
    if (e instanceof ApiError && e.code === 'message_gone') drop(id);
    return refused(e);
  }
}

subscribe('message.review', (item) => {
  if (review.list.some((x) => x.id === item.id)) return;
  if (item.decision?.model_failed) recount();
  set([item, ...review.list], review.total + 1);
});
// Settled from the feed or from another window: it is no longer waiting.
subscribe('message.processed', (item) => {
  if (item.state !== 'review') drop(item.id);
});
// A mailbox that is not live keeps its emails out of the count.
subscribe('account.status', recount);
