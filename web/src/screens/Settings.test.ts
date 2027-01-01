import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
import { tick } from 'svelte';
import { afterEach, beforeEach, describe, expect, it, vi, type MockInstance } from 'vitest';
import type { Destination } from '../lib/api/notifications';
import type { PlanInfo } from '../lib/api/plan';
import type { Settings as Saved } from '../lib/api/settings';
import { load as loadNotifications, notifications } from '../lib/state/notifications.svelte';
import { plan } from '../lib/state/plan.svelte';
import { auth, navigate } from '../lib/state/auth.svelte';
import { load, settings } from '../lib/state/settings.svelte';
import Settings from './Settings.svelte';

// GET /api/settings from a fresh daemon.
const fresh = (over: Partial<Saved> = {}): Saved => ({
  dry_run: true, decider: 'jev', decider_model: '', fallback_model: 'claude-haiku-4-5', fallback_active: true, fallback_note: '', composer_model: 'claude-haiku-4-5',
  escalate_below: 0.75, min_confidence: 0.75, retention_days: 30, trash_to_folder: true, leave_own_mail: true, openai_base_url: '', ollama_url: '',
  anthropic_workspace_id: '', anthropic_workspace_name: '', anthropic_workspace_found: false,
  keys: { openrouter_api_key: 'environment', cloudflare_account_id: 'none', cloudflare_api_token: 'none', anthropic_api_key: 'stored', openai_api_key: 'none' },
  warnings: [],
  server: { version: 'dev', data_dir: './data', listen: '127.0.0.1:8080', mode: 'selfhost' },
  limits: { test_default: 200, test_max: 2000, check_max: 2000 },
  features: { notifications: false, timed_actions: false, draft_replies: false, billing: false, unsubscribe: false, oauth_providers: false, suggest: false, delete_account: false, move_questions: false, team: false, company_sign_in: false },
  summary: { enabled: false, frequency: 'daily', weekday: 'monday', time: '08:00', time_zone: 'UTC', to: '', to_default: '', smtp: { configured: false, missing: [] }, last_sent_at: null, next_at: null },
  ...over,
});

type Reply = [status: number, body?: unknown];
let routes: Record<string, Reply>;
const fetchMock = vi.fn(async (url: string, init: RequestInit) => {
  const r = routes[`${init.method} ${url}`];
  if (!r) throw new Error(`unexpected ${init.method} ${url}`);
  return new Response(JSON.stringify(r[1]), { status: r[0] });
});
/** From now on each save waits until its answer is called, in the order sent; every other request is answered at once. */
function slowSaves() {
  const answers: ((...r: Reply) => void)[] = [];
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    if (init.method !== 'PATCH') return fetchMock(url, init);
    fetchMock.mockImplementationOnce(() => new Promise((r) => answers.push((status, body) => r(new Response(JSON.stringify(body), { status })))));
    return fetchMock(url, init);
  });
  return answers;
}
const patches = () => fetchMock.mock.calls.filter((c) => c[1].method === 'PATCH').map((c) => JSON.parse(c[1].body as string));

/** Mounts the screen the way the shell does: the settings are loaded first. */
async function show(saved: Saved) {
  routes['GET /api/settings'] = [200, saved];
  await load();
  render(Settings);
}

beforeEach(() => {
  routes = { 'GET /api/settings/anthropic-workspaces': [200, { status: 'none_needed', workspaces: [] }] };
  fetchMock.mockClear();
  vi.stubGlobal('fetch', fetchMock);
  Object.assign(settings, { loaded: false, error: '' });
});
afterEach(() => vi.unstubAllGlobals());

it('shows a failed load with Retry, and Retry fetches the settings again', async () => {
  routes['GET /api/settings'] = [500, { error: { code: 'internal', message: 'Something went wrong.' } }];
  await load();
  render(Settings);
  expect(screen.getByRole('alert').textContent).toContain('Could not load the settings. Something went wrong.');
  expect(screen.queryByLabelText('Decision model')).toBeNull();

  routes['GET /api/settings'] = [200, fresh()];
  await fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
  await screen.findByLabelText('Decision model');
  expect(screen.queryByRole('alert')).toBeNull();
});

it('renders the settings in force', async () => {
  await show(fresh());
  expect((screen.getByLabelText('Decision model') as HTMLSelectElement).value).toBe('jev');
  expect((screen.getByLabelText('Fallback model') as HTMLInputElement).value).toBe('claude-haiku-4-5');
  expect((screen.getByLabelText('Keep email snippets for') as HTMLInputElement).value).toBe('30');
  expect((screen.getByRole('checkbox', { name: /^Dry-run/ }) as HTMLInputElement).checked).toBe(true);
  expect((screen.getByRole('checkbox', { name: /^Send trashed mail to MailRules Trash/ }) as HTMLInputElement).checked).toBe(true);
  expect((screen.getByRole('checkbox', { name: /^Leave my own emails alone/ }) as HTMLInputElement).checked).toBe(true);
  // The chip says where each key comes from; only a stored key can be removed here.
  const chip = (label: RegExp) => screen.getByLabelText(label).closest('label')!.querySelector('.chip')!.textContent;
  expect([chip(/^Anthropic API key/), chip(/^OpenRouter API key/), chip(/^OpenAI API key/)]).toEqual(['Set', 'Set by environment', 'Not set']);
  expect(screen.getAllByRole('button', { name: /^Remove / }).map((b) => b.getAttribute('aria-label'))).toEqual(['Remove Anthropic API key']);
  expect(screen.getByText('Version dev · data in ./data · listening on 127.0.0.1:8080')).toBeTruthy();
});

// The hosted service's people have no mail server, environment, master key or data folder of their own:
// Settings says what the daemon's mode makes true, and names none of the self-host settings there.
describe.each<[Saved['server']['mode'], { summary: string; unsent: string; keys: string; selfHosting: boolean }]>([
  ['selfhost', {
    summary: 'Free. Sent through your own mail server (the MAILRULES_SMTP_* settings).',
    unsent: 'To send it, set MAILRULES_SMTP_HOST, then restart MailRules.',
    keys: 'Keys are encrypted with your master key and never logged.',
    selfHosting: true,
  }],
  ['cloud', { summary: 'Free. Sent by MailRules.', unsent: 'MailRules cannot send summary emails yet.', keys: 'Keys are encrypted and never logged.', selfHosting: false }],
])('in %s mode', (mode, want) => {
  const server = { version: 'dev', data_dir: './data', listen: '127.0.0.1:8080', mode };
  const summary = { ...fresh().summary, smtp: { configured: false, missing: ['MAILRULES_SMTP_HOST'] } };

  it('says how the summary is sent and how keys are kept', async () => {
    await show(fresh({ server, summary }));
    const card = within(screen.getByRole('region', { name: 'Summary email' }));
    expect(card.getByText(want.summary)).toBeTruthy();
    expect(card.getByText(want.unsent)).toBeTruthy();
    expect(within(screen.getByRole('region', { name: 'Model API keys' })).getByText(want.keys)).toBeTruthy();
    expect(!!screen.queryByRole('region', { name: 'Self-hosting' })).toBe(want.selfHosting);
  });

  if (mode === 'cloud') {
    it('names no self-host setting anywhere on the screen', async () => {
      await show(fresh({ server, summary }));
      expect(document.body.textContent).not.toMatch(/MAILRULES_|master key|restart|own mail server|\.\/data|Docker/);
    });
  }
});

