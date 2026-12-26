import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
import { router } from 'svelte-spa-router';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import type { Preset } from '../lib/api/accounts';
import type { Settings as Saved } from '../lib/api/settings';
import { accounts } from '../lib/state/accounts.svelte';
import { addTemplatesByName } from '../lib/state/compose.svelte';
import { firstRun, type Step } from '../lib/state/firstrun.svelte';
import { auth } from '../lib/state/auth.svelte';
import { setupReturn } from '../lib/state/oneclick';
import { load, settings } from '../lib/state/settings.svelte';
import Setup from './Setup.svelte';

vi.mock('../lib/state/compose.svelte', () => ({ addTemplatesByName: vi.fn() }));

// GET /api/presets in a build whose module offers one-click Google sign-in (Google Workspace only).
const gmail: Preset = { name: 'gmail', label: 'Gmail', host: 'imap.gmail.com', port: 993, tls_mode: 'implicit', help_url: '', local_part_login: false,
  secret_label: 'App password', password: true, one_click_url: '/api/oauth/start?provider=gmail', form_url: null,
  workspace: { client_id: '1234-abc.apps.googleusercontent.com', admin_help_url: null } };

// GET /api/settings from a fresh daemon with no keys anywhere.
const fresh = (over: Partial<Saved> = {}): Saved => ({
  dry_run: true, decider: 'jev', decider_model: '', fallback_model: 'claude-haiku-4-5', fallback_active: true, fallback_note: '', composer_model: 'claude-haiku-4-5',
  escalate_below: 0.75, min_confidence: 0.75, retention_days: 30, trash_to_folder: true, leave_own_mail: true, openai_base_url: '', ollama_url: '',
  anthropic_workspace_id: '', anthropic_workspace_name: '', anthropic_workspace_found: false,
  keys: { openrouter_api_key: 'none', cloudflare_account_id: 'none', cloudflare_api_token: 'none', anthropic_api_key: 'none', openai_api_key: 'none' },
  warnings: [],
  server: { version: 'dev', data_dir: './data', listen: '127.0.0.1:8080', mode: 'selfhost' },
  limits: { test_default: 200, test_max: 2000, check_max: 2000 },
  features: { notifications: false, timed_actions: false, draft_replies: false, billing: false, unsubscribe: false, oauth_providers: false, suggest: false, delete_account: false, move_questions: false, team: false, company_sign_in: false },
  summary: { enabled: false, frequency: 'daily', weekday: 'monday', time: '08:00', time_zone: 'UTC', to: '', to_default: '', smtp: { configured: false, missing: [] }, last_sent_at: null, next_at: null },
  ...over,
});
const warn = (code: 'decider_not_ready' | 'composer_not_ready', path: string, message: string) => ({ code, path, message });
// The warnings a daemon with no keys answers.
const noOpenRouter = warn('decider_not_ready', 'keys.openrouter_api_key', 'The jev decision model needs an OpenRouter API key. Until it is set, rules that need a model are passed over.');
const noClaude = warn('composer_not_ready', 'keys.anthropic_api_key', 'The rule composer model, claude-haiku-4-5, needs a Claude (Anthropic) API key. Until it is set, Describe it, Rewrite with AI and Suggest from my mail do not work.');
const noCloudflareId = warn('decider_not_ready', 'keys.cloudflare_account_id', 'The clef decision model needs a Cloudflare account ID. Until it is set, rules that need a model are passed over.');
const noCloudflareToken = warn('decider_not_ready', 'keys.cloudflare_api_token', 'The clef decision model needs a Cloudflare API token. Until it is set, rules that need a model are passed over.');
const noOllama = warn('decider_not_ready', 'ollama_url', 'The ollama decision model needs the URL of your Ollama server. Until it is set, rules that need a model are passed over.');

