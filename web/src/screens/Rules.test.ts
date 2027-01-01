import { cleanup, fireEvent, render, screen, within } from '@testing-library/svelte';
import { tick } from 'svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { Destination } from '../lib/api/notifications';
import type { Rule } from '../lib/api/rules';
import { auth } from '../lib/state/auth.svelte';
import { notifications } from '../lib/state/notifications.svelte';
import { load, rules } from '../lib/state/rules.svelte';
import { settings } from '../lib/state/settings.svelte';
import { toast } from '../lib/state/toast.svelte';
import Rules from './Rules.svelte';

// A rule as GET /api/rules returns it.
const rule = (id: number, name: string): Rule => ({
  id,
  account_id: null,
  name,
  said: '',
  template: '',
  intent: '',
  conditions: { all: [{ field: 'from_domain', op: 'in', value: ['swiggy.in'] }] },
  exceptions: {},
  actions: [{ type: 'move', folder: name }],
  priority: id,
  stack: false,
  model: '',
  min_confidence: null,
  enabled: true,
  version: 1,
  created_at: 1791276732,
  updated_at: 1791276732,
  hits_week: 3,
  mailbox_removed: false,
  notify: [],
  draft: null,
  last_match_at: null,
});

/** Answers every request with [status, body]. */
function respond(status: number, body: unknown) {
  const fetchMock = vi.fn(async (_url: string, _init: RequestInit) => new Response(JSON.stringify(body), { status }));
  vi.stubGlobal('fetch', fetchMock);
  return fetchMock;
}

