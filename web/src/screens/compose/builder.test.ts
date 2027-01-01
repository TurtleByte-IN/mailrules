import { describe, expect, it } from 'vitest';
import type { Condition, Rule, RuleInput } from '../../lib/api/rules';
import { notifications } from '../../lib/state/notifications.svelte';
import { condText } from '../rules/text';
import { ageProblem, emptyBuilder, english, fromRule, refusedPart, toCondition, toRow, toRule, waits, type Builder, type Row } from './builder';

describe('condition rows', () => {
  it.each<[Row, unknown, string]>([
    [{ field: 'from_domain', op: 'in', value: 'swiggy.in, zomato.com' }, ['swiggy.in', 'zomato.com'], 'from_domain in swiggy.in, zomato.com'],
    [{ field: 'subject', op: 'contains_any', value: 'invoice' }, ['invoice'], 'subject contains_any invoice'],
    [{ field: 'subject', op: 'matches', value: '^Re: (a|b), c' }, '^Re: (a|b), c', 'subject matches ^Re: (a|b), c'],
    [{ field: 'size_kb', op: 'gt', value: '500' }, 500, 'size_kb gt 500'],
    [{ field: 'age_hours', op: 'gt', value: '24', unit: 'hours' }, 24, 'age_hours gt 24'],
    [{ field: 'age_hours', op: 'lt', value: '2', unit: 'days' }, 2, 'age_days lt 2'],
    [{ field: 'has_attachment', op: 'yes', value: '' }, true, 'has_attachment = true'],
    [{ field: 'is_bulk', op: 'no', value: '' }, false, 'is_bulk = false'],
  ])('%j survives the trip to a rule and back', (row, value, text) => {
    const c = toCondition(row);
    expect(c.value).toEqual(value);
    expect(condText(c)).toBe(text);
    expect(toRow(c)).toEqual(row);
  });

  it.each<[Condition, Row]>([
    [{ field: 'header:X-Spam', op: 'exists', value: 'x' }, { field: 'subject', op: 'in', value: 'x' }],
    [{ field: 'subject', op: 'contains', value: 'hi' }, { field: 'subject', op: 'in', value: 'hi' }],
    [{ all: [{ field: 'subject', op: 'in', value: ['x'] }] }, { field: 'subject', op: 'in', value: '' }],
  ])('%j falls back to what the builder offers', (c, row) => {
    expect(toRow(c)).toEqual(row);
  });
});

const full: Builder = {
  ...emptyBuilder(),
  name: 'Invoices',
  match: 'any',
  rows: [
    { field: 'from_domain', op: 'in', value: 'acme.com, bills.io' },
    { field: 'has_attachment', op: 'yes', value: '' },
  ],
  intent: 'An invoice or payment request',
  unless: true,
  folder: 'Finance',
  markRead: true,
  account_id: 2,
  stack: true,
  notify: [3, 5],
};

it('an age needs a number above 0 and every other condition too', () => {
  const age: Row = { field: 'age_hours', op: 'gt', value: '24', unit: 'hours' };
  const sender: Row = { field: 'from_domain', op: 'in', value: 'codes.example' };
  const form = (over: Partial<Builder>) => ({ ...emptyBuilder(), ...over });
  expect(ageProblem(form({ rows: [sender, age] }))).toBe('');
  expect(ageProblem(form({ rows: [sender, { ...age, value: '0' }] }))).toContain('above 0');
  expect(ageProblem(form({ rows: [sender, age], match: 'any' }))).toContain('all conditions');
  expect(ageProblem(form({ rows: [age], match: 'any' }))).toBe('');
  expect(waits(form({ rows: [sender, age] }))).toBe(true);
  expect(waits(form({ rows: [sender, { ...age, op: 'lt' }] }))).toBe(false);
});