type Reply = [status: number, body?: unknown];
let routes: Record<string, Reply>;
const fetchMock = vi.fn(async (url: string, init: RequestInit) => {
  const r = routes[`${init.method} ${url}`];
  if (!r) throw new Error(`unexpected ${init.method} ${url}`);
  return new Response(JSON.stringify(r[1]), { status: r[0] });
});
const patches = () => fetchMock.mock.calls.filter((c) => c[1].method === 'PATCH').map((c) => JSON.parse(c[1].body as string));
const statuses = () => screen.queryAllByRole('status').map((s) => s.textContent);
const continueButton = () => screen.getByRole('button', { name: 'Continue' }) as HTMLButtonElement;
/** The provider key fields on the step, top to bottom, by their label. */
const keyFields = () => screen.queryAllByLabelText(/API key|Cloudflare/).map((f) => f.closest('label')!.firstElementChild!.firstChild!.textContent!.trim());

/** Opens the guide on `step` the way the shell does: the settings are loaded first. */
async function show(step: Step, saved = fresh({ warnings: [noOpenRouter, noClaude] })) {
  routes['GET /api/settings'] = [200, saved];
  await load();
  firstRun.step = step;
  render(Setup);
}

beforeEach(() => {
  routes = {
    'GET /api/presets': [200, { items: [{ name: 'icloud', label: 'iCloud Mail', host: 'imap.mail.me.com', port: 993, tls_mode: 'implicit', help_url: '', local_part_login: true, secret_label: 'App-specific password', password: true, one_click_url: null }] }],
  };
  fetchMock.mockClear();
  vi.stubGlobal('fetch', fetchMock);
  Object.assign(settings, { loaded: false, error: '' });
  Object.assign(accounts, { list: [], loaded: true, error: '', presets: [], presetsError: '' });
  Object.assign(firstRun, { offered: false, step: null });
  location.hash = '#/setup';
});
afterEach(() => vi.unstubAllGlobals());

it('gives way to Overview when it was not opened by creating the admin account', async () => {
  routes['GET /api/settings'] = [200, fresh()];
  await load();
  render(Setup);
  expect(screen.queryByRole('heading', { name: 'Welcome to MailRules' })).toBeNull();
  await vi.waitFor(() => expect(location.hash).toBe('#/'));
});

it('shows the warnings of a fresh install beside the decision model, with the keys they name, and holds Continue', async () => {
  await show('ai');
  expect(screen.getByRole('listitem', { current: 'step' }).textContent).toContain('Decision model');
  expect((screen.getByLabelText('Decision model') as HTMLSelectElement).value).toBe('jev');
  expect(statuses()).toEqual([noOpenRouter.message, noClaude.message]);
  // The decider's key first, then the one the composer's warning names; no other provider.
  expect(keyFields()).toEqual(['OpenRouter API key', 'Anthropic API key']);
  expect(screen.getAllByText('Needed')).toHaveLength(2);
  expect(screen.queryByText('Other providers')).toBeNull();
  expect(continueButton().disabled).toBe(true);
});

it('saves the key the decider needs and lets the user continue to the mailbox', async () => {
  await show('ai');
  routes['PATCH /api/settings'] = [200, fresh({ keys: { ...fresh().keys, openrouter_api_key: 'stored' }, warnings: [noClaude] })];
  await fireEvent.input(screen.getByLabelText(/^OpenRouter API key/), { target: { value: ' sk-or-v1-abc ' } });
  await fireEvent.submit(screen.getByLabelText(/^OpenRouter API key/).closest('form')!);
  await waitFor(() => expect(statuses()).toEqual([noClaude.message]));
  expect(patches()).toEqual([{ keys: { openrouter_api_key: 'sk-or-v1-abc' } }]);
  expect((screen.getByLabelText(/^OpenRouter API key/) as HTMLInputElement).value).toBe('');

  await fireEvent.click(continueButton());
  expect(firstRun.step).toBe('mailbox');
  expect(await screen.findByRole('heading', { name: 'Where is your email?' })).toBeTruthy();
});