beforeEach(() => {
  Object.assign(rules, { list: [], loaded: false, error: '' });
  // The limits GET /api/settings reports.
  Object.assign(settings.value, { limits: { test_default: 200, test_max: 2000, check_max: 2000 } });
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

it('shows a failed load as an alert, and Retry fetches the rules again', async () => {
  respond(500, { error: { code: 'internal', message: 'Something went wrong on the server.' } });
  await load();
  render(Rules);
  expect(screen.getByRole('alert').textContent).toContain('Your rules could not be loaded. Something went wrong on the server.');
  expect(screen.queryByText('No rules yet.')).toBeNull();

  const f = respond(200, { items: [rule(1, 'Food')] });
  await fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
  expect(f.mock.calls[0][0]).toBe('/api/rules');
  expect(await screen.findByRole('button', { name: /^Food/ })).toBeTruthy();
  expect(screen.queryByRole('alert')).toBeNull();
});

it('says so when there are no rules', async () => {
  respond(200, { items: [] });
  await load();
  render(Rules);
  expect(screen.getByText('No rules yet.')).toBeTruthy();
  expect(screen.queryByRole('alert')).toBeNull();
});

it.each([
  [true, 'Then: Move to MailRules Trash'],
  [false, 'Then: Move to Trash'],
])('with trash_to_folder %s, a trash rule names where its mail goes: %s', async (on, text) => {
  settings.value.trash_to_folder = on;
  try {
    respond(200, { items: [{ ...rule(1, 'Scams'), actions: [{ type: 'trash' }] }] });
    await load();
    render(Rules);
    expect(screen.getByRole('region', { name: 'Rule list' }).querySelector('li')!.textContent).toContain(text);
  } finally {
    settings.value.trash_to_folder = true;
  }
});

it('lists the rules in order, and asks for a mailbox before testing one', async () => {
  const f = respond(200, { items: [rule(1, 'Food'), rule(2, 'Travel')] });
  await load();
  render(Rules);
  const rows = screen.getByRole('region', { name: 'Rule list' }).querySelectorAll('li');
  expect([...rows].map((li) => li.querySelector('.font-semibold')?.textContent)).toEqual(['Food', 'Travel']);
  expect(rows[0].textContent).toContain('from_domain in swiggy.in');
  expect(rows[0].textContent).toContain('Then: Move to Food · 3 this week');

  // No mailbox is connected: the tester sends nothing and says what to do.
  await fireEvent.click(screen.getByRole('button', { name: 'Test on last 200 emails' }));
  expect(screen.getByRole('link', { name: 'Connect a mailbox' }).getAttribute('href')).toBe('#/accounts');
  expect(f).toHaveBeenCalledOnce();
});

it('a rule added from a template says so instead of quoting words the user never said', async () => {
  respond(200, { items: [{ ...rule(1, 'Receipts'), template: 'Receipts' }, { ...rule(2, 'Food'), said: 'Swiggy goes to Food' }] });
  await load();
  render(Rules);
  const editor = screen.getByRole('complementary', { name: 'Edit rule' });
  expect(editor.textContent).toContain('Added from the Receipts template');
  expect(editor.textContent).not.toContain('You said');

  await fireEvent.click(screen.getByRole('button', { name: /^Food/ }));
  expect(editor.textContent).toContain('You said');
  expect(editor.textContent).not.toContain('template');
});

it('states how rules are checked, and links the guide', async () => {
  respond(200, { items: [] });
  await load();
  render(Rules);
  expect(screen.getByText(/A rule with only conditions ends the check when it matches/)).toBeTruthy();
  expect(screen.queryByText(/first confident match wins/)).toBeNull();
  const link = screen.getByRole('link', { name: 'How rules are checked' });
  expect(link.getAttribute('href')).toBe('https://github.com/TurtleByte-IN/mailrules/blob/main/docs/guide/rules.md#how-an-email-is-decided');
});

const withModel = (model: string) => Object.assign(rules, { list: [{ ...rule(1, 'Food'), model }], loaded: true, error: '' });

it('shows a rule whose model is not in the list as that model, not as Default', () => {
  withModel('ollama:llama3.2');
  render(Rules);
  expect((screen.getByLabelText('Model') as HTMLSelectElement).selectedOptions[0].textContent).toBe('Ollama…');
  expect((screen.getByLabelText('Model as name:model') as HTMLInputElement).value).toBe('ollama:llama3.2');
});

it('saves openai:<model> from the editor, and shows the daemon refusal beside the field', async () => {
  withModel('');
  const f = respond(400, { error: { code: 'invalid_input', message: 'The ollama decider has no default model. Write it as ollama:<model>.', path: 'model' } });
  render(Rules);
  await fireEvent.change(screen.getByLabelText('Model'), { target: { value: 'ollama' } });
  await fireEvent.click(screen.getByRole('button', { name: 'Set model' }));
  expect(f).toHaveBeenCalledOnce();
  expect(f.mock.calls[0][0]).toBe('/api/rules/1');
  expect(JSON.parse(String(f.mock.calls[0][1].body))).toEqual({ model: 'ollama:' });
  expect((await screen.findByRole('alert')).textContent).toContain('Write it as ollama:<model>.');
  expect(rules.list[0].model).toBe('');
});

it('saves openai:<model> typed in the editor and keeps showing it', async () => {
  withModel('');
  const f = respond(200, { rule: { ...rule(1, 'Food'), model: 'openai:gpt-4o-mini' } });
  render(Rules);
  await fireEvent.change(screen.getByLabelText('Model'), { target: { value: 'openai' } });
  await fireEvent.input(screen.getByLabelText('Model as name:model'), { target: { value: 'openai:gpt-4o-mini' } });
  await fireEvent.click(screen.getByRole('button', { name: 'Set model' }));
  await vi.waitFor(() => expect(rules.list[0].model).toBe('openai:gpt-4o-mini'));
  expect(JSON.parse(String(f.mock.calls[0][1].body))).toEqual({ model: 'openai:gpt-4o-mini' });
  expect((screen.getByLabelText('Model') as HTMLSelectElement).selectedOptions[0].textContent).toBe('OpenAI-compatible…');
  expect((screen.getByLabelText('Model as name:model') as HTMLInputElement).value).toBe('openai:gpt-4o-mini');
});

it('marks a rule whose mailbox was removed and keeps its switch off until All mailboxes or a mailbox is chosen', async () => {
  const why = 'Its mailbox was removed. Choose a mailbox for it, or All mailboxes, or edit its condition, before turning it on.';
  Object.assign(rules, { list: [{ ...rule(1, 'Work'), enabled: false, mailbox_removed: true }, rule(2, 'Food')], loaded: true, error: '' });
  render(Rules);
  const rows = screen.getByRole('region', { name: 'Rule list' }).querySelectorAll('li');
  expect(rows[0].textContent).toContain('Its mailbox was removed');
  expect(rows[1].textContent).not.toContain('Its mailbox was removed');
  const [off, on] = screen.getAllByRole('checkbox', { name: 'On' }) as HTMLInputElement[];
  expect([off.disabled, on.disabled]).toEqual([true, false]);
  const describedBy = (off.getAttribute('aria-describedby') ?? '').split(' ').map((id) => document.getElementById(id)?.textContent);
  expect(describedBy).toEqual(['Its mailbox was removed', why]);
  expect(screen.getByRole('note').textContent).toBe(why);

  // The mailbox picker stays usable: All mailboxes is a choice too, and the daemon's answer clears the mark.
  const picker = screen.getByLabelText('Applies to') as HTMLSelectElement;
  expect(picker.selectedOptions[0].textContent).toBe('Choose a mailbox');
  const f = respond(200, { rule: { ...rule(1, 'Work'), enabled: false } });
  await fireEvent.change(picker, { target: { value: '' } });
  expect(JSON.parse(String(f.mock.calls[0][1].body))).toEqual({ account_id: null });
  await vi.waitFor(() => expect(rules.list[0].mailbox_removed).toBe(false));
  expect((screen.getAllByRole('checkbox', { name: 'On' })[0] as HTMLInputElement).disabled).toBe(false);
  expect(screen.queryByRole('note')).toBeNull();
  expect(screen.getByRole('region', { name: 'Rule list' }).querySelector('li')!.textContent).not.toContain('Its mailbox was removed');
});

describe('Notify', () => {
  const dest = (id: number, name: string): Destination => ({ id, name, kind: 'slack', url: 'https://hooks.slack.com/…bX9z', address_deleted: false, needs_https: false, created_at: 1791276732, deliveries: [] });
  const group = () => screen.queryByRole('group', { name: 'Notify' });

  beforeEach(() => {
    settings.value.features.notifications = true;
    Object.assign(notifications, { kinds: ['slack'], destinations: [dest(1, 'Team'), dest(2, 'Ops')], loaded: true, error: '' });
  });
  afterEach(() => {
    settings.value.features.notifications = false;
    Object.assign(notifications, { kinds: [], destinations: [], loaded: false, error: '' });
  });

  it('shows no Notify group in a build without the notifications module', () => {
    settings.value.features.notifications = false;
    Object.assign(rules, { list: [{ ...rule(1, 'Food'), notify: [1] }], loaded: true, error: '' });
    render(Rules);
    expect(group()).toBeNull();
  });

  it('ticks the destinations a rule tells, names them in the list, and saves a ticked one', async () => {
    Object.assign(rules, { list: [{ ...rule(1, 'Food'), notify: [2] }], loaded: true, error: '' });
    render(Rules);
    expect(screen.getByRole('region', { name: 'Rule list' }).querySelector('li')!.textContent).toContain('Then: Move to Food · notifies Ops · 3 this week');
    const boxes = within(group()!).getAllByRole('checkbox') as HTMLInputElement[];
    expect(boxes.map((b) => [b.parentElement!.textContent, b.checked])).toEqual([['Team', false], ['Ops', true]]);

    const f = respond(200, { rule: { ...rule(1, 'Food'), notify: [1, 2] } });
    await fireEvent.click(within(group()!).getByRole('checkbox', { name: 'Team' }));
    expect(f.mock.calls[0][0]).toBe('/api/rules/1');
    expect(f.mock.calls[0][1].method).toBe('PATCH');
    expect(JSON.parse(String(f.mock.calls[0][1].body))).toEqual({ notify: [1, 2] });
    await vi.waitFor(() => expect(rules.list[0].notify).toEqual([1, 2]));
    expect(screen.getByRole('region', { name: 'Rule list' }).querySelector('li')!.textContent).toContain('notifies Team, Ops');
  });

  it('shows a refused notify under the Notify group', async () => {
    Object.assign(rules, { list: [rule(1, 'Food')], loaded: true, error: '' });
    render(Rules);
    const message = 'Destination 1 is not one of yours.';
    respond(400, { error: { code: 'invalid_input', message, path: 'notify' } });
    const box = within(group()!).getByRole('checkbox', { name: 'Team' });
    await fireEvent.click(box);
    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toBe(message);
    expect(box.getAttribute('aria-describedby')).toBe(alert.id);
  });

  it('with no destinations, says where to add one', () => {
    notifications.destinations = [];
    Object.assign(rules, { list: [rule(1, 'Food')], loaded: true, error: '' });
    render(Rules);
    expect(group()!.textContent).toContain('No destinations yet.');
    expect(within(group()!).getByRole('link', { name: 'Settings' }).getAttribute('href')).toBe('#/settings');
  });
});

// A Member sorts by the team's rules but the daemon refuses their changes (403 role_required).
it('shows a Member the rules without a way to add, reorder, edit, test or delete them', async () => {
  respond(200, { items: [rule(1, 'Food'), rule(2, 'Travel')] });
  await load();
  auth.user = { id: 3, email: 'cy@example.com', role: 'member' };
  try {
    render(Rules);
    expect(screen.getByText('Shared with your team: only an Owner or Admin changes these.')).toBeTruthy();
    for (const name of ['Add rules', 'New condition rule', 'Edit conditions']) expect(screen.queryByRole('link', { name })).toBeNull();
    for (const name of ['Import rules', 'Move Food down', 'Rewrite with AI', 'Delete rule', 'Test on last 200 emails']) expect(screen.queryByRole('button', { name })).toBeNull();
    expect(screen.getByRole('button', { name: 'Export rules' })).toBeTruthy();
    // Disabled by the fieldset around the editor, which the element's own property does not show.
    expect(screen.getByLabelText('Name').matches(':disabled')).toBe(true);
    expect(screen.getAllByRole('checkbox', { name: 'On' }).every((b) => (b as HTMLInputElement).disabled)).toBe(true);
  } finally {
    auth.user = null;
  }
});

describe('Draft a reply', () => {
  const box = () => screen.queryByRole('checkbox', { name: 'Draft a reply (never sent automatically)' }) as HTMLInputElement | null;

  beforeEach(() => {
    settings.value.features.draft_replies = true;
  });
  afterEach(() => {
    settings.value.features.draft_replies = false;
  });

  it('is not offered in a build without the drafting module', () => {
    settings.value.features.draft_replies = false;
    Object.assign(rules, { list: [{ ...rule(1, 'Food'), draft: { instruction: 'polite no', read_previous: false } }], loaded: true, error: '' });
    render(Rules);
    expect(box()).toBeNull();
    expect(screen.queryByLabelText('How should the reply sound?')).toBeNull();
  });

  it('turns drafting on with an empty instruction, and says so in the list', async () => {
    Object.assign(rules, { list: [rule(1, 'Food')], loaded: true, error: '' });
    render(Rules);
    expect(box()!.checked).toBe(false);
    expect(screen.queryByLabelText('How should the reply sound?')).toBeNull();
    const on = { instruction: '', read_previous: false };
    const f = respond(200, { rule: { ...rule(1, 'Food'), draft: on } });
    await fireEvent.click(box()!);
    expect(f.mock.calls[0][1].method).toBe('PATCH');
    expect(JSON.parse(String(f.mock.calls[0][1].body))).toEqual({ draft: on });
    await vi.waitFor(() => expect(rules.list[0].draft).toEqual(on));
    expect(screen.getByRole('region', { name: 'Rule list' }).querySelector('li')!.textContent).toContain('Then: Move to Food · draft a reply · 3 this week');
  });

  it('saves the instruction and the read-previous box, and turns drafting off', async () => {
    const d = { instruction: 'polite no', read_previous: false };
    Object.assign(rules, { list: [{ ...rule(1, 'Food'), draft: d }], loaded: true, error: '' });
    render(Rules);
    const how = screen.getByLabelText('How should the reply sound?') as HTMLInputElement;
    expect(how.value).toBe('polite no');
    expect(how.getAttribute('placeholder')).toBe('For example: polite no, not looking right now');

    let f = respond(200, { rule: { ...rule(1, 'Food'), draft: { ...d, instruction: 'warm yes' } } });
    await fireEvent.change(how, { target: { value: 'warm yes' } });
    expect(JSON.parse(String(f.mock.calls[0][1].body))).toEqual({ draft: { instruction: 'warm yes', read_previous: false } });
    await vi.waitFor(() => expect(rules.list[0].draft?.instruction).toBe('warm yes'));

    f = respond(200, { rule: { ...rule(1, 'Food'), draft: { instruction: 'warm yes', read_previous: true } } });
    await fireEvent.click(screen.getByRole('checkbox', { name: 'Also read the previous message in the thread' }));
    expect(JSON.parse(String(f.mock.calls[0][1].body))).toEqual({ draft: { instruction: 'warm yes', read_previous: true } });
    await vi.waitFor(() => expect(rules.list[0].draft?.read_previous).toBe(true));

    f = respond(200, { rule: rule(1, 'Food') });
    await fireEvent.click(box()!);
    expect(JSON.parse(String(f.mock.calls[0][1].body))).toEqual({ draft: null });
    await vi.waitFor(() => expect(screen.queryByLabelText('How should the reply sound?')).toBeNull());
  });

  it('shows a refused draft beside it', async () => {
    Object.assign(rules, { list: [rule(1, 'Food')], loaded: true, error: '' });
    render(Rules);
    const message = 'This build cannot draft replies.';
    respond(400, { error: { code: 'invalid_input', message, path: 'draft' } });
    await fireEvent.click(box()!);
    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toBe(message);
    expect(box()!.getAttribute('aria-describedby')).toBe(alert.id);
  });
});

// The page reads the rules again by itself after its event stream was broken (refresh.ts), also while someone is typing.
describe('when the rules are read again while something is typed', () => {
  const drafted = (id: number, name: string, over: Partial<Rule> = {}): Rule => ({ ...rule(id, name), intent: 'about ' + name, draft: { instruction: 'polite', read_previous: false }, ...over });
  const again = async (items: Rule[]) => {
    respond(200, { items });
    await load();
    await tick();
  };
  const box = (label: string) => screen.getByLabelText(label) as HTMLInputElement;
  beforeEach(() => void (settings.value.features.draft_replies = true));
  afterEach(() => void (settings.value.features.draft_replies = false));

  it.each<[string, Partial<Rule>]>([
    ['Name', { name: 'Elsewhere' }],
    ['When the email is about', { intent: 'elsewhere' }],
    ['How should the reply sound?', { draft: { instruction: 'elsewhere', read_previous: false } }],
  ])('keeps what is typed in "%s" whatever was saved elsewhere, and saves it on its own rule', async (label, elsewhere) => {
    await again([drafted(1, 'Food'), drafted(2, 'Travel')]);
    render(Rules);
    await fireEvent.input(box(label), { target: { value: 'typed' } });
    // Another value saved elsewhere, and the order changed there too.
    await again([drafted(2, 'Travel'), drafted(1, 'Food', elsewhere)]);
    expect(box(label).value).toBe('typed');
    const f = respond(200, { rule: drafted(1, 'Food', elsewhere) });
    const shown = { Name: 'Elsewhere' }[label] ?? 'elsewhere';
    await fireEvent.change(box(label));
    expect(f.mock.calls[0][0]).toBe('/api/rules/1');
    expect(f.mock.calls[0][1].body).toContain('typed');
    // Answered: the field shows what the daemon saved.
    await vi.waitFor(() => expect(box(label).value).toBe(shown));
  });

  it('shows what was saved elsewhere while nothing is typed, and another rule never shows the text', async () => {
    await again([drafted(1, 'Food'), drafted(2, 'Travel')]);
    render(Rules);
    await again([drafted(1, 'Meals'), drafted(2, 'Travel')]);
    expect(box('Name').value).toBe('Meals');
    await fireEvent.input(box('Name'), { target: { value: 'typed' } });
    await again([drafted(2, 'Travel')]); // the rule being edited was deleted elsewhere
    expect(box('Name').value).toBe('Travel');
    await fireEvent.input(box('Name'), { target: { value: 'typed' } });
    await again([]);
    expect(screen.getByText('No rules yet.')).toBeTruthy();
  });
});

describe('a change that is refused', () => {
  const food = (over: Partial<Rule> = {}): Rule => ({ ...rule(1, 'Food'), intent: 'about food', draft: { instruction: 'polite', read_previous: false }, ...over });
  const refuse = (path: string, message: string) => respond(400, { error: { code: 'invalid_input', message, path } });
  const box = (label: string) => screen.getByLabelText(label) as HTMLInputElement;
  const change = (label: string, value: string) => fireEvent.change(box(label), { target: { value } });
  const alerts = () => screen.queryAllByRole('alert').map((a) => a.textContent);
  beforeEach(() => {
    settings.value.features.draft_replies = true;
    toast.text = '';
    Object.assign(rules, { list: [food(), rule(2, 'Travel')], loaded: true });
    render(Rules);
  });
  afterEach(() => void (settings.value.features.draft_replies = false));

  it('keeps its text and its message while other fields are saved or refused, until it is saved itself', async () => {
    refuse('name', 'Too long.');
    await change('Name', 'x');
    await vi.waitFor(() => expect(alerts()).toEqual(['Too long.']));
    respond(200, { rule: food({ intent: 'saved' }) });
    await change('When the email is about', 'saved');
    await vi.waitFor(() => expect(rules.list[0].intent).toBe('saved'));
    expect([box('Name').value, ...alerts()]).toEqual(['x', 'Too long.']);
    refuse('draft', 'Not this reply.');
    await change('How should the reply sound?', 'y');
    await vi.waitFor(() => expect(alerts()).toEqual(['Too long.', 'Not this reply.']));
    refuse('account_id', 'No such mailbox.');
    await change('Applies to', '');
    await vi.waitFor(() => expect(alerts()).toHaveLength(3));
    expect(document.getElementById(box('How should the reply sound?').getAttribute('aria-describedby')!)!.textContent).toBe('Not this reply.');

    respond(200, { rule: food({ name: 'z' }) });
    await change('Name', 'z');
    await vi.waitFor(() => expect(rules.list[0].name).toBe('z'));
    await tick();
    expect([box('Name').value, box('How should the reply sound?').value]).toEqual(['z', 'y']);
    expect(alerts()).not.toContain('Too long.');
    expect(alerts()).toHaveLength(2);
  });

  it('loses its message when the saved value is put back, or another rule is shown', async () => {
    refuse('name', 'Too long.');
    await change('Name', 'x');
    await vi.waitFor(() => expect(alerts()).toEqual(['Too long.']));
    await change('Name', ' ');
    expect([box('Name').value, ...alerts()]).toEqual(['Food', ]);

    refuse('model', 'Write it as ollama:<model>.');
    await change('Model', 'ollama');
    await fireEvent.click(screen.getByRole('button', { name: 'Set model' }));
    await vi.waitFor(() => expect(alerts()).toEqual(['Write it as ollama:<model>.']));
    rules.list = [{ ...food(), model: 'openai:a' }, rules.list[1]]; // saved elsewhere
    await tick();
    expect(box('Model as name:model').value).toBe('ollama:');
    await change('Model', 'openai');
    expect([box('Model as name:model').value, ...alerts()]).toEqual(['openai:a']);

    refuse('name', 'Too long.');
    await change('Name', 'x');
    await vi.waitFor(() => expect(alerts()).toEqual(['Too long.']));
    rules.list = [rules.list[1]]; // deleted elsewhere
    await tick();
    expect([box('Name').value, ...alerts()]).toEqual(['Travel']);
  });

  it('is told in a message, not on the rule shown by then, when the answer comes late', async () => {
    let answer!: (r: Response) => void;
    vi.stubGlobal('fetch', () => new Promise<Response>((r) => (answer = r)));
    await change('Name', 'x');
    await fireEvent.click(screen.getByRole('button', { name: /^Travel/ }));
    answer(new Response(JSON.stringify({ error: { code: 'invalid_input', message: 'Too long.', path: 'name' } }), { status: 400 }));
    await vi.waitFor(() => expect(toast.text).toBe('Too long.'));
    expect([box('Name').value, ...alerts()]).toEqual(['Travel']);
  });

  // Each save waits for its own answer, given in any order.
  const hold = () => {
    const answers: ((status: number, body: unknown) => void)[] = [];
    vi.stubGlobal('fetch', () => new Promise<Response>((r) => answers.push((status, body) => r(new Response(JSON.stringify(body), { status })))));
    return answers;
  };
  const refusal = (path: string, message: string) => ({ error: { code: 'invalid_input', message, path } });
  const settled = () => new Promise((r) => setTimeout(r));

  it('keeps its message when an older save is answered as saved after it', async () => {
    const answers = hold();
    await change('Name', 'x');
    await change('Name', 'y');
    answers[1](400, refusal('name', 'Not y.'));
    await vi.waitFor(() => expect(alerts()).toEqual(['Not y.']));
    answers[0](200, { rule: food({ name: 'x' }) });
    await settled();
    expect([box('Name').value, ...alerts()]).toEqual(['y', 'Not y.']);
  });

  it.each([
    ['a newer name', () => change('Name', 'y'), 'y'],
    ['the saved name put back', () => change('Name', ' '), 'Food'],
  ])('is not told beside %s when its answer comes after that', async (_, next, shown) => {
    const answers = hold();
    await change('Name', 'x');
    await next();
    answers[1]?.(200, { rule: food({ name: 'y' }) });
    await settled();
    answers[0](400, refusal('name', 'Not x.'));
    await vi.waitFor(() => expect(toast.text).toBe('Not x.'));
    expect([box('Name').value, ...alerts()]).toEqual([shown]);
  });

  it('is not told beside the saved name when its rule was left and opened again before the answer', async () => {
    const answers = hold();
    await change('Name', 'x');
    await fireEvent.click(screen.getByRole('button', { name: /^Travel/ }));
    await fireEvent.click(screen.getByRole('button', { name: /^Food/ }));
    answers[0](400, refusal('name', 'Not x.'));
    await vi.waitFor(() => expect(toast.text).toBe('Not x.'));
    expect([box('Name').value, ...alerts()]).toEqual(['Food']);
  });

  it('keeps text and message together when the rule that is open is clicked again', async () => {
    const answers = hold();
    await change('Name', 'x');
    await change('How should the reply sound?', 'y');
    answers[0](400, refusal('name', 'Not x.'));
    await vi.waitFor(() => expect(alerts()).toEqual(['Not x.']));
    await fireEvent.click(screen.getByRole('button', { name: /^Food/ }));
    answers[1](400, refusal('draft', 'Not y.'));
    await vi.waitFor(() => expect(alerts()).toEqual(['Not x.', 'Not y.']));
    expect([box('Name').value, box('How should the reply sound?').value]).toEqual(['x', 'y']);
  });

  it('keeps the message of a reply instruction when the box below it is saved, until drafting is turned off', async () => {
    const previous = 'Also read the previous message in the thread';
    const drafting = 'Draft a reply (never sent automatically)';
    refuse('draft', 'Not y.');
    await change('How should the reply sound?', 'y');
    await vi.waitFor(() => expect(alerts()).toEqual(['Not y.']));
    respond(200, { rule: food({ draft: { instruction: 'polite', read_previous: true } }) });
    await fireEvent.click(box(previous));
    await vi.waitFor(() => expect(rules.list[0].draft!.read_previous).toBe(true));
    await settled();
    const field = box('How should the reply sound?');
    expect([field.value, ...alerts()]).toEqual(['y', 'Not y.']);
    expect(document.getElementById(field.getAttribute('aria-describedby')!)!.textContent).toBe('Not y.');
    expect(box(previous).getAttribute('aria-invalid')).toBeNull();

    respond(200, { rule: food({ draft: null }) });
    await fireEvent.click(box(drafting));
    await vi.waitFor(() => expect(rules.list[0].draft).toBeNull());
    await settled();
    expect(alerts()).toEqual([]);
    respond(200, { rule: food({ draft: { instruction: '', read_previous: false } }) });
    await fireEvent.click(box(drafting));
    await vi.waitFor(() => expect(box('How should the reply sound?').value).toBe(''));
  });

  it('puts a listed model back after a server error, with the message, and sends it again', async () => {
    rules.list = [food({ model: 'ollama:b' })];
    await tick();
    const f = respond(500, { error: { code: 'internal', message: 'Something went wrong.' } });
    for (const times of [1, 2]) {
      toast.text = '';
      await change('Model', 'jev');
      await vi.waitFor(() => expect(toast.text).toBe('Something went wrong.'));
      await vi.waitFor(() => expect([box('Model').value, box('Model as name:model').value]).toEqual(['ollama', 'ollama:b']));
      expect(f).toHaveBeenCalledTimes(times);
    }
  });
});