describe('builder', () => {
  it('writes the rule the form describes', () => {
    expect(toRule(full)).toMatchObject({
      name: 'Invoices',
      intent: 'An invoice or payment request',
      conditions: {
        any: [
          { field: 'from_domain', op: 'in', value: ['acme.com', 'bills.io'] },
          { field: 'has_attachment', op: 'eq', value: true },
        ],
      },
      exceptions: { all: [{ field: 'replied_before', op: 'eq', value: true }] },
      actions: [{ type: 'move', folder: 'Finance' }, { type: 'read' }],
      account_id: 2,
      stack: true,
    });
  });

  it.each<[string, Partial<Builder>]>([
    ['move and mark read', {}],
    ['archive', { action: 'archive', folder: '', markRead: false }],
    ['trash', { action: 'trash', folder: '', markRead: false }],
    ['trash and mark read', { action: 'trash', folder: '' }],
    ['keep', { action: 'keep', folder: '' }],
    ['keep and flag', { action: 'flag', folder: '' }],
    ['conditions only', { intent: '', unless: false, match: 'all' }],
    ['AI only, no conditions', { rows: [], match: 'all', unless: false }],
    ['a threshold of its own', { min_confidence: 0.9 }],
    ['a drafted reply', { draft: { instruction: 'polite no', read_previous: true } }],
  ])('loads a saved rule back into the same form: %s', (_, change) => {
    const b = { ...full, ...change };
    // The daemon's reply to saving this form, shaped as the contract's Rule.
    const saved: Rule = { ...toRule(b), id: 9, said: '', template: '', priority: 3, model: '', enabled: true, mailbox_removed: false, version: 1, created_at: 1791276732, updated_at: 1791276732, hits_week: 0, last_match_at: null };
    expect(fromRule(saved)).toEqual({ ...b, editingId: 9 });
  });

  it('is a RuleInput once it has its wording, with the destinations it tells', () => {
    const input: RuleInput = { ...toRule(full), said: '', enabled: true };
    expect(Object.keys(input).sort()).toEqual(['account_id', 'actions', 'conditions', 'draft', 'enabled', 'exceptions', 'intent', 'min_confidence', 'name', 'notify', 'said', 'stack']);
    expect(input.notify).toEqual([3, 5]);
    expect(toRule(emptyBuilder()).notify).toEqual([]);
    expect(toRule(emptyBuilder()).draft).toBeNull();
    expect(toRule({ ...full, draft: { instruction: 'polite no', read_previous: false } }).draft).toEqual({ instruction: 'polite no', read_previous: false });
  });

  it('says it drafts a reply', () => {
    expect(english({ ...full, draft: { instruction: '', read_previous: false } })).toMatch(/ · draft a reply\.$/);
  });

  it('names the destinations it tells, leaving out any no longer known', () => {
    notifications.destinations = [3, 4].map((id) => ({ id, name: 'Dest ' + id, kind: 'slack' as const, url: '', address_deleted: false, needs_https: false, created_at: 0, deliveries: [] }));
    try {
      expect(english({ ...full, notify: [3, 5] }, 'me@icloud.com')).toMatch(/ · stacks · only me@icloud\.com · notifies Dest 3\.$/);
    } finally {
      notifications.destinations = [];
    }
  });

  it('leaves out rows with no value and names an unnamed rule', () => {
    const r = toRule({ ...emptyBuilder(), rows: [{ field: 'subject', op: 'in', value: ' ' }], action: 'archive' });
    expect(r).toMatchObject({ name: 'Condition rule', conditions: {}, intent: '', actions: [{ type: 'archive' }] });
  });

  // Only the decision model reads the threshold, so a rule with no "is about" carries none.
  it.each<[string, Partial<Builder>, number | null]>([
    ['is about, own threshold', { min_confidence: 0.9 }, 0.9],
    ['is about, the default', { min_confidence: null }, null],
    ['conditions only, a threshold left from before', { intent: ' ', min_confidence: 0.9 }, null],
  ])('sends the threshold only with "is about": %s', (_, change, want) => {
    expect(toRule({ ...full, ...change }).min_confidence).toBe(want);
  });

  it.each<[Partial<Builder>, string]>([
    [{}, "Emails where the sender domain is acme.com or bills.io or it has an attachment, and that are about an invoice or payment request, unless you've replied to the sender before: move to Finance, mark read · stacks · only me@icloud.com."],
    [{ rows: emptyBuilder().rows, unless: false, stack: false, action: 'trash' }, 'Emails about an invoice or payment request: move to Trash, mark read · only me@icloud.com.'],
    [{ intent: '', unless: false, stack: false, match: 'all', folder: '', markRead: false }, 'Emails where the sender domain is acme.com or bills.io and it has an attachment: move to [folder] · only me@icloud.com.'],
  ])('says it in plain words', (change, want) => {
    expect(english({ ...full, ...change }, 'me@icloud.com')).toBe(want);
  });
});

// Paths as a daemon at contract 0.9 sent them for each refusal.
describe('refusedPart', () => {
  // The empty middle row is not sent, so the daemon's second condition is the form's third row.
  const b: Builder = { ...emptyBuilder(), rows: [{ field: 'from_domain', op: 'in', value: 'a.com' }, { field: 'subject', op: 'in', value: '' }, { field: 'subject', op: 'matches', value: '((' }] };

  it.each<[string, ReturnType<typeof refusedPart>]>([
    ['rules[0].conditions.all[1].op', { part: 'row2', leaf: 'op' }],
    ['rules[0].conditions.any[1].value', { part: 'row2', leaf: 'value' }],
    ['rules[0].conditions.all[0].field', { part: 'row0', leaf: 'field' }],
    ['conditions.all[1].op', { part: 'row2', leaf: 'op' }],
    ['rules[0].conditions.all[5].op', undefined],
    ['rules[0].exceptions.all[0].op', { part: 'unless' }],
    ['rules[0].actions[0].folder', { part: 'folder' }],
    ['rules[0].new_folders[0]', { part: 'folder' }],
    ['rules[0].actions[0].type', { part: 'action' }],
    ['rules[0].actions', { part: 'action' }],
    ['rules[0].min_confidence', { part: 'min_confidence' }],
    ['min_confidence', { part: 'min_confidence' }],
    ['rules[0].name', { part: 'name' }],
    ['rules[0].stack', { part: 'stack' }],
    ['rules[0].account_id', { part: 'account_id' }],
    ['rules[0].notify', { part: 'notify' }],
    ['notify', { part: 'notify' }],
    ['rules[0].draft', { part: 'draft' }],
    ['draft', { part: 'draft' }],
    ['intent', { part: 'intent' }],
    ['rules[0].model', undefined],
    ['rules[0].conditions', undefined],
    ['rules[0]', undefined],
    ['rules', undefined],
  ])('%s', (path, want) => {
    expect(refusedPart(b, path)).toEqual(want);
  });
});
