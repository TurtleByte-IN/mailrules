<script lang="ts">
  import { onDestroy, tick } from 'svelte';
  import { ApiError } from '../../lib/api/client';
  import { folders as loadFolders } from '../../lib/api/accounts';
  import * as schedulesApi from '../../lib/api/schedules';
  import { TRASH_FOLDER } from '../../lib/api/settings';
  import Waiting from '../../lib/components/Waiting.svelte';
  import { accounts, statuses } from '../../lib/state/accounts.svelte';
  import { readOnly } from '../../lib/state/plan.svelte';
  import { rules } from '../../lib/state/rules.svelte';
  import { settings } from '../../lib/state/settings.svelte';
  import { ruleAges } from '../rules/text';
  import EmailTable from './EmailTable.svelte';
  import { destination, emails, moves, time, when, zone } from './schedule';

  type Mode = 'new' | 'edit' | 'resume' | 'inspect' | 'allow';
  /**
   * Sets up a schedule, or with `schedule` changes, resumes or looks at one. It is switched on only
   * from a check, so the person has seen which emails move. `ruleId` is ticked to begin with.
   */
  let { schedule, mode: asked = 'new', ruleId, onclose }: { schedule?: schedulesApi.Schedule; mode?: Mode; ruleId?: number; onclose: (message?: string) => void } = $props();

  const first = (): schedulesApi.ScheduleConfig => {
    if (schedule) {
      const { rule_ids, account_ids, folders, every, at, time_zone, limit } = schedule;
      // What was removed since cannot be picked any more.
      const here = <T,>(ids: T[], list: { id: T }[], loaded: boolean) => (loaded ? ids.filter((id) => list.some((x) => x.id === id)) : ids);
      const on = rules.list.filter((r) => r.enabled);
      return { rule_ids: here(rule_ids, on, rules.loaded), account_ids: here(account_ids, accounts.list, accounts.loaded), folders, every, at: at || '15:00', time_zone, limit };
    }
    return { rule_ids: ruleId ? [ruleId] : [], account_ids: accounts.list.map((a) => a.id), folders: ['INBOX'], every: 'hour', at: '15:00', time_zone: zone(), limit: 50 };
  };
  let cfg = $state(first());
  // Opened from a link, the setup is there before the mailboxes are: a new schedule starts with all of them.
  // svelte-ignore state_referenced_locally
  let waiting = !schedule && !accounts.loaded;
  $effect(() => {
    if (!waiting || !accounts.loaded) return;
    waiting = false;
    cfg.account_ids = accounts.list.map((a) => a.id);
  });
  // svelte-ignore state_referenced_locally
  let mode = $state<Mode>(asked);
  let chk = $state<schedulesApi.ScheduleCheck | null>(null);
  let excluded = $state(new Set<number>());
  let error = $state('');
  let starting = $state(false);
  let saving = $state(false);
  let review = $state<HTMLElement>();
  let gone = false;

  const on = $derived(rules.list.filter((r) => r.enabled));
  const toFolder = $derived(settings.value.trash_to_folder);
  const mailbox = (id: number) => accounts.list.find((a) => a.id === id)?.label ?? 'a removed mailbox';
  const folderName = (f: string) => (f === 'INBOX' ? 'Inbox' : f);

  // The folders of every chosen mailbox, by name. MailRules Trash is where mail is sent to, not taken from.
  let known = $state<Record<number, string[]>>({});
  const asking = new Set<number>();
  $effect(() => {
    for (const id of cfg.account_ids) {
      if (asking.has(id)) continue;
      asking.add(id);
      loadFolders(id)
        .then((fs) => (known[id] = fs.map((f) => f.name)))
        .catch(() => asking.delete(id)); // Inbox can still be picked; ticking a mailbox asks again
    }
  });
  const folders = $derived([...new Set(['INBOX', ...cfg.folders, ...cfg.account_ids.flatMap((id) => known[id] ?? []).filter((f) => f !== TRASH_FOLDER)])]);

  const rows = $derived((chk?.rows ?? []).map((r) => ({ key: r.index, from: r.from, subject: r.subject, where: mailbox(r.account_id) + ' · ' + folderName(r.folder), received: r.received_at, rule: r.rule_name, ruleId: r.rule_id, to: destination(r.actions, toFolder) || 'Stays, marked', dest: destination(r.actions, toFolder), trash: r.actions.some((a) => a.type === 'trash') })));
  const list = $derived(rows.filter((r) => !excluded.has(r.key)));
  const over = $derived(!!chk && list.length > chk.limit && !chk.dry_run);
  const allow = $derived(mode === 'allow');
  const ready = $derived(chk?.status === 'ready');
  const busy = $derived(starting || chk?.status === 'running');
  const offline = $derived(chk?.offline.map(mailbox).join(', '));

  const heading = $derived({ new: 'Your first run', edit: 'Your next run', resume: 'Before you resume', inspect: 'Check now', allow: 'Review this run' }[mode]);
  const verb = $derived(allow ? 'Allow once' : mode === 'resume' ? 'Resume' : mode === 'inspect' && schedule?.status === 'on' ? 'Keep on' : 'Turn on');
  const does = $derived(chk?.dry_run ? 'record only, move nothing' : moves(list.map((r) => r.dest)));

  function pick<T>(key: 'rule_ids' | 'account_ids' | 'folders', value: T, ticked: boolean) {
    const now = cfg[key] as T[];
    (cfg[key] as T[]) = ticked ? [...now, value] : now.filter((x) => x !== value);
    changed();
  }

  /** What was checked is no longer what would be switched on. */
  function changed() {
    if (allow) mode = 'edit';
    error = '';
    if (chk) schedulesApi.discardCheck().catch(() => undefined);
    chk = null;
  }

  async function check() {
    error = '';
    if (!cfg.rule_ids.length || !cfg.account_ids.length || !cfg.folders.length) {
      error = 'Pick at least one rule, mailbox and folder.';
      return;
    }
    starting = true;
    excluded = new Set();
    chk = null;
    try {
      const started = await schedulesApi.startCheck({ ...cfg, at: cfg.every === 'day' ? cfg.at : '' }, schedule?.id);
      if (gone) return;
      chk = started;
      follow(started.id);
    } catch (e) {
      error = (e as Error).message;
    } finally {
      starting = false;
    }
  }

  const POLL_MS = 500;
  let timer: ReturnType<typeof setTimeout> | undefined;
  function follow(id: string) {
    clearTimeout(timer);
    timer = setTimeout(async () => {
      let now: schedulesApi.ScheduleCheck | null;
      try {
        now = await schedulesApi.getCheck();
      } catch {
        return follow(id); // a failed poll is not a failed check
      }
      if (gone || chk?.id !== id) return;
      if (now?.id !== id) {
        chk = null;
        error = 'This check is gone: MailRules restarted, or another was started. Check the emails again.';
        return;
      }
      chk = now;
      if (now.status === 'running') return follow(id);
      await tick();
      review?.focus({ preventScroll: true });
      review?.scrollIntoView?.({ block: 'start' });
    }, POLL_MS);
  }

  async function activate() {
    if (!chk || (over && !allow)) return;
    saving = true;
    try {
      const saved = await schedulesApi.switchOn(chk.id, [...excluded], allow);
      chk = null; // used: there is nothing to discard
      onclose(allow ? 'One run allowed. The usual limit still applies.' : 'Schedule on. Next run · ' + when(saved.next_at ?? 0) + '.');
    } catch (e) {
      error = (e as Error).message;
      if (e instanceof ApiError && e.code === 'preview_stale') chk = null;
    } finally {
      saving = false;
    }
  }

  function toggle(key: number) {
    const next = new Set(excluded);
    if (!next.delete(key)) next.add(key);
    excluded = next;
  }

  // Resume, Check now and a look at a run over the limit begin with the check.
  // svelte-ignore state_referenced_locally
  if (asked !== 'new' && asked !== 'edit') check();

  onDestroy(() => {
    gone = true;
    clearTimeout(timer);
    if (chk) schedulesApi.discardCheck().catch(() => undefined);
  });