it.each<[name: string, pick: Saved['decider'], model: string, saved: Saved, fields: string[]]>([
  ['Clef asks for the Cloudflare account ID and token', 'clef', '',
    fresh({ decider: 'clef', warnings: [noCloudflareId, noCloudflareToken, noClaude] }), ['Cloudflare account ID', 'Cloudflare API token', 'Anthropic API key']],
  ['Claude asks for the Anthropic key alone', 'anthropic', '',
    fresh({ decider: 'anthropic', warnings: [warn('decider_not_ready', 'keys.anthropic_api_key', 'The anthropic decision model needs a Claude (Anthropic) API key. Until it is set, rules that need a model are passed over.')] }), ['Anthropic API key']],
  ['Ollama asks for its URL, once a model is named', 'ollama', 'llama3.2',
    fresh({ decider: 'ollama', decider_model: 'llama3.2', warnings: [noOllama, noClaude] }), ['Anthropic API key', 'Ollama server URL']],
])('saves the decider picked: %s, and shows its warnings', async (_name, pick, model, saved, fields) => {
  await show('ai');
  routes['PATCH /api/settings'] = [200, saved];
  await fireEvent.change(screen.getByLabelText('Decision model'), { target: { value: pick } });
  if (model) {
    await fireEvent.input(screen.getByLabelText('Decision model name'), { target: { value: model } });
    await fireEvent.change(screen.getByLabelText('Decision model name'));
  }
  await waitFor(() => expect(statuses()).toEqual(saved.warnings.map((w) => w.message)));
  expect(patches()).toEqual([{ decider: pick, decider_model: model }]);
  const shown = keyFields();
  if (screen.queryByLabelText('Ollama server URL')) shown.push('Ollama server URL');
  expect(shown).toEqual(fields);
  expect(continueButton().disabled).toBe(true);
});

it('takes an OpenAI-compatible endpoint: its URL shows as soon as it is picked, and its key with it', async () => {
  await show('ai');
  await fireEvent.change(screen.getByLabelText('Decision model'), { target: { value: 'openai' } });
  expect(screen.getByLabelText('Endpoint URL')).toBeTruthy();
  // Its key first, then the ones the saved settings' warnings name.
  expect(keyFields()).toEqual(['OpenAI API key', 'OpenRouter API key', 'Anthropic API key']);
  expect(patches()).toEqual([]); // no default model, so nothing is saved until one is named
});

it.each<[Saved['server']['mode'], string]>([
  ['selfhost', 'Keys are encrypted with your master key and never logged. You can change all of this later in Settings.'],
  ['cloud', 'Keys are encrypted and never logged. You can change all of this later in Settings.'],
])('in %s mode, says how keys are kept without naming a master key the person does not have', async (mode, want) => {
  await show('ai', fresh({ warnings: [noOpenRouter, noClaude], server: { ...fresh().server, mode } }));
  expect(screen.getByText(want)).toBeTruthy();
});

it('skips the AI to the mailbox, and the mailbox to Overview', async () => {
  await show('ai');
  await fireEvent.click(screen.getByRole('button', { name: 'Skip for now' }));
  expect(firstRun.step).toBe('mailbox');
  expect(patches()).toEqual([]);

  await fireEvent.click(await screen.findByRole('button', { name: 'Skip for now' }));
  expect(firstRun.step).toBeNull();
  await vi.waitFor(() => expect(location.hash).toBe('#/'));
});

it('leaves for Overview from any step with Skip setup', async () => {
  await show('mailbox');
  await fireEvent.click(screen.getByRole('button', { name: 'Skip setup' }));
  expect(firstRun.step).toBeNull();
  await vi.waitFor(() => expect(location.hash).toBe('#/'));
});

it('shows the mail server refusing the sign-in on the mailbox step, and stays there', async () => {
  await show('mailbox');
  expect(screen.getByText(/Dry-run stays on/)).toBeTruthy();
  await fireEvent.click(await screen.findByRole('button', { name: /^iCloud Mail/ }));
  await fireEvent.click(screen.getByRole('button', { name: 'Continue' }));
  routes['POST /api/accounts/test'] = [422, { error: { code: 'auth_failed', message: 'The mail server refused the sign-in.', path: 'password' } }];
  await fireEvent.input(screen.getByLabelText('iCloud Mail email address'), { target: { value: 'me@icloud.com' } });
  await fireEvent.input(screen.getByLabelText('App-specific password'), { target: { value: 'wrong-wrong-wrong' } });
  await fireEvent.click(screen.getByRole('button', { name: 'Test and continue' }));
  expect((await screen.findByRole('alert')).textContent).toBe('The mail server refused the sign-in.');
  expect(firstRun.step).toBe('mailbox');
});

