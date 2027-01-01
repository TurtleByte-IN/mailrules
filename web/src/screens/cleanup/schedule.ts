// How a Cleanup that runs by itself reads on screen: wording from the prototype (MAI-506).
import type { Action, Rule } from '../../lib/api/rules';
import type { Schedule, ScheduleConfig } from '../../lib/api/schedules';
import { TRASH_FOLDER } from '../../lib/api/settings';
import { weekday } from '../../lib/format';
import { ruleAges } from '../rules/text';

/** 14 emails */
export const emails = (n: number) => n.toLocaleString() + (n === 1 ? ' email' : ' emails');

/** 3:00 pm */
export const time = (ts: number) => new Date(ts * 1000).toLocaleTimeString([], { hour: 'numeric', minute: '2-digit' });

/** Today, 3:00 pm · Tomorrow, 9:00 am · Wed 7 Oct, 9:00 am */
export function when(ts: number, now = Date.now()) {
  const at = new Date(ts * 1000).toDateString();
  const off = (days: number) => {
    const d = new Date(now);
    d.setDate(d.getDate() + days);
    return d.toDateString();
  };
  const name = at === off(0) ? 'Today' : at === off(1) ? 'Tomorrow' : at === off(-1) ? 'Yesterday' : weekday(ts, now / 1000);
  return name + ', ' + time(ts);
}

/** How old an email is: 5 minutes, 25 hours, 12 days. */
export function age(received: number | null, now = Date.now() / 1000) {
  if (received === null) return 'Unknown';
  const minutes = Math.max(0, Math.floor((now - received) / 60));
  const [n, unit] = minutes < 60 ? [minutes, 'minute'] : minutes < 72 * 60 ? [Math.floor(minutes / 60), 'hour'] : [Math.floor(minutes / 1440), 'day'];
  return n.toLocaleString() + ' ' + unit + (n === 1 ? '' : 's');
}

/** The browser's time zone, which a new schedule's clock goes by. */
export const zone = () => Intl.DateTimeFormat().resolvedOptions().timeZone || 'UTC';

/** every day at 3:00 pm; names the time zone when it is not this browser's. */
export function often(c: Pick<ScheduleConfig, 'every' | 'at' | 'time_zone'>) {
  if (c.every === 'hour') return 'Every hour';
  const [h, m] = (c.at ?? '').split(':').map(Number);
  const at = new Date(2026, 0, 1, h, m).toLocaleTimeString([], { hour: 'numeric', minute: '2-digit' });
  return 'Every day at ' + at + (c.time_zone === zone() ? '' : ' (' + c.time_zone.replaceAll('_', ' ') + ')');
}

/** The folder a rule's actions move an email to, or '' when they leave it where it is. */
export function destination(actions: Action[], toFolder: boolean) {
  for (const a of actions) {
    if (a.type === 'move') return a.folder ?? '';
    if (a.type === 'archive') return 'Archive';
    if (a.type === 'trash') return toFolder ? TRASH_FOLDER : 'Trash';
    if (a.type === 'junk') return 'Junk';
  }
  return '';
}

/** 12 emails move to MailRules Trash and 2 emails are marked, not moved */
export function moves(to: string[]) {
  const count = new Map<string, number>();
  for (const d of to) count.set(d, (count.get(d) ?? 0) + 1);
  return [...count].map(([d, n]) => emails(n) + (d ? (n === 1 ? ' moves' : ' move') + ' to ' + d : (n === 1 ? ' is' : ' are') + ' marked, not moved')).join(' and ') || 'no emails to move yet';
}

/** Every hour, move Login codes older than 2 hours to MailRules Trash. */
export function sentence(c: Schedule, rules: Rule[], dry: boolean, toFolder: boolean) {
  const parts = c.rule_ids.map((id) => {
    const r = rules.find((x) => x.id === id);
    if (!r) return 'a deleted rule';
    const ages = ruleAges(r).join(' and ');
    const to = destination(r.actions, toFolder);
    return r.name + (ages ? ' ' + ages : '') + (to ? (dry ? ' would move to ' : ' to ') + to : ' in place');
  });
  return `${often(c)}, ${dry ? 'record which' : 'move'} ${parts.join(' and ')}.`;
}