</script>

{#snippet choice(label: string, ticked: boolean, onchange: (on: boolean) => void, note = '', warn = false)}
  <label class="flex min-h-8 cursor-pointer items-center gap-2 max-md:min-h-11">
    <input type="checkbox" class="shrink-0" checked={ticked} onchange={(e) => onchange(e.currentTarget.checked)} />
    <span class="min-w-0 break-words">{label}{#if note}<small class="block text-[13px] {warn ? 'text-review' : 'text-secondary'}">{note}</small>{/if}</span>
  </label>
{/snippet}

<form
  class="card flex flex-col gap-4 p-5 max-md:p-3.5"
  aria-label="Schedule"
  onsubmit={(e) => {
    e.preventDefault();
    check();
  }}
>
  <h2>{schedule ? 'Edit schedule' : 'Set up a scheduled Cleanup'}</h2>
  <fieldset class="min-w-0 border-0 p-0" disabled={busy}>
    <legend class="mb-1.5 p-0 text-[13px] font-semibold">Rules</legend>
    <div class="flex flex-wrap gap-x-5 gap-y-2">
      {#each on as r (r.id)}
        {@const ages = ruleAges(r).join(', ')}
        {@render choice(r.name, cfg.rule_ids.includes(r.id), (v) => pick('rule_ids', r.id, v), ages ? ages[0].toUpperCase() + ages.slice(1) : 'No age condition. This can move mail that just arrived.', !ages)}
      {:else}
        <p class="text-[13px] text-secondary">{rules.loaded ? 'There is no rule that is on.' : 'Loading your rules…'} <a href="#/compose" class="font-semibold underline">Add rules</a></p>
      {/each}
    </div>
  </fieldset>
  <p class="text-[13px] text-secondary">Only these rules can move mail. Other mail stays where it is. “Always keep in Inbox” comes first.</p>
  <fieldset class="min-w-0 border-0 p-0" disabled={busy}>
    <legend class="mb-1.5 p-0 text-[13px] font-semibold">Mailboxes</legend>
    <div class="flex flex-wrap gap-x-5 gap-y-2">
      {#each accounts.list as a (a.id)}
        {@render choice(a.label, cfg.account_ids.includes(a.id), (v) => pick('account_ids', a.id, v), a.status === 'live' ? '' : statuses[a.status]?.label)}
      {:else}
        <p class="text-[13px] text-secondary"><a href="#/accounts" class="font-semibold underline">Connect a mailbox</a> first.</p>
      {/each}
    </div>
  </fieldset>
  <fieldset class="min-w-0 border-0 p-0" disabled={busy}>
    <legend class="mb-1.5 p-0 text-[13px] font-semibold">Folders</legend>
    <div class="flex max-h-56 flex-wrap gap-x-5 gap-y-2 overflow-y-auto">
      {#each folders as f (f)}
        {@render choice(folderName(f), cfg.folders.includes(f), (v) => pick('folders', f, v))}
      {/each}
    </div>
  </fieldset>
  <div class="flex flex-wrap items-end gap-2 border-t border-line-divider pt-3">
    <label class="flex flex-col gap-1.5">
      <span class="text-[13px] font-semibold">How often</span>
      <select class="field h-11" disabled={busy} bind:value={cfg.every} onchange={changed}>
        <option value="hour">Every hour</option>
        <option value="day">Every day</option>
      </select>
    </label>
    {#if cfg.every === 'day'}
      <label class="flex flex-col gap-1.5">
        <span class="text-[13px] font-semibold">At</span>
        <input class="field h-11" type="time" required disabled={busy} bind:value={cfg.at} oninput={changed} />
      </label>
    {/if}
  </div>
  <p class="text-[13px] text-secondary">MailRules never checks the same email with AI twice. Running every hour costs no more.</p>
  <label class="flex flex-wrap items-center gap-2 font-medium">
    Stop and ask me if a run would move more than
    <input class="field w-[84px] font-mono" type="number" min="1" max="10000" step="1" required disabled={busy} bind:value={cfg.limit} oninput={changed} />
    emails
  </label>
  <p class="text-[13px] text-secondary">If it goes over, nothing moves. The schedule pauses until you decide.</p>
  {#if error}
    <p role="alert" class="text-trash">{error}</p>
  {/if}
  <div class="flex flex-wrap items-center gap-2">
    <button type="submit" class="btn font-semibold" disabled={busy || readOnly()}>{busy ? 'Checking…' : chk ? 'Check again' : 'Check emails'}</button>
    <button type="button" class="font-medium underline underline-offset-[3px] max-md:min-h-11 max-md:px-2" onclick={() => onclose()}>Cancel</button>
    <span class="text-[13px] text-secondary">Checking moves nothing.</span>
  </div>
  {#if busy}
    <Waiting text={chk?.total ? `Checking your emails: ${chk.done.toLocaleString()} of ${chk.total.toLocaleString()}` : 'Reading your mailboxes'} />
  {:else if chk?.status === 'failed'}
    <p role="alert" class="text-trash">{chk.error}</p>
  {/if}
</form>

{#if ready && chk}
  <section class="card flex flex-col gap-4 p-5 max-md:p-3.5" aria-label={heading}>
    <h2 tabindex="-1" bind:this={review} class="scroll-mt-20 outline-none">{heading}</h2>
    <div role="status">
      <b class="font-semibold">{emails(list.length)} {mode === 'resume' ? 'waiting' : 'selected'}. Nothing has moved.</b>
      {#each chk.rule_ids as id (id)}
        {@const of = list.filter((r) => r.ruleId === id)}
        {@const what = moves(of.map((r) => r.dest))}
        <p class="break-words">{rules.list.find((r) => r.id === id)?.name ?? 'A rule'} · {of.length ? what : 'No emails move'}</p>
      {/each}
    </div>
    {#if chk.kept}
      <div class="rounded-md bg-selected p-3 text-[13px] break-words">
        <b class="font-semibold">{chk.kept.subject || '(no subject)'} · {chk.kept.from}</b>{chk.kept.count > 1 ? ' and ' + emails(chk.kept.count - 1) + ' more' : ''}<br />
        {chk.kept.count > 1 ? 'Stay' : 'Stays'} in {folderName(chk.kept.folder)}. You chose “Always keep in Inbox” for {chk.kept.count > 1 ? 'their senders' : 'this sender'}.
      </div>
    {/if}
    {#if offline}
      <div class="rounded-md border border-warn-line bg-warn-bg p-3 text-warn">{offline} could not be read, so its emails are not listed here. Each run tries it again.</div>
    {/if}
    {#if chk.left}
      <p class="text-[13px] text-secondary">This is the newest mail. {emails(chk.left)} further back {chk.left === 1 ? 'is' : 'are'} looked at in the runs that follow.</p>
    {/if}
    {#if rows.length}
      <p>Untick an email and this schedule will never move it.</p>
      <EmailTable {rows} {excluded} ontoggle={toggle} />
    {/if}
    <p class="text-[13px] text-secondary">MailRules never empties MailRules Trash. You can undo a whole run for 30 days.</p>
    {#if over && !allow}
      <div role="alert" class="rounded-md border border-warn-line bg-warn-bg p-3 text-warn">Over your limit of {chk.limit.toLocaleString()}. Nothing will move. Select fewer emails or change the limit.</div>
    {/if}
    <div class="flex flex-wrap items-center gap-2">
      {#if !over || allow}
        <button type="button" class="btn-primary max-md:h-auto max-md:py-2.5" disabled={saving || readOnly()} onclick={activate}>
          {saving ? 'One moment…' : `${verb}: ${does}${allow || !chk.next_at || !list.length ? '' : ' at ' + time(chk.next_at)}`}
        </button>
      {/if}
      {#if allow}
        <button type="button" class="font-medium underline underline-offset-[3px] max-md:min-h-11" onclick={() => onclose()}>Keep paused</button>
      {/if}
    </div>
  </section>
{/if}