it("shows the Google Workspace tile what MailRules does first, then sends it to Google's sign-in, noting that the answer comes back to setup", async () => {
  routes['GET /api/presets'] = [200, { items: [gmail] }];
  const assign = vi.fn();
  vi.stubGlobal('location', { ...window.location, assign });
  await show('mailbox');
  // Gmail's own tile stays the app-password one.
  expect(await screen.findByRole('button', { name: /^Gmail App password/ })).toBeTruthy();
  expect(screen.queryByRole('button', { name: /^Gmail One-click/ })).toBeNull();
  await fireEvent.click(screen.getByRole('button', { name: /^Google Workspace One-click/ }));
  await fireEvent.click(screen.getByRole('button', { name: 'Continue' }));
  const notice = within(screen.getByRole('region', { name: 'Before you sign in to Google' }));
  for (const part of ['What MailRules reads', 'What it does', 'What leaves MailRules', 'How to remove access']) expect(notice.getByText(part)).toBeTruthy();
  expect(notice.getByRole('link', { name: 'Privacy policy' }).getAttribute('href')).toBe('https://mailrules.app/privacy');
  expect(assign).not.toHaveBeenCalled();

  // Back returns to the tiles; the note is shown again every time.
  await fireEvent.click(notice.getByRole('button', { name: 'Back' }));
  expect(screen.queryByRole('region', { name: 'Before you sign in to Google' })).toBeNull();
  await fireEvent.click(screen.getByRole('button', { name: 'Continue' }));
  await fireEvent.click(screen.getByRole('button', { name: 'Continue to Google' }));
  expect(assign).toHaveBeenCalledWith('/api/oauth/start?provider=gmail');
  expect(setupReturn('#/accounts?added=7')).toBe('#/setup?added=7');
});

it('goes on at Rules for the mailbox a one-click sign-in from setup connected, then to Done', async () => {
  accounts.list = [{ id: 7, label: 'jo@gmail.com', preset: 'gmail', host: 'imap.gmail.com', port: 993, tls_mode: 'implicit', username: 'jo@gmail.com', watch_folder: 'INBOX',
    status: 'live', last_error: '', last_event_at: null, last_mail_at: null, capabilities: [], can_move: true, folder_count: 2, created_at: 1791260000, shared: false, mine: true, cert_fingerprint: '', one_click: true, module: true, plan_ended: false }];
  vi.mocked(addTemplatesByName).mockResolvedValue(3);
  location.hash = '#/setup?added=7';
  await vi.waitFor(() => expect(router.querystring).toBe('added=7'));
  await show('mailbox');
  // The guide stays on First mailbox; its wizard is at Rules.
  expect(screen.getAllByRole('listitem', { current: 'step' }).map((l) => l.textContent?.replace(/\d/, '').trim())).toEqual(['First mailbox', 'Rules']);
  await waitFor(() => expect(screen.getByRole('button', { name: 'Preview with 3 rules' }).hasAttribute('disabled')).toBe(false));
  await fireEvent.click(screen.getByRole('button', { name: 'Preview with 3 rules' }));
  await fireEvent.click(screen.getByRole('button', { name: 'Finish' }));
  await waitFor(() => expect(firstRun.step).toBe('done'));
  expect(screen.getByRole('heading', { name: "You're set" })).toBeTruthy();
  expect(fetchMock.mock.calls.some((c) => c[0] === '/api/accounts')).toBe(false);
});

