<script lang="ts">
  import * as schedulesApi from '../../lib/api/schedules';
  import ConfirmBox from '../../lib/components/ConfirmBox.svelte';
  import Waiting from '../../lib/components/Waiting.svelte';
  import { accounts } from '../../lib/state/accounts.svelte';
  import { acted, undoable, undoRun } from '../../lib/state/cleanup.svelte';
  import { readOnly } from '../../lib/state/plan.svelte';
  import { rules } from '../../lib/state/rules.svelte';
  import { load, schedules } from '../../lib/state/schedules.svelte';
  import { settings } from '../../lib/state/settings.svelte';
  import { flash } from '../../lib/state/toast.svelte';
  import { UNDO_IGNORES_DRY_RUN } from '../../lib/undo';
  import EmailTable from './EmailTable.svelte';
  import ScheduleSetup from './ScheduleSetup.svelte';
  import { emails, sentence, when } from './schedule';

  /** `ruleId` opens the setup with that rule ticked: the builder's "set up a scheduled Cleanup". `onopen` tells of the setup being open. */
  let { ruleId, onopen }: { ruleId?: number; onopen?: (open: boolean) => void } = $props();

  type Mode = 'new' | 'edit' | 'resume' | 'inspect' | 'allow';
  // svelte-ignore state_referenced_locally
  let open = $state<{ schedule?: schedulesApi.Schedule; mode: Mode; ruleId?: number } | null>(ruleId ? { mode: 'new', ruleId } : null);
  $effect(() => onopen?.(!!open));
  let message = $state('');
  let asking = $state('');
  let busy = $state(false);
  // Kept paused after a run over the limit: the warning goes until the page is opened again.
  let kept = $state<number[]>([]);
  let found = $state<Record<number, schedulesApi.BatchEmail[]>>({});

  load();

  const mailbox = (id: number | null) => accounts.list.find((a) => a.id === id)?.label ?? 'a removed mailbox';
  const folderName = (f: string) => (f === 'INBOX' ? 'Inbox' : f);
  const names = (c: schedulesApi.Schedule) => c.rule_ids.map((id) => rules.list.find((r) => r.id === id)?.name ?? 'Deleted rule').join(', ');

  function start(mode: Mode, schedule?: schedulesApi.Schedule) {
    message = asking = '';
    // A run over the limit is looked at before anything else.
    open = { schedule, mode: schedule?.status === 'paused' && schedule.reason === 'limit' && mode !== 'edit' ? 'allow' : mode };
    scrollTo?.(0, 0);
  }
  function close(said = '') {
    open = null;
    message = said;
    load();
    scrollTo?.(0, 0);
  }
  async function act(run: () => Promise<unknown>, said = '') {
    busy = true;
    message = asking = '';
    try {
      await run();
      message = said;
    } catch (e) {
      flash((e as Error).message);
    } finally {
      busy = false;
      await load();
    }
  }

  const why: Record<schedulesApi.Schedule['reason'], string> = {
    '': '',
    limit: '',
    rules: 'A rule changed. Check the emails again before resuming.',
    dry_run: 'Dry-run was switched off. Check the emails again before resuming.',
    mailboxes: 'Its mailboxes are gone. Edit the schedule and choose others.',
  };

  const real = (r: schedulesApi.ScheduleRun) => r.batches.reduce((n, b) => n + acted(b), 0);
  /** What a run came to. */
  function story(r: schedulesApi.ScheduleRun) {
    const out: string[] = [];
    const undone = r.batches.length > 0 && r.batches.every((b) => b.status === 'undone');
    if (r.status === 'running') out.push('Running now.');
    else if (r.status === 'stopped') out.push(`Stopped at ${emails(r.matched)}. Nothing moved.`);
    else if (r.dry_run) out.push(`Dry-run. Nothing moved. ${emails(r.matched)} matched.`);
    else if (undone) out.push(`Undone. ${emails(real(r))} put back.`);
    else if (real(r)) out.push(`Moved ${emails(real(r))}.`);
    else out.push('Nothing moved.');
    if (r.status === 'interrupted') out.push('MailRules stopped during this run. The next run did the rest.');
    if (r.status === 'failed') out.push('It was cut short. The next run tries the rest.');
    if (r.offline.length) out.push(`${r.offline.map(mailbox).join(', ')} ${r.offline.length === 1 ? 'was' : 'were'} offline. It will be tried again at the next run.`);
    if (r.undecided) out.push(`AI could not check every email. They will be tried again at the next run.`);
    return out.join(' ');
  }

  async function see(r: schedulesApi.ScheduleRun) {
    try {
      found[r.id] = (await Promise.all(r.batches.map((b) => schedulesApi.batchEmails(b.id)))).flat();
    } catch (e) {
      flash((e as Error).message);
    }
  }
  const tableRows = (r: schedulesApi.ScheduleRun) =>
    (found[r.id] ?? []).map((e) => ({
      key: e.message_id,
      from: e.from,
      subject: e.subject,
      where: mailbox(e.account_id) + ' · ' + folderName(e.folder),
      received: e.received_at,
      at: e.acted_at,
      rule: e.rule_name,
      to: e.status === 'undone' ? 'Put back' : e.status === 'failed' ? 'Could not move' : e.to || { archive: 'Archive', trash: 'Trash', junk: 'Junk' }[e.action] || 'Stays, marked',
      trash: e.action === 'trash' && e.status !== 'undone',
    }));