it.each<[Saved['decider'], string | undefined, string | undefined]>([
  ['jev', undefined, undefined],
  ['openai', 'https://llm.example.test/v1', undefined],
  ['ollama', undefined, 'http://localhost:11434'],
  ['ollama-decision', undefined, 'http://localhost:11434'],
])('shows the URL field of the %s decider only', async (decider, endpoint, ollama) => {
  await show(fresh({ decider, decider_model: 'm', openai_base_url: 'https://llm.example.test/v1', ollama_url: 'http://localhost:11434' }));
  const value = (label: string) => (screen.queryByLabelText(label) as HTMLInputElement | null)?.value;
  expect([value('Endpoint URL'), value('Ollama server URL')]).toEqual([endpoint, ollama]);
});

it('says under the fallback field when the fallback is set but not active, and nothing when it is', async () => {
  const note = 'Not active: claude-haiku-4-5 needs a Claude (Anthropic) API key. Until one is set, an unsure decision is not double-checked.';
  await show(fresh({ fallback_active: false, fallback_note: note }));
  const field = screen.getByLabelText('Fallback model');
  expect((field as HTMLInputElement).value).toBe('claude-haiku-4-5');
  expect(screen.getByRole('status').textContent).toBe(note);
  expect(field.getAttribute('aria-describedby')).toBe(screen.getByRole('status').id);
  cleanup();
  await show(fresh());
  expect(screen.queryByText(/Not active/)).toBeNull();
  expect(screen.getByLabelText('Fallback model').getAttribute('aria-describedby')).toBeNull();
});

it('shows the URL field as soon as its decider is picked', async () => {
  await show(fresh());
  await fireEvent.change(screen.getByLabelText('Decision model'), { target: { value: 'ollama' } });
  expect(screen.getByLabelText('Ollama server URL')).toBeTruthy();
  expect(patches()).toEqual([]); // Ollama has no default model, so nothing is saved until one is named
});

it('says which forms the rule composer model takes', async () => {
  await show(fresh());
  const field = screen.getByLabelText('Rule composer model');
  const hint = document.getElementById(field.getAttribute('aria-describedby')!)!;
  expect(hint.textContent).toBe('A Claude model such as claude-haiku-4-5, or openai:gpt-4o-mini or ollama:llama3.2.');
});

it.each<[string, string | undefined, string | undefined]>([
  ['openai:gpt-4o-mini', 'https://llm.example.test/v1', undefined],
  ['ollama:llama3.2', undefined, 'http://localhost:11434'],
  ['claude-haiku-4-5', undefined, undefined],
])('shows the URL field the composer model %s runs on, whatever the decider', async (composer_model, endpoint, ollama) => {
  await show(fresh({ composer_model, openai_base_url: 'https://llm.example.test/v1', ollama_url: 'http://localhost:11434' }));
  const value = (label: string) => (screen.queryByLabelText(label) as HTMLInputElement | null)?.value;
  expect([value('Endpoint URL'), value('Ollama server URL')]).toEqual([endpoint, ollama]);
});

it('marks the URL an Ollama composer model lacks', async () => {
  const noComposerUrl = { code: 'composer_not_ready' as const, path: 'ollama_url',
    message: 'The rule composer model, ollama:llama3.2, needs the URL of your Ollama server. Until it is set, Describe it, Rewrite with AI and Suggest from my mail do not work.' };
  await show(fresh({ composer_model: 'ollama:llama3.2', warnings: [noComposerUrl] }));
  const warning = screen.getByRole('status');
  expect(warning.textContent).toBe(noComposerUrl.message);
  expect(screen.getByLabelText('Ollama server URL').getAttribute('aria-describedby')).toBe(warning.id);
});

// The warnings a daemon with no keys answers (recorded from a real PATCH).
const noUrl = { code: 'decider_not_ready' as const, message: 'The ollama decision model needs the URL of your Ollama server. Until it is set, rules that need a model are passed over.', path: 'ollama_url' };
const noKey = { code: 'decider_not_ready' as const, message: 'The jev decision model needs an OpenRouter API key. Until it is set, rules that need a model are passed over.', path: 'keys.openrouter_api_key' };

it('shows the warning of a saved decider that cannot work, marks the URL it names, and clears both when it is filled in', async () => {
  await show(fresh());
  expect(screen.queryByRole('status')).toBeNull();
  expect(screen.queryByText('Needed')).toBeNull();

  routes['PATCH /api/settings'] = [200, fresh({ decider: 'ollama', decider_model: 'llama3.2', warnings: [noUrl] })];
  await fireEvent.change(screen.getByLabelText('Decision model'), { target: { value: 'ollama' } });
  await fireEvent.input(screen.getByLabelText('Decision model name'), { target: { value: 'llama3.2' } });
  await fireEvent.change(screen.getByLabelText('Decision model name'));
  const warning = await screen.findByRole('status');
  expect(warning.textContent).toBe(noUrl.message);
  const field = screen.getByLabelText('Ollama server URL');
  expect(field.getAttribute('aria-describedby')).toBe(warning.id);
  expect(field.parentElement!.textContent).toContain('Needed');

  routes['PATCH /api/settings'] = [200, fresh({ decider: 'ollama', decider_model: 'llama3.2', ollama_url: 'http://localhost:11434' })];
  await fireEvent.change(field, { target: { value: 'http://localhost:11434' } });
  await waitFor(() => expect(screen.queryByRole('status')).toBeNull());
  expect(field.getAttribute('aria-describedby')).toBeNull();
  expect(screen.queryByText('Needed')).toBeNull();
});