it('shows a one-click sign-in that failed from setup on the mailbox step', async () => {
  location.hash = '#/setup?mailbox_error=connect_failed';
  await vi.waitFor(() => expect(router.querystring).toBe('mailbox_error=connect_failed'));
  await show('mailbox');
  expect((await screen.findByRole('alert')).textContent).toContain("The mail server didn't accept the sign-in");
  expect(firstRun.step).toBe('mailbox');
});

it('tells an Owner whose one-click sign-in from setup found no place that a seat makes room', async () => {
  auth.user = { id: 1, email: 'ana@example.com', role: 'owner' };
  routes['GET /api/limits'] = [200, { mailboxes: { used: 10, limit: 10, refusal: 'Full.', seat_gives: 5 }, ai_emails: null, first_cleanup: null, more: 'seats', upgrade_url: null }];
  location.hash = '#/setup?mailbox_error=mailbox_limit';
  await vi.waitFor(() => expect(router.querystring).toBe('mailbox_error=mailbox_limit'));
  await show('mailbox');
  expect((await screen.findByRole('alert')).textContent).toContain('Add a seat on Plan and billing for more room, or remove a mailbox first.');
});

it('opens the Gmail app-password guide on the mailbox step when a personal Google account tried the Google Workspace sign-in from setup', async () => {
  routes['GET /api/presets'] = [200, { items: [gmail] }];
  location.hash = '#/setup?mailbox_error=workspace_only';
  await vi.waitFor(() => expect(router.querystring).toBe('mailbox_error=workspace_only'));
  await show('mailbox');
  expect((await screen.findByRole('alert')).textContent).toContain('Personal Gmail connects with an app password.');
  expect(screen.getByText('Create a Google app password')).toBeTruthy();
  expect(await screen.findByLabelText('Gmail email address')).toBeTruthy();
  expect(firstRun.step).toBe('mailbox');
});

it.each([
  ['Finish', 'Finish'],
  ['skipping its rules', 'Skip for now'],
])("goes on at Rules after a module's sign-in form connected the mailbox, then to Done by %s", async (_name, last) => {
  routes['GET /api/presets'] = [200, { items: [{ name: 'proton', label: 'Proton Mail', host: '127.0.0.1', port: 1143, tls_mode: 'starttls', help_url: '', local_part_login: false,
    secret_label: 'Bridge password', password: false, one_click_url: null, form_url: '/api/proton/sign-in' }] }];
  routes['POST /api/proton/sign-in'] = [200, { account_id: 8 }];
  routes['GET /api/accounts'] = [200, { items: [] }];
  await show('mailbox');
  await fireEvent.click(await screen.findByRole('button', { name: /^Proton Mail Address and password/ }));
  await fireEvent.click(screen.getByRole('button', { name: 'Continue' }));
  await fireEvent.input(screen.getByLabelText('Proton Mail address'), { target: { value: 'me@proton.me' } });
  await fireEvent.input(screen.getByLabelText('Proton Mail password'), { target: { value: 'pw' } });
  await fireEvent.click(screen.getByRole('button', { name: 'Sign in' }));
  expect(await screen.findByRole('heading', { name: 'Start with a few rules' })).toBeTruthy();
  expect(firstRun.step).toBe('mailbox');
  if (last === 'Finish') {
    await waitFor(() => expect(screen.getByRole('button', { name: /^Preview with/ }).hasAttribute('disabled')).toBe(false));
    await fireEvent.click(screen.getByRole('button', { name: /^Preview with/ }));
  }
  await fireEvent.click(screen.getByRole('button', { name: last }));
  await waitFor(() => expect(firstRun.step).toBe('done'));
});

it('ends on a closing word that opens Activity, with dry-run left on', async () => {
  await show('done');
  expect(screen.getByText(/watching your mailbox in dry-run/)).toBeTruthy();
  expect(screen.queryByRole('button', { name: 'Skip setup' })).toBeNull();
  await fireEvent.click(screen.getByRole('button', { name: 'Open Activity' }));
  expect(firstRun.step).toBeNull();
  await vi.waitFor(() => expect(location.hash).toBe('#/activity'));
  expect(patches()).toEqual([]);
});