</script>

{#if message}
  <div role="status" class="rounded-md bg-selected p-3 text-[13px]">{message}</div>
{/if}

{#if open}
  {#key open}
    <ScheduleSetup schedule={open.schedule} mode={open.mode} ruleId={open.ruleId} onclose={close} />
  {/key}
{:else if schedules.error && !schedules.loaded}
  <div role="alert" class="card flex flex-wrap items-center justify-between gap-2 p-5 text-trash">
    <span>{schedules.error}</span>
    <button type="button" class="btn" onclick={load}>Retry</button>
  </div>
{:else if !schedules.loaded}
  <div class="card p-5"><Waiting text="Loading your schedules" /></div>
{:else}
  {#each schedules.list as c (c.id)}
    {@const paused = c.status === 'paused'}
    {@const stopped = paused && c.reason === 'limit' && !kept.includes(c.id)}
    <section class="card flex flex-col gap-4 p-5 max-md:p-3.5" aria-label="Schedule: {names(c)}">
      <div class="flex flex-wrap items-center justify-between gap-2">
        <h2 class="min-w-0 break-words">{names(c)}</h2>
        <span class="chip {paused ? 'chip-review' : 'chip-live'}">{paused ? 'Paused' : settings.value.dry_run ? 'Dry-run' : 'On'}</span>
      </div>
      <p class="break-words">{sentence(c, rules.list, settings.value.dry_run, settings.value.trash_to_folder)}</p>
      <p class="text-[13px] break-words text-secondary">{c.account_ids.map(mailbox).join(', ')} · {c.folders.map(folderName).join(', ')} · Stop above {emails(c.limit)}</p>
      {#if stopped}
        <div role="status" class="flex flex-col gap-2 rounded-md border border-warn-line bg-warn-bg p-3 text-warn">
          <b class="font-semibold">{emails(c.held)} would have moved. Nothing moved.</b>
          <p>Your limit is {c.limit.toLocaleString()}. Look at the emails before allowing this run once.</p>
          <div class="flex flex-wrap gap-2">
            <button type="button" class="btn-primary" disabled={readOnly()} onclick={() => start('allow', c)}>Look at the {emails(c.held)}</button>
            <button type="button" class="btn" onclick={() => (kept = [...kept, c.id])}>Keep paused</button>
          </div>
        </div>
      {:else if why[c.reason]}
        <div role="status" class="rounded-md border border-warn-line bg-warn-bg p-3 text-warn">{why[c.reason]}</div>
      {:else if paused}
        <p>Your settings are saved.</p>
      {:else}
        <b class="font-semibold">Next run · {when(c.next_at ?? 0)}</b>
      {/if}
      <div class="flex flex-wrap items-center gap-2">
        {#if !stopped && paused}
          <button type="button" class="btn" disabled={busy || readOnly()} onclick={() => start('resume', c)}>Resume</button>
        {:else if !stopped}
          <button type="button" class="btn" disabled={busy} onclick={() => act(() => schedulesApi.pause(c.id))}>Pause</button>
        {/if}
        <button type="button" class="btn" disabled={busy || readOnly()} onclick={() => start('edit', c)}>Edit</button>
        <button type="button" class="btn" disabled={busy || readOnly()} onclick={() => start('inspect', c)}>Check now</button>
        <button type="button" class="px-1 font-medium underline underline-offset-[3px] max-md:min-h-11 max-md:min-w-11" disabled={busy} aria-expanded={asking === 'delete' + c.id} onclick={() => (asking = 'delete' + c.id)}>Delete</button>
      </div>
      {#if asking === 'delete' + c.id}
        <ConfirmBox question="Delete this schedule? No mail will move. Past runs stay as they are." confirm="Delete schedule" onconfirm={() => act(() => schedulesApi.remove(c.id), 'Schedule deleted. No mail moved.')} oncancel={() => (asking = '')} />
      {/if}
      {#if c.runs.length}
        <div>
          <b class="font-semibold">Recent runs</b>
          {#each c.runs as r (r.id)}
            <div class="flex flex-col gap-2 border-t border-line-divider py-3">
              <div class="flex flex-wrap items-center justify-between gap-2">
                <div class="min-w-0 flex-[1_1_240px]">
                  <b class="font-semibold">{when(r.started_at)}</b>
                  <p class="break-words">{story(r)}</p>
                </div>
                {#if r.status !== 'running' && r.batches.some(undoable)}
                  <button type="button" class="btn" disabled={busy} aria-expanded={asking === 'undo' + r.id} aria-label="Undo batch, {when(r.started_at)}" onclick={() => (asking = 'undo' + r.id)}>Undo batch</button>
                {/if}
              </div>
              {#if r.batches.length}
                <details ontoggle={(e) => e.currentTarget.open && see(r)}>
                  <summary class="cursor-pointer font-semibold max-md:min-h-11 max-md:leading-[44px]">See emails</summary>
                  {#if found[r.id]}
                    <EmailTable rows={tableRows(r)} />
                  {:else}
                    <Waiting text="Loading the emails" />
                  {/if}
                </details>
              {/if}
              {#if asking === 'undo' + r.id}
                <ConfirmBox
                  question="Put {emails(real(r))} back where {real(r) === 1 ? 'it was' : 'they were'}? This schedule will leave {real(r) === 1 ? 'it' : 'them'} there."
                  note={UNDO_IGNORES_DRY_RUN}
                  confirm="Undo batch"
                  onconfirm={() =>
                    act(async () => {
                      await undoRun(r.batches);
                      if (found[r.id]) await see(r);
                    })}
                  oncancel={() => (asking = '')}
                />
              {/if}
            </div>
          {/each}
        </div>
      {:else}
        <p class="text-[13px] text-secondary">No runs yet.</p>
      {/if}
    </section>
  {:else}
    <section class="card flex flex-col gap-4 p-5 max-md:p-3.5">
      <h2>No schedules yet</h2>
      <p>Choose rules to run every hour or every day. You’ll see which emails would move before you turn it on.</p>
      <div><button type="button" class="btn-primary" disabled={readOnly()} onclick={() => start('new')}>Set up a schedule</button></div>
    </section>
  {/each}
  {#if schedules.list.length}
    <div><button type="button" class="btn" disabled={readOnly()} onclick={() => start('new')}>Add schedule</button></div>
  {/if}
{/if}