it('marks the provider key a warning names, and no other', async () => {
  await show(fresh({ warnings: [noKey] }));
  const warning = screen.getByRole('status');
  expect(warning.textContent).toBe(noKey.message);
  expect(warning.compareDocumentPosition(screen.getByLabelText('Decision model name')) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  expect(screen.getByLabelText(/^OpenRouter API key/).getAttribute('aria-describedby')).toBe(warning.id);
  expect(screen.getByLabelText(/^Anthropic API key/).getAttribute('aria-describedby')).toBeNull();
  expect(screen.getAllByText('Needed')).toHaveLength(1);
});

it('saves a URL, shows a refusal beside the field, and removes the stored one with an empty value', async () => {
  await show(fresh({ decider: 'ollama', decider_model: 'llama3.2' }));
  const field = screen.getByLabelText('Ollama server URL') as HTMLInputElement;

  routes['PATCH /api/settings'] = [400, { error: { code: 'invalid_input', message: 'Enter an http or https URL, such as http://localhost:11434.', path: 'ollama_url' } }];
  await fireEvent.change(field, { target: { value: 'localhost:11434' } });
  expect((await screen.findByRole('alert')).textContent).toBe('Enter an http or https URL, such as http://localhost:11434.');
  expect(field.getAttribute('aria-invalid')).toBe('true');

  routes['PATCH /api/settings'] = [200, fresh({ decider: 'ollama', decider_model: 'llama3.2', ollama_url: 'http://localhost:11434' })];
  await fireEvent.change(field, { target: { value: ' http://localhost:11434 ' } });
  await waitFor(() => expect(screen.queryByRole('alert')).toBeNull());
  expect(settings.value.ollama_url).toBe('http://localhost:11434');

  routes['PATCH /api/settings'] = [200, fresh({ decider: 'ollama', decider_model: 'llama3.2' })];
  await fireEvent.change(field, { target: { value: '' } });
  await waitFor(() => expect(settings.value.ollama_url).toBe(''));
  expect(patches()).toEqual([{ ollama_url: 'localhost:11434' }, { ollama_url: 'http://localhost:11434' }, { ollama_url: null }]);
});

it('links every key row to its provider guide in a new tab, both Cloudflare rows to the same one', async () => {
  await show(fresh());
  const guide = (label: RegExp) => screen.getByLabelText(label).closest('label')!.querySelector('a')!;
  const want: [RegExp, string][] = [
    [/^OpenRouter API key/, 'https://openrouter.ai/docs/api-reference/authentication'],
    [/^Cloudflare account ID/, 'https://developers.cloudflare.com/workers-ai/get-started/rest-api/'],
    [/^Cloudflare API token/, 'https://developers.cloudflare.com/workers-ai/get-started/rest-api/'],
    [/^Anthropic API key/, 'https://platform.claude.com/docs/en/api/overview'],
    [/^OpenAI API key/, 'https://developers.openai.com/api/docs/quickstart'],
  ];
  for (const [label, href] of want) {
    const a = guide(label);
    expect(a.textContent).toBe('How to get this');
    expect(a.getAttribute('href')).toBe(href);
    expect(a.getAttribute('target')).toBe('_blank');
    expect(a.getAttribute('rel')).toBe('noopener noreferrer');
  }
});

it('saves the Ollama decision model as soon as it is picked, with its own guide', async () => {
  await show(fresh());
  routes['PATCH /api/settings'] = [200, fresh({ decider: 'ollama-decision', warnings: [noUrl] })];
  await fireEvent.change(screen.getByLabelText('Decision model'), { target: { value: 'ollama-decision' } });
  await waitFor(() => expect(patches()).toEqual([{ decider: 'ollama-decision', decider_model: '' }]));
  expect(screen.getByRole('link', { name: 'Setup guide' }).getAttribute('href')).toBe('https://docs.ollama.com/capabilities/decision');
  expect((await screen.findByLabelText('Ollama server URL')).parentElement!.textContent).toContain('Needed');
});

it('shows the Ollama setup guide only while Ollama is the decision model', async () => {
  await show(fresh());
  expect(screen.queryByRole('link', { name: 'Setup guide' })).toBeNull();
  await fireEvent.change(screen.getByLabelText('Decision model'), { target: { value: 'ollama' } });
  const a = screen.getByRole('link', { name: 'Setup guide' });
  expect(a.getAttribute('href')).toBe('https://docs.ollama.com/quickstart');
  expect(a.getAttribute('target')).toBe('_blank');
  expect(a.getAttribute('rel')).toBe('noopener noreferrer');
});

it('keeps the keys nothing uses under a collapsed "Other providers" until it is opened', async () => {
  await show(fresh({ fallback_model: '', composer_model: '', keys: { openrouter_api_key: 'none', cloudflare_account_id: 'none', cloudflare_api_token: 'none', anthropic_api_key: 'none', openai_api_key: 'none' } }));
  const other = screen.getByText('Other providers').closest('details')!;
  expect(other.open).toBe(false);
  const inOther = (label: RegExp) => other.contains(screen.getByLabelText(label));
  expect(inOther(/^OpenRouter API key/)).toBe(false);
  expect([/^Cloudflare account ID/, /^Cloudflare API token/, /^Anthropic API key/, /^OpenAI API key/].map(inOther)).toEqual([true, true, true, true]);
  await fireEvent.click(screen.getByText('Other providers'));
  expect(other.open).toBe(true);
});

it.each<[name: 'trash_to_folder' | 'leave_own_mail', label: RegExp, help: string]>([
  ['trash_to_folder', /^Send trashed mail to MailRules Trash/, "providers empty Trash on their own; MailRules' folder is never emptied, so mail trashed by mistake can still be found"],
  ['leave_own_mail', /^Leave my own emails alone/, "mail sent from this mailbox's own address is never sorted, trashed or sent to the AI"],
])('turns %s off and on, and snaps the box back when the daemon refuses', async (name, label, help) => {
  await show(fresh());
  const box = screen.getByRole('checkbox', { name: label }) as HTMLInputElement;
  expect(box.closest('label')!.textContent).toContain(help);

  routes['PATCH /api/settings'] = [200, fresh({ [name]: false })];
  await fireEvent.click(box);
  await waitFor(() => expect(settings.value[name]).toBe(false));
  expect(box.checked).toBe(false);

  routes['PATCH /api/settings'] = [500, { error: { code: 'internal', message: 'Something went wrong.' } }];
  await fireEvent.click(box);
  await waitFor(() => expect(patches()).toEqual([{ [name]: false }, { [name]: true }]));
  await waitFor(() => expect(box.checked).toBe(false));
  expect(settings.value[name]).toBe(false);
});

describe('the Anthropic workspace', () => {
  const lookups = () => fetchMock.mock.calls.filter((c) => c[0] === '/api/settings/anthropic-workspaces').length;
  const several = { status: 'several', workspaces: [{ id: 'wrkspc_default', name: 'Default' }, { id: 'wrkspc_mail', name: 'Mail' }] };
  const needed = { code: 'anthropic_workspace_needed' as const, path: 'anthropic_workspace_id',
    message: "Your Claude key covers your whole organisation, so Claude refuses MailRules' requests until a workspace is chosen. Choose the Anthropic workspace under the key." };

  it('stays out of the way for a key that needs none, and for no key at all', async () => {
    await show(fresh());
    await waitFor(() => expect(lookups()).toBe(1));
    expect(screen.queryByLabelText('Anthropic workspace')).toBeNull();

    fetchMock.mockClear();
    cleanup();
    await show(fresh({ keys: { ...fresh().keys, anthropic_api_key: 'none' } }));
    expect(screen.queryByLabelText('Anthropic workspace')).toBeNull();
    expect(lookups()).toBe(0);
  });

  it('shows the workspace found automatically by name and ID, without asking again', async () => {
    await show(fresh({ anthropic_workspace_id: 'wrkspc_default', anthropic_workspace_name: 'Default', anthropic_workspace_found: true }));
    const row = screen.getByLabelText('Anthropic workspace').closest('div.flex-col')!;
    expect(row.textContent).toContain('Found automatically');
    expect(row.textContent).toContain('Default · wrkspc_default');
    const guide = screen.getByText('How to find it');
    expect([guide.getAttribute('href'), guide.getAttribute('target'), guide.getAttribute('rel')]).toEqual(['https://platform.claude.com/settings/workspaces', '_blank', 'noopener noreferrer']);
    expect(lookups()).toBe(0);
  });

  it('lists several to pick from, and stores the one picked', async () => {
    routes['GET /api/settings/anthropic-workspaces'] = [200, several];
    await show(fresh());
    const picker = (await screen.findByLabelText('Choose a workspace')) as HTMLSelectElement;
    expect([...picker.options].map((o) => o.textContent)).toEqual(['Choose a workspace', 'Default (wrkspc_default)', 'Mail (wrkspc_mail)']);
    expect(screen.queryByText('Found automatically')).toBeNull();

    routes['PATCH /api/settings'] = [200, fresh({ anthropic_workspace_id: 'wrkspc_mail', anthropic_workspace_name: 'Mail' })];
    await fireEvent.change(picker, { target: { value: 'wrkspc_mail' } });
    await waitFor(() => expect(settings.value.anthropic_workspace_id).toBe('wrkspc_mail'));
    expect(patches()).toEqual([{ anthropic_workspace_id: 'wrkspc_mail' }]);
    expect(screen.getByLabelText('Anthropic workspace').closest('div.flex-col')!.textContent).toContain('Mail · wrkspc_mail');
    expect(picker.value).toBe('wrkspc_mail');
  });

  it('says when the workspaces could not be looked up, takes a typed ID, and shows a refusal beside the field', async () => {
    routes['GET /api/settings/anthropic-workspaces'] = [200, { status: 'failed', workspaces: [] }];
    await show(fresh());
    expect(await screen.findByText('MailRules could not look up your workspaces. Type the workspace ID.')).toBeTruthy();
    const field = screen.getByLabelText('Anthropic workspace') as HTMLInputElement;

    const refusal = 'A workspace ID starts with wrkspc_ followed by letters and digits. Copy it from the ID column of Settings → Workspaces in the Claude Console.';
    routes['PATCH /api/settings'] = [400, { error: { code: 'invalid_input', message: refusal, path: 'anthropic_workspace_id' } }];
    await fireEvent.input(field, { target: { value: 'Default' } });
    await fireEvent.click(screen.getByRole('button', { name: 'Save Anthropic workspace' }));
    expect((await screen.findByRole('alert')).textContent).toBe(refusal);
    expect(field.getAttribute('aria-invalid')).toBe('true');

    routes['PATCH /api/settings'] = [200, fresh({ anthropic_workspace_id: 'wrkspc_01Jw' })];
    await fireEvent.input(field, { target: { value: ' wrkspc_01Jw ' } });
    await fireEvent.click(screen.getByRole('button', { name: 'Save Anthropic workspace' }));
    await waitFor(() => expect(screen.queryByRole('alert')).toBeNull());
    expect(field.value).toBe('');
    expect(screen.queryByText(/could not look up/)).toBeNull();
    expect(screen.getByLabelText('Anthropic workspace').closest('div.flex-col')!.textContent).toContain('wrkspc_01Jw');

    routes['PATCH /api/settings'] = [200, fresh()];
    await fireEvent.click(screen.getByRole('button', { name: 'Remove Anthropic workspace' }));
    await waitFor(() => expect(settings.value.anthropic_workspace_id).toBe(''));
    expect(patches()).toEqual([{ anthropic_workspace_id: 'Default' }, { anthropic_workspace_id: 'wrkspc_01Jw' }, { anthropic_workspace_id: null }]);
  });

  it('points the warning of a refused key at the field', async () => {
    routes['GET /api/settings/anthropic-workspaces'] = [200, several];
    await show(fresh({ warnings: [needed] }));
    const warning = screen.getByRole('status');
    expect(warning.textContent).toBe(needed.message);
    const field = await screen.findByLabelText('Anthropic workspace');
    expect(field.getAttribute('aria-describedby')).toBe(warning.id);
    expect(field.closest('div.flex-col')!.textContent).toContain('Needed');
  });

  it('reads the settings afresh on opening, so a refusal since the shell loaded them shows', async () => {
    routes['GET /api/settings'] = [200, fresh()];
    await load();
    routes['GET /api/settings'] = [200, fresh({ warnings: [needed] })];
    routes['GET /api/settings/anthropic-workspaces'] = [200, { status: 'failed', workspaces: [] }];
    render(Settings);
    expect((await screen.findByRole('status')).textContent).toBe(needed.message);
    expect((await screen.findByLabelText('Anthropic workspace')).getAttribute('aria-describedby')).toBe('warn-anthropic_workspace_id');
  });

  it('looks the workspace up again when the Claude key is replaced', async () => {
    await show(fresh());
    await waitFor(() => expect(lookups()).toBe(1));
    routes['PATCH /api/settings'] = [200, fresh()];
    routes['GET /api/settings/anthropic-workspaces'] = [200, several];
    await fireEvent.input(screen.getByLabelText(/^Anthropic API key/), { target: { value: 'sk-ant-new' } });
    await fireEvent.submit(screen.getByLabelText(/^Anthropic API key/).closest('form')!);
    expect(await screen.findByLabelText('Choose a workspace')).toBeTruthy();
    expect(lookups()).toBe(2);
  });
});

describe('Summary email', () => {
  const summary = (over: Partial<Saved['summary']> = {}): Saved['summary'] => ({
    ...fresh().summary, to: 'me@example.test', to_default: 'me@example.test', smtp: { configured: true, missing: [] }, ...over,
  });
  const card = () => within(screen.getByRole('region', { name: 'Summary email' }));
  const zone = Intl.DateTimeFormat().resolvedOptions().timeZone;

  it('is switched off, with the settings to set, while no mail server is configured; the preview still works', async () => {
    await show(fresh({ summary: summary({ smtp: { configured: false, missing: ['MAILRULES_SMTP_HOST', 'MAILRULES_SMTP_FROM'] } }) }));
    expect((card().getByRole('checkbox', { name: /^Send me a summary/ }) as HTMLInputElement).disabled).toBe(true);
    expect(card().getByText('To send it, set MAILRULES_SMTP_HOST and MAILRULES_SMTP_FROM, then restart MailRules.')).toBeTruthy();
    expect((card().getByRole('button', { name: 'Send a test email' }) as HTMLButtonElement).disabled).toBe(true);
    expect((card().getByRole('button', { name: 'Show preview' }) as HTMLButtonElement).disabled).toBe(false);
  });

  it('switching on saves enabled with the browser time zone, and a refusal snaps the switch back', async () => {
    await show(fresh({ summary: summary() }));
    const box = card().getByRole('checkbox', { name: /^Send me a summary/ }) as HTMLInputElement;
    routes['PATCH /api/settings'] = [200, fresh({ summary: summary({ enabled: true, next_at: 1_800_000_000 }) })];
    await fireEvent.click(box);
    await waitFor(() => expect(patches()).toEqual([{ summary: { enabled: true, time_zone: zone } }]));
    await card().findByText(/^Next one: /);

    routes['PATCH /api/settings'] = [409, { error: { code: 'smtp_not_configured', message: 'Set MAILRULES_SMTP_HOST first.', path: 'summary.enabled' } }];
    await fireEvent.click(box);
    await fireEvent.click(box);
    await waitFor(() => expect(patches()).toHaveLength(3));
    await waitFor(() => expect(box.checked).toBe(true));
  });

  it('a refused switch-on unticks the box again', async () => {
    await show(fresh({ summary: summary() }));
    routes['PATCH /api/settings'] = [409, { error: { code: 'smtp_not_configured', message: 'No mail server.', path: 'summary.enabled' } }];
    const box = card().getByRole('checkbox', { name: /^Send me a summary/ }) as HTMLInputElement;
    await fireEvent.click(box);
    await waitFor(() => expect(patches()).toHaveLength(1));
    await waitFor(() => expect(box.checked).toBe(false));
  });

  it('weekly shows the day, and frequency, day, time and address each save', async () => {
    await show(fresh({ summary: summary() }));
    expect(card().queryByLabelText('On')).toBeNull();
    routes['PATCH /api/settings'] = [200, fresh({ summary: summary({ frequency: 'weekly' }) })];
    await fireEvent.change(card().getByLabelText('How often'), { target: { value: 'weekly' } });
    const day = await card().findByLabelText('On');
    await fireEvent.change(day, { target: { value: 'friday' } });
    await fireEvent.change(card().getByLabelText('At'), { target: { value: '18:30' } });
    const to = card().getByLabelText('Send to') as HTMLInputElement;
    expect(to.placeholder).toBe('me@example.test');
    await fireEvent.change(to, { target: { value: 'other@example.test' } });
    await fireEvent.change(to, { target: { value: '' } });
    await waitFor(() => expect(patches()).toHaveLength(5));
    expect(patches()).toEqual([
      { summary: { frequency: 'weekly', time_zone: zone } },
      { summary: { weekday: 'friday', time_zone: zone } },
      { summary: { time: '18:30', time_zone: zone } },
      { summary: { to: 'other@example.test', time_zone: zone } },
      { summary: { to: null, time_zone: zone } },
    ]);
  });

  it('sends a test email and says where, or shows why it failed', async () => {
    await show(fresh({ summary: summary() }));
    routes['POST /api/summary/test'] = [200, { to: 'me@example.test', subject: 'x' }];
    await fireEvent.click(card().getByRole('button', { name: 'Send a test email' }));
    expect((await card().findByRole('status')).textContent).toBe('Sent to me@example.test.');
    expect(fetchMock.mock.calls.some((c) => c[0] === '/api/summary/test' && c[1].method === 'POST')).toBe(true);

    routes['POST /api/summary/test'] = [503, { error: { code: 'send_failed', message: 'The mail server refused the login.' } }];
    await fireEvent.click(card().getByRole('button', { name: 'Send a test email' }));
    expect((await card().findByRole('alert')).textContent).toBe('The mail server refused the login.');
  });

  it('shows the preview with its subject in a sandboxed frame', async () => {
    await show(fresh({ summary: summary() }));
    routes['GET /api/summary/preview'] = [200, { to: 'me@example.test', subject: '142 sorted, 3 need you', text: '', html: '<html><body>Hi</body></html>', period_start: 0, period_end: 1, dry_run: true }];
    await fireEvent.click(card().getByRole('button', { name: 'Show preview' }));
    const frame = (await card().findByTitle('Summary email preview')) as HTMLIFrameElement;
    expect(frame.getAttribute('src')).toMatch(/^\/api\/summary\/preview\.html\?at=\d+$/);
    expect(frame.getAttribute('sandbox')).toBe('allow-popups allow-popups-to-escape-sandbox');
    expect(card().getByText('142 sorted, 3 need you')).toBeTruthy();
    expect(card().getByText(/^Dry-run is on/)).toBeTruthy();
    await fireEvent.click(card().getByRole('button', { name: 'Hide preview' }));
    expect(card().queryByTitle('Summary email preview')).toBeNull();
  });
});

describe('Notifications and webhooks', () => {
  const on = () => fresh({ features: { ...fresh().features, notifications: true } });
  const card = () => within(screen.getByRole('region', { name: 'Notifications and webhooks' }));
  const dest = (over: Partial<Destination> = {}): Destination => ({ id: 1, name: 'Team channel', kind: 'slack', url: 'https://hooks.slack.com/…bX9z', address_deleted: false, needs_https: false, created_at: 1791276732, deliveries: [], ...over });

  beforeEach(() => {
    Object.assign(notifications, { kinds: [], destinations: [], loaded: false, error: '' });
    routes['GET /api/notifications'] = [200, { kinds: ['webhook', 'slack'], destinations: [] }];
  });

  it.each([
    [false, false],
    [true, true],
  ])('with features.notifications %s, the section is shown: %s', async (feature, shown) => {
    await show(feature ? on() : fresh());
    await waitFor(() => expect(!!screen.queryByRole('region', { name: 'Notifications and webhooks' })).toBe(shown));
    expect(fetchMock.mock.calls.some((c) => c[0] === '/api/notifications')).toBe(shown);
  });

  it('adds a webhook and shows its signing secret once, until Done', async () => {
    await show(on());
    routes['POST /api/notifications/destinations'] = [201, { destination: dest({ id: 4, name: 'My server', kind: 'webhook', url: 'https://example.com/…ules' }), secret: 'whsec_abc123' }];
    await card().findByLabelText('Name');
    expect((card().getByLabelText('Kind') as HTMLSelectElement).value).toBe('webhook');
    expect(card().getByLabelText('Address').getAttribute('placeholder')).toBe('https://example.com/mailrules');
    await fireEvent.input(card().getByLabelText('Name'), { target: { value: ' My server ' } });
    await fireEvent.input(card().getByLabelText('Address'), { target: { value: 'https://example.com/mailrules' } });
    await fireEvent.click(card().getByRole('button', { name: 'Add' }));

    const box = await card().findByRole('status');
    const post = fetchMock.mock.calls.find((c) => c[0] === '/api/notifications/destinations')!;
    expect(JSON.parse(post[1].body as string)).toEqual({ name: 'My server', kind: 'webhook', url: 'https://example.com/mailrules' });
    expect(box.textContent).toContain('Signing secret for My server. It is shown only now');
    expect(within(box).getByText('whsec_abc123')).toBeTruthy();
    expect(card().getByRole('article', { name: 'My server' })).toBeTruthy();
    expect((card().getByLabelText('Name') as HTMLInputElement).value).toBe('');

    await fireEvent.click(within(box).getByRole('button', { name: 'Done' }));
    expect(card().queryByRole('status')).toBeNull();
    expect(card().queryByText('whsec_abc123')).toBeNull();
  });

  it('shows a refused address at the address field', async () => {
    await show(on());
    const message = 'A Slack destination must be a Slack incoming webhook, https://hooks.slack.com/….';
    routes['POST /api/notifications/destinations'] = [400, { error: { code: 'invalid_input', message, path: 'url' } }];
    await card().findByLabelText('Kind');
    await fireEvent.change(card().getByLabelText('Kind'), { target: { value: 'slack' } });
    expect(card().getByLabelText('Address').getAttribute('placeholder')).toBe('https://hooks.slack.com/services/…');
    await fireEvent.input(card().getByLabelText('Name'), { target: { value: 'Team' } });
    await fireEvent.input(card().getByLabelText('Address'), { target: { value: 'https://example.com' } });
    await fireEvent.click(card().getByRole('button', { name: 'Add' }));

    const alert = await card().findByRole('alert');
    expect(alert.textContent).toBe(message);
    const field = card().getByLabelText('Address');
    expect(field.getAttribute('aria-invalid')).toBe('true');
    expect(field.getAttribute('aria-describedby')).toBe(alert.id);
    expect(card().getByLabelText('Name').getAttribute('aria-invalid')).toBeNull();
    expect(JSON.parse(fetchMock.mock.calls.find((c) => c[0] === '/api/notifications/destinations')![1].body as string).kind).toBe('slack');
  });

  it('lists each destination with its recent deliveries, sent and failed', async () => {
    routes['GET /api/notifications'] = [200, {
      kinds: ['webhook', 'slack'],
      destinations: [
        dest({ deliveries: [
          { at: 1791276732, rule_id: 3, rule_name: 'Invoices', status: 'failed', reason: 'Slack answered 404.' },
          { at: 1791276000, rule_id: null, rule_name: 'Old rule', status: 'sent', reason: '' },
        ] }),
        dest({ id: 2, name: 'Gone', kind: 'webhook', url: 'https://example.com/…ules', address_deleted: true }),
        dest({ id: 3, name: 'Old hook', kind: 'webhook', url: 'http://192.168.1.5/…hook', needs_https: true }),
      ],
    }];
    await show(on());
    const team = within(await card().findByRole('article', { name: 'Team channel' }));
    expect(team.getByText('https://hooks.slack.com/…bX9z')).toBeTruthy();
    expect(team.getByText(/^Slack/)).toBeTruthy();
    const rows = team.getAllByRole('listitem').map((li) => li.textContent);
    expect(rows[0]).toContain('Invoices');
    expect(rows[0]).toContain('Failed: Slack answered 404.');
    expect(rows[1]).toContain('Old rule');
    expect(rows[1]).toContain('Sent');
    expect(team.getByText('Failed: Slack answered 404.').className).toContain('text-trash');

    const gone = within(card().getByRole('article', { name: 'Gone' }));
    expect(gone.getByText('Nothing delivered yet.')).toBeTruthy();
    expect(gone.getByText(/Its address was deleted/).className).toContain('text-review');
    expect(team.queryByText(/Its address was deleted/)).toBeNull();
    const old = within(card().getByRole('article', { name: 'Old hook' }));
    expect(old.getByText(/^Needs a new address/).className).toContain('text-review');
    expect(team.queryByText(/Needs a new address/)).toBeNull();
  });

  it('removes a destination once confirmed', async () => {
    routes['GET /api/notifications'] = [200, { kinds: ['slack'], destinations: [dest()] }];
    routes['DELETE /api/notifications/destinations/1'] = [204];
    await show(on());
    await fireEvent.click(await card().findByRole('button', { name: 'Remove Team channel' }));
    expect(fetchMock.mock.calls.some((c) => c[1].method === 'DELETE')).toBe(false);
    await fireEvent.click(card().getByRole('button', { name: 'Yes, remove it' }));
    await waitFor(() => expect(card().queryByRole('article', { name: 'Team channel' })).toBeNull());
    expect(fetchMock.mock.calls.filter((c) => c[1].method === 'DELETE').map((c) => c[0])).toEqual(['/api/notifications/destinations/1']);
    expect(card().getByText('No destinations yet.')).toBeTruthy();
  });
});

describe('Delete my account', () => {
  const on = () => fresh({ server: { version: 'dev', data_dir: '', listen: '', mode: 'cloud' }, features: { ...fresh().features, delete_account: true } });
  const card = () => within(screen.getByRole('region', { name: 'Account' }));
  const confirmButton = () => card().getAllByRole('button', { name: 'Delete my account' })[1] as HTMLButtonElement;
  const type = (value: string) => fireEvent.input(card().getByLabelText(/^Type your email address/), { target: { value } });
  let go: MockInstance<(url: string) => void>;

  beforeEach(() => {
    Object.assign(auth, { status: 'in', user: { id: 1, email: 'dee@example.com' }, members: 1, signIn: '/api/sso/start', signOut: '/api/sso/end' });
    go = vi.spyOn(navigate, 'to').mockImplementation(() => {});
  });
  afterEach(() => vi.restoreAllMocks());

  it.each([
    [false, false],
    [true, true],
  ])('with features.delete_account %s, the card is shown: %s', async (feature, shown) => {
    await show(feature ? on() : fresh());
    expect(!!screen.queryByRole('region', { name: 'Account' })).toBe(shown);
    expect(!!screen.queryByRole('button', { name: 'Delete my account' })).toBe(shown);
  });

  it('says what goes now and within 30 days, and deletes only once the email typed matches', async () => {
    routes['POST /api/auth/delete-account'] = [204];
    await show(on());
    expect(card().getByText('Signed in as dee@example.com.')).toBeTruthy();
    await fireEvent.click(card().getByRole('button', { name: 'Delete my account' }));

    const dialog = card().getByRole('alertdialog', { name: 'Delete your account?' });
    expect(dialog.textContent).toContain('Right away: you are signed out, your mailboxes stop being sorted, and their passwords and sign-in tokens are deleted, with your model API keys and notification addresses.');
    expect(dialog.textContent).toContain('Within 30 days: your rules, activity and settings are deleted.');
    expect(dialog.textContent).toContain('For up to 180 days, or one year from 13 May 2027: server logs keep your account number and IP address');
    expect(dialog.textContent).toContain('This cannot be undone.');
    expect(document.activeElement).toBe(card().getByLabelText('Type your email address, dee@example.com, to confirm'));

    expect(confirmButton().disabled).toBe(true);
    await type('dee@example.co');
    expect(confirmButton().disabled).toBe(true);
    await type('someone@example.com');
    expect(confirmButton().disabled).toBe(true);
    await fireEvent.submit(dialog.querySelector('form')!);
    expect(fetchMock.mock.calls.some((c) => c[0] === '/api/auth/delete-account')).toBe(false);

    await type(' DEE@example.com ');
    expect(confirmButton().disabled).toBe(false);
    await fireEvent.click(confirmButton());
    await waitFor(() => expect(auth.status).toBe('login'));
    const post = fetchMock.mock.calls.find((c) => c[0] === '/api/auth/delete-account')!;
    expect([post[1].method, JSON.parse(post[1].body as string)]).toEqual(['POST', { email: 'DEE@example.com' }]);
    expect(auth.user).toBeNull();
    expect(go.mock.calls.map((c) => c[0])).toEqual(['/api/sso/end']);
  });

  it('shows why nothing was deleted and keeps the person signed in', async () => {
    const message = 'The sign-in service could not delete your account, so nothing was deleted. Try again in a few minutes.';
    routes['POST /api/auth/delete-account'] = [503, { error: { code: 'sign_in_error', message } }];
    await show(on());
    await fireEvent.click(card().getByRole('button', { name: 'Delete my account' }));
    await type('dee@example.com');
    await fireEvent.click(confirmButton());

    const alert = await card().findByRole('alert');
    expect(alert.textContent).toBe(message);
    expect(card().getByLabelText(/^Type your email address/).getAttribute('aria-describedby')).toBe(alert.id);
    expect(auth.status).toBe('in');
    expect(go).not.toHaveBeenCalled();
    expect(confirmButton().disabled).toBe(false);
  });

  // Who is told that their paid plan ends (MAI-412): only someone who pays, and whose team goes too.
  it.each([
    ['alone on a paid plan', 1, { subscribed: true, read_only: false }, true],
    ['alone on a cancelled plan that still runs', 1, { subscribed: true, read_only: false, status: 'cancels_at_period_end' }, true],
    ['in a team that stays', 2, { subscribed: true, read_only: false }, false],
    ['on the trial', 1, { subscribed: false, read_only: false }, false],
    ['on a plan that ended', 1, { subscribed: true, read_only: true }, false],
    ['self-hosted, with no plans', 1, null, false],
  ])('%s, the window says the paid plan ends: %3$s', async (_who, members, value, told) => {
    auth.members = members;
    plan.value = value as PlanInfo | null;
    try {
      await show(on());
      await fireEvent.click(card().getByRole('button', { name: 'Delete my account' }));
      const text = card().getByRole('alertdialog').textContent;
      const said = "Your paid plan ends at once and won't renew. If a payment is already being taken, we'll refund it. To ask for a refund within 14 days of your first payment, write to support@mailrules.app.";
      expect(text?.includes(said)).toBe(told);
      expect(text?.includes('paid plan')).toBe(told);
    } finally {
      plan.value = null;
    }
  });

  it('says a team member keeps the team its rules', async () => {
    auth.members = 3;
    await show(on());
    await fireEvent.click(card().getByRole('button', { name: 'Delete my account' }));
    const dialog = card().getByRole('alertdialog');
    expect(dialog.textContent).toContain('Within 30 days: your mailboxes and their activity are deleted. Your team keeps its rules and settings.');
    expect(dialog.textContent).not.toContain('model API keys');
  });

  it.each([
    ['Cancel', (d: HTMLElement) => fireEvent.click(within(d).getByRole('button', { name: 'Cancel' }))],
    ['Escape', (d: HTMLElement) => fireEvent.keyDown(within(d).getByLabelText(/^Type your email address/), { key: 'Escape' })],
  ])('%s closes it, deleting nothing, and gives focus back', async (_how, close) => {
    await show(on());
    const opener = card().getByRole('button', { name: 'Delete my account' });
    await fireEvent.click(opener);
    expect(opener.getAttribute('aria-expanded')).toBe('true');
    await type('dee@example.com');
    await close(card().getByRole('alertdialog'));
    expect(card().queryByRole('alertdialog')).toBeNull();
    expect(document.activeElement).toBe(opener);
    expect(fetchMock.mock.calls.some((c) => c[0] === '/api/auth/delete-account')).toBe(false);

    // Opened again, it starts empty.
    await fireEvent.click(opener);
    expect((card().getByLabelText(/^Type your email address/) as HTMLInputElement).value).toBe('');
  });
});

it("shows a Member the team's settings with every control off, but keeps Appearance theirs", async () => {
  auth.user = { id: 3, email: 'cy@example.com', role: 'member' };
  try {
    await show(fresh());
    expect(screen.getByText('Shared with your team: only an Owner or Admin changes these.')).toBeTruthy();
    expect(screen.getByLabelText('Fallback model').matches(':disabled')).toBe(true);
    expect(screen.getByRole('checkbox', { name: /^Dry-run/ }).matches(':disabled')).toBe(true);
    expect(screen.getByRole('combobox', { name: 'Appearance' }).matches(':disabled')).toBe(false);
  } finally {
    auth.user = null;
  }
});

describe('Company sign-in', () => {
  const on = (features: Partial<Saved['features']> = {}) => fresh({ features: { ...fresh().features, billing: true, team: true, company_sign_in: true, ...features } });
  const card = () => within(screen.getByRole('region', { name: 'Company sign-in' }));
  const as = (role: 'owner' | 'admin' | 'member') => (auth.user = { id: 1, email: role + '@team.test', role });
  const teamPlan = (seats: number, allowed: boolean): PlanInfo => ({
    plan: 'team', interval: 'month', status: 'active', period_end: null, seats, seats_agreed: seats, seats_used: 3, company_sign_in: { allowed, add_on: false, included_seats: 10, ends_at: null },
    trial_ends_at: 0, trial_days_left: null, ended_at: null, secrets_deleted: false, secrets_deleted_at: null, removed_at: null, read_only: false, subscribed: true, note: null,
    plans: [{ id: 'team', name: 'Team', prices: { month: '$8 a seat a month' }, includes: [], mailboxes: 5, ai_emails: 5000, features: ['team'], per_seat: true, min_seats: 2, max_seats: 20,
      company_sign_in: { included_seats: 10, prices: { month: '$180 a month', year: '$1,800 a year' } } }],
  });
  afterEach(() => {
    auth.user = null;
    plan.value = null;
  });

  it('shows an Admin how it stands, and opens the one-time setup link it asks for', async () => {
    as('admin');
    const assign = vi.fn();
    vi.stubGlobal('location', { ...window.location, assign });
    routes['GET /api/company-sign-in'] = [200, { status: 'domain_pending' }];
    routes['POST /api/company-sign-in/portal'] = [200, { url: 'https://setup.example/portal?token=once' }];
    await show(on());
    expect(await card().findByText('Domain not verified')).toBeTruthy();
    expect(card().getByRole('button', { name: 'Verify your domain' }).className).toContain('btn-primary');
    await fireEvent.click(card().getByRole('button', { name: 'Verify your domain' }));
    await waitFor(() => expect(assign).toHaveBeenCalledWith('https://setup.example/portal?token=once'));
    const post = fetchMock.mock.calls.find((c) => c[0] === '/api/company-sign-in/portal')!;
    expect(JSON.parse(post[1].body as string)).toEqual({ intent: 'domain_verification' });
  });

  it('says why the link could not be had', async () => {
    routes['GET /api/company-sign-in'] = [200, { status: 'not_set_up' }];
    routes['POST /api/company-sign-in/portal'] = [503, { error: { code: 'sign_in_error', message: 'The sign-in service could not be reached. Try again in a minute.' } }];
    await show(on());
    await fireEvent.click(await card().findByRole('button', { name: 'Set up company sign-in' }));
    expect((await card().findByRole('alert')).textContent).toBe('The sign-in service could not be reached. Try again in a minute.');
  });

  it('is not shown to a Member, who is not asked anything', async () => {
    as('member');
    await show(on());
    expect(screen.queryByRole('region', { name: 'Company sign-in' })).toBeNull();
    expect(fetchMock.mock.calls.some((c) => c[0] === '/api/company-sign-in')).toBe(false);
  });

  it('offers an Owner of a team that may not use it the way to get it', async () => {
    as('owner');
    plan.value = teamPlan(3, false);
    await show(on({ company_sign_in: false }));
    expect(card().getByText(/comes with the Team plan from 10 seats, and your plan has 3\. Add it on Plan and billing for \$180 a month/)).toBeTruthy();
    expect(card().getByRole('link', { name: 'Open Plan and billing' }).getAttribute('href')).toBe('#/plan');
    expect(fetchMock.mock.calls.some((c) => c[0] === '/api/company-sign-in')).toBe(false);
  });

  it('tells an Owner whose team lost it when it stops, also on a plan that never has it', async () => {
    as('owner');
    const lost = (ends_at: number | null, more: Partial<PlanInfo> = {}): PlanInfo => {
      const p = { ...teamPlan(3, false), ...more };
      return { ...p, company_sign_in: { ...p.company_sign_in!, ends_at } };
    };
    const stops = /^Company sign-in stops on 14 Mar 2099\. From then on your team signs in by email\.$/;
    const day = new Date(2099, 2, 14, 12).getTime() / 1000;
    vi.spyOn(Date.prototype, 'toLocaleDateString').mockImplementation(function (this: Date) {
      return `${this.getDate()} ${['Jan', 'Feb', 'Mar'][this.getMonth()]} ${this.getFullYear()}`;
    });
    try {
      for (const p of [lost(day), lost(day, { plan: 'pro', seats: null })]) {
        plan.value = p;
        await show(on({ company_sign_in: false }));
        expect(card().getByText(stops)).toBeTruthy();
        expect(card().getByRole('link', { name: 'Open Plan and billing' })).toBeTruthy();
        cleanup();
      }
      // The day has passed, or the team never had it.
      for (const p of [lost(Date.now() / 1000 - 60), lost(null)]) {
        plan.value = p;
        await show(on({ company_sign_in: false }));
        expect(card().queryByText(/stops on/)).toBeNull();
        cleanup();
      }
    } finally {
      vi.mocked(Date.prototype.toLocaleDateString).mockRestore();
    }
  });

  it('is not offered to an Admin of a team that may not use it, nor in a build that does not sell it', async () => {
    as('admin');
    plan.value = teamPlan(3, false);
    await show(on({ company_sign_in: false }));
    expect(screen.queryByRole('region', { name: 'Company sign-in' })).toBeNull();
    cleanup();
    as('owner');
    plan.value = { ...teamPlan(3, false), company_sign_in: null };
    await show(on({ company_sign_in: false }));
    expect(screen.queryByRole('region', { name: 'Company sign-in' })).toBeNull();
  });
});

// The page reads the settings again by itself after its event stream was broken (refresh.ts), also while someone is choosing.
describe('when the settings are read again', () => {
  const again = async (saved: Saved) => {
    routes['GET /api/settings'] = [200, saved];
    await load();
    await tick();
  };
  const input = (label: string | RegExp) => screen.getByLabelText(label) as HTMLInputElement;
  const summary = (over: Partial<Saved['summary']> = {}) => ({ ...fresh().summary, to: 'ana@example.com', to_default: 'ana@example.com', ...over });

  it.each<[string, Partial<Saved>]>([
    ['unchanged', {}],
    ['with another decision model saved elsewhere', { decider: 'openai', decider_model: 'gpt-4o-mini' }],
  ])('%s, keeps a decision model that is chosen but not saved yet, and saves it once it is named', async (_, elsewhere) => {
    await show(fresh());
    await fireEvent.change(input('Decision model'), { target: { value: 'ollama' } });
    await again(fresh(elsewhere));
    expect([input('Decision model').value, input('Decision model name').value]).toEqual(['ollama', '']);
    expect(screen.getByLabelText('Ollama server URL')).toBeTruthy();

    await fireEvent.input(input('Decision model name'), { target: { value: 'llama3.2' } });
    await again(fresh(elsewhere));
    expect([input('Decision model').value, input('Decision model name').value]).toEqual(['ollama', 'llama3.2']);

    routes['PATCH /api/settings'] = [200, fresh({ decider: 'ollama', decider_model: 'llama3.2' })];
    await fireEvent.change(input('Decision model name'));
    await waitFor(() => expect(patches()).toEqual([{ decider: 'ollama', decider_model: 'llama3.2' }]));
    // Saved: the fields follow what is saved again.
    await again(fresh({ decider: 'clef', decider_model: 'x' }));
    expect([input('Decision model').value, input('Decision model name').value]).toEqual(['clef', 'x']);
  });

  it('shows what was saved elsewhere while nothing is half-chosen, also once a choice is taken back', async () => {
    await show(fresh());
    await again(fresh({ decider: 'openai', decider_model: 'gpt-4o-mini' }));
    expect([input('Decision model').value, input('Decision model name').value]).toEqual(['openai', 'gpt-4o-mini']);

    await fireEvent.input(input('Decision model name'), { target: { value: 'gpt' } });
    await fireEvent.input(input('Decision model name'), { target: { value: 'gpt-4o-mini' } });
    await again(fresh());
    expect([input('Decision model').value, input('Decision model name').value]).toEqual(['jev', '']);
  });

  // Each field: what the person enters, how the page then shows it, and another value saved elsewhere with how that shows.
  const saved = () => fresh({ decider: 'openai', decider_model: 'm', summary: summary() });
  it.each<[string | RegExp, string, Partial<Saved>, string]>([
    ['Fallback model', 'openai:g', { fallback_model: 'ollama:x' }, 'ollama:x'],
    ['Rule composer model', 'openai:g', { composer_model: 'ollama:x' }, 'ollama:x'],
    ['Keep email snippets for', '9', { retention_days: 7 }, '7'],
    [/^Unsure below/, '20', { escalate_below: 0.6 }, '60'],
    [/^Act at/, '20', { min_confidence: 0.6 }, '60'],
    ['Endpoint URL', 'https://a.example', { openai_base_url: 'https://b.example' }, 'https://b.example'],
    ['At', '09:30', { summary: summary({ time: '07:00' }) }, '07:00'],
    ['Send to', 'ben@', { summary: summary({ to: 'cat@example.com' }) }, 'cat@example.com'],
  ])('keeps what is being entered in "%s", and else shows what was saved elsewhere', async (label, entered, elsewhere, shows) => {
    await show(saved());
    await fireEvent.input(input(label), { target: { value: entered } });
    await again(saved());
    expect(input(label).value).toBe(entered);
    await again({ ...saved(), ...elsewhere });
    expect(input(label).value).toBe(entered);

    // Saved: from then on it follows what is saved, here a value the daemon wrote its own way.
    routes['PATCH /api/settings'] = [200, { ...saved(), ...elsewhere }];
    await fireEvent.change(input(label));
    await waitFor(() => expect(input(label).value).toBe(shows));
    const before = { ...saved() };
    await again(before);
    expect(input(label).value).not.toBe(shows);
  });

  it('shows the saved value when a save is refused, also when a character was typed and deleted meanwhile', async () => {
    await show(saved());
    const answers = slowSaves();
    const box = input('Fallback model');
    await fireEvent.change(box, { target: { value: 'nope' } });
    await fireEvent.input(box, { target: { value: 'nopex' } });
    await fireEvent.input(box, { target: { value: 'nope' } });
    answers[0](400, { error: { code: 'invalid_input', message: 'No such model.', path: 'fallback_model' } });
    await waitFor(() => expect(box.value).toBe('claude-haiku-4-5'));
  });

  it('keeps a refused URL with its error when a character is typed and deleted', async () => {
    await show(saved());
    routes['PATCH /api/settings'] = [400, { error: { code: 'invalid_input', message: 'Enter an http or https URL.', path: 'openai_base_url' } }];
    const box = input('Endpoint URL');
    await fireEvent.change(box, { target: { value: 'nope' } });
    await screen.findByRole('alert');
    await fireEvent.input(box, { target: { value: 'nopex' } });
    await fireEvent.input(box, { target: { value: 'nope' } });
    await fireEvent.blur(box);
    expect([box.value, screen.queryByRole('alert')?.textContent]).toEqual(['nope', 'Enter an http or https URL.']);
  });

  const holds = (s: Saved) => waitFor(() => expect(settings.value).toMatchObject({ fallback_model: s.fallback_model, min_confidence: s.min_confidence })).then(tick);

  it('on a slow connection, going back to the first of two saved values keeps it and saves it', async () => {
    await show(saved());
    const answers = slowSaves();
    const box = input('Fallback model');
    await fireEvent.change(box, { target: { value: 'ollama:b' } });
    await fireEvent.change(box, { target: { value: 'ollama:c' } });
    await fireEvent.input(box, { target: { value: 'ollama:b' } });
    for (const [i, fallback_model] of ['ollama:b', 'ollama:c'].entries()) {
      answers[i](200, { ...saved(), fallback_model });
      await holds({ ...saved(), fallback_model });
      expect(box.value).toBe('ollama:b');
    }
    await fireEvent.change(box);
    answers[2](200, { ...saved(), fallback_model: 'ollama:b' });
    await holds({ ...saved(), fallback_model: 'ollama:b' });
    expect(patches().map((p) => p.fallback_model)).toEqual(['ollama:b', 'ollama:c', 'ollama:b']);
    expect(box.value).toBe('ollama:b');
  });

  it('on a slow connection, a slider moved right, right, left does not jump', async () => {
    await show(saved());
    const answers = slowSaves();
    const box = input(/^Act at/);
    for (const value of ['76', '77', '76']) await fireEvent.change(box, { target: { value } });
    for (const [i, min_confidence] of [0.76, 0.77, 0.76].entries()) {
      answers[i](200, { ...saved(), min_confidence });
      await holds({ ...saved(), min_confidence });
      expect(box.value).toBe('76');
    }
    expect(patches().map((p) => p.min_confidence)).toEqual([0.76, 0.77, 0.76]);
  });

  it('keeps the kind chosen for a new destination', async () => {
    const list = (kinds: string[]) => [200, { kinds, destinations: [] }] as Reply;
    routes['GET /api/notifications'] = list(['webhook', 'slack']);
    await show(fresh({ features: { ...fresh().features, notifications: true } }));
    const kind = (await screen.findByLabelText('Kind')) as HTMLSelectElement;
    await fireEvent.change(kind, { target: { value: 'slack' } });
    await loadNotifications();
    await tick();
    expect(kind.value).toBe('slack');
    routes['GET /api/notifications'] = list(['webhook']); // no longer offered
    await loadNotifications();
    await tick();
    expect(kind.value).toBe('webhook');
  });
});
