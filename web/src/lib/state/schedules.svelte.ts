import { onReconnect, subscribe } from '../api/events';
import * as schedulesApi from '../api/schedules';

/** The Cleanups that run by themselves, as the daemon last told of them. */
export const schedules = $state<{ list: schedulesApi.Schedule[]; loaded: boolean; error: string }>({ list: [], loaded: false, error: '' });

let loads = 0;

export async function load() {
  const mine = ++loads;
  try {
    const list = await schedulesApi.list();
    if (mine !== loads) return; // a later load is the newer truth
    schedules.list = list;
    schedules.loaded = true;
    schedules.error = '';
  } catch (e) {
    if (mine === loads) schedules.error = (e as Error).message;
  }
}

const reload = () => {
  if (schedules.loaded) load();
};
// A run ended, or another tab changed one; a changed rule or dry-run pauses one, which the list finds out.
subscribe('schedules.changed', reload);
subscribe('rules.changed', reload);
onReconnect(reload);
