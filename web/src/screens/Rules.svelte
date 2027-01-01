<script lang="ts">
  import { tick } from 'svelte';
  import { router } from 'svelte-spa-router';
  import { ApiError } from '../lib/api/client';
  import { TRASH_FOLDER } from '../lib/api/settings';
  import * as rulesApi from '../lib/api/rules';
  import ConfirmBox from '../lib/components/ConfirmBox.svelte';
  import TestRunner from '../lib/components/TestRunner.svelte';
  import Waiting from '../lib/components/Waiting.svelte';
  import { day } from '../lib/format';
  import { accounts } from '../lib/state/accounts.svelte';
  import { canManage, managedNote } from '../lib/state/auth.svelte';
  import { Draft } from '../lib/state/draft.svelte';
  import { edit, importFile, load, move, remove, rules, undoToday } from '../lib/state/rules.svelte';
  import { settings } from '../lib/state/settings.svelte';
  import { flash } from '../lib/state/toast.svelte';
  import { UNDO_IGNORES_DRY_RUN } from '../lib/undo';
  import ModelPicker from './rules/ModelPicker.svelte';
  import MoreOptions from './rules/MoreOptions.svelte';
  import Rewrite from './rules/Rewrite.svelte';
  import Threshold from './rules/Threshold.svelte';
  import { MAILBOX_REMOVED, actionsText, condText, extrasText, kind, summary, treeWords } from './rules/text';

  // A Member sees the team's rules but cannot change, add, reorder, import or test them.
  const manage = $derived(canManage());

  // Add rules sends people back here with the rule they just saved selected.
  let selectedId = $state(Number(new URLSearchParams(router.querystring).get('id')));
  const sel = $derived(rules.list.find((r) => r.id === selectedId) ?? rules.list[0]);

  const name = new Draft(() => sel.name, () => sel.id);
  const intent = new Draft(() => sel.intent, () => sel.id);

  let dragId = $state(0);
  // The last test: `ok` is false for one the daemon would not run, and `text` is empty when
  // there is no mailbox to test on.
  let result = $state<{ text: string; ok: boolean } | null>(null);
  // The fields of a rule whose last change the daemon refused, and why: shown beside each until that field is saved.
  let refused = $state<{ rule: number; path: string; message: string }[]>([]);
  const problems = $derived(refused.filter((r) => r.rule === sel?.id).map((r) => ({ part: r.path, message: r.message })));
  const clear = (rule: number, paths: string[]) => (refused = refused.filter((r) => r.rule !== rule || !paths.includes(r.path)));
  // The newest save of each field of the rule that is open: only that one's refusal is shown beside the field,
  // as what an older one sent is no longer in it.
  const newest = new Map<string, symbol>();
  /** The saved value is in the field again: no message stands beside it, and none comes from a save on its way. */
  function putBack(path: string) {
    newest.delete(path);
    clear(sel.id, [path]);
  }
  const editorFields = ['name', 'intent', 'account_id', 'stack', 'notify', 'draft', 'model', 'min_confidence'];
  let picker: HTMLInputElement;
  let imported = $state<{ ok: boolean; text: string } | null>(null);
  // What the daemon is being waited on for, one thing at a time per control.
  let importing = $state(false);
  let exporting = $state(false);
  let undoing = $state(false);
  // The rule whose "Undo what it did today" is waiting to be confirmed: it moves real mail, dry-run or not.
  let askingUndo = $state(0);

  const fail = (e: unknown) => flash((e as Error).message);
  // Where a trash rule's mail goes, the same words Cleanup uses for it.
  const trashTo = $derived(settings.value.trash_to_folder ? TRASH_FOLDER : undefined);
  const only = (r: rulesApi.Rule) => accounts.list.find((a) => String(a.id) === String(r.account_id))?.label;

  // The rule whose Rewrite with AI box is open, and how many times Improve rule opened it:
  // each click opens a fresh panel that asks at once.
  let rewriting = $state(0);
  let improving = $state(0);
  let editor = $state<HTMLElement>();

  async function select(id: number) {
    // The open rule clicked again keeps what is typed in it, and the messages that belong to it.
    if (id !== sel?.id) {
      refused = [];
      newest.clear();
      name.drop();
      intent.drop();
    }
    selectedId = id;
    rewriting = 0;
    improving = 0;
    result = null;
    // On a phone the editor sits under the list; bring it into view instead of changing off-screen.
    await tick();
    if (editor && editor.getBoundingClientRect().top > window.innerHeight) editor.scrollIntoView({ behavior: 'smooth', block: 'start' });
  }

  async function toggle(r: rulesApi.Rule, box: HTMLInputElement) {
    try {
      await edit(r.id, { enabled: !r.enabled });
      flash(r.name + (r.enabled ? ' paused' : ' turned on'));
    } catch (e) {
      box.checked = r.enabled;
      fail(e);
    }
  }

  /**
   * Resolves false when the change was refused. `part` is the control that changed, when the field has
   * several: a rule's `draft` is also the reply instruction, whose refused text stays while the boxes are saved.
   */
  async function save(patch: rulesApi.RulePatch, part?: string) {
    const { id } = sel;
    // Without drafting there is no instruction either.
    const parts = part ? [part] : patch.draft === null ? ['draft', 'instruction'] : Object.keys(patch);
    const nth = Symbol();
    for (const p of parts) newest.set(p, nth);
    clear(id, parts);
    try {
      await edit(id, patch);
      return true;
    } catch (e) {
      const path = e instanceof ApiError && e.status === 400 && e.path;
      if (path && editorFields.includes(path) && sel?.id === id && newest.get(parts[0]) === nth) {
        const at = part && path in patch ? part : path;
        clear(id, [at]);
        refused.push({ rule: id, path: at, message: (e as Error).message });
      } else fail(e);
      return false;
    }
  }

  function rename(e: Event & { currentTarget: HTMLInputElement }) {
    const text = (name.value = e.currentTarget.value).trim();
    if (text) name.save(() => save({ name: text }), 'keep');
    else {
      name.drop();
      putBack('name');
    }
  }

  function saveIntent(e: Event & { currentTarget: HTMLTextAreaElement }) {
    const text = (intent.value = e.currentTarget.value);
    intent.save(() => save({ intent: text }), 'keep');
  }

  async function test(limit: number, onProgress: (p: rulesApi.TestProgress) => void) {
    const account = sel.account_id ?? accounts.list[0]?.id;
    if (account === undefined) return void (result = { text: '', ok: false });
    result = null;
    try {
      const t = await rulesApi.test({ account_id: Number(account), rule_ids: [sel.id], limit }, onProgress);
      result = {
        ok: true,
        text:
          `Matched ${t.matched} of your last ${t.tested} emails. ` +
          (t.model_calls
            ? `${t.model_calls} went to the decision model; ${t.results.filter((r) => r.review).length} below your threshold would go to review.`
            : 'Decided by conditions alone: no model calls.'),
      };
    } catch (e) {
      if (rulesApi.limitRefused(e)) throw e; // shown beside the number
      if (rulesApi.testRefused(e)) result = { text: e.message, ok: false };
      else fail(e);
    }
  }

  async function undo() {
    const { id, name } = sel;
    askingUndo = 0;
    undoing = true;
    try {
      const u = await undoToday(id);
      flash(
        (u.undone ? `Undid ${u.undone} ${u.undone === 1 ? 'action' : 'actions'}` : 'Nothing to undo') +
          ` from ${name} today` +
          (u.failed ? `; ${u.failed} could not be undone` : ''),
      );
    } catch (e) {
      fail(e);
    } finally {
      undoing = false;
    }
  }

  async function del() {
    const { id, name } = sel;
    try {
      await remove(id);
      result = null;
      flash(name + ' deleted');
    } catch (e) {
      fail(e);
    }
  }

  async function exportRules() {
    exporting = true;
    try {
      const a = document.createElement('a');
      a.href = URL.createObjectURL(await rulesApi.exportYaml());
      a.download = 'mailrules-rules.yaml';
      a.click();
      URL.revokeObjectURL(a.href);
    } catch (e) {
      fail(e);
    } finally {
      exporting = false;
    }
  }

  async function importRules(e: Event & { currentTarget: HTMLInputElement }) {
    const file = e.currentTarget.files?.[0];
    // Cleared so picking the same file again after fixing it fires this again.
    e.currentTarget.value = '';
    if (!file) return;
    importing = true;
    imported = null;
    try {
      const r = await importFile(file);
      imported = { ok: true, text: `Imported ${file.name}: ${r.created} added, ${r.updated} updated.` };
    } catch (err) {
      imported = { ok: false, text: (err as Error).message };
    } finally {
      importing = false;
    }
  }
</script>

{#snippet problem(field: string)}
  {#each problems.filter((p) => p.part === field) as p (p.part)}
    <p role="alert" class="text-[12.5px] text-trash">{p.message}</p>
  {/each}
{/snippet}

<div class="flex flex-col gap-[18px]">
  <header class="flex flex-wrap items-end justify-between gap-4">
    <div>
      <h1>Rules</h1>
      <p class="mt-1 text-secondary">
        Checked top to bottom. A rule with only conditions ends the check when it matches; the model picks among the plain-English rules above it.
        <a href="https://github.com/TurtleByte-IN/mailrules/blob/main/docs/guide/rules.md#how-an-email-is-decided" target="_blank" rel="noopener noreferrer">How rules are checked</a>
      </p>
    </div>
    {#if manage}
      <a href="#/compose" class="btn-primary">
        <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" aria-hidden="true"><path d="M12 5v14M5 12h14" /></svg>
        Add rules
      </a>
    {/if}
  </header>
  <div class="-mt-1.5 flex flex-wrap items-center gap-2">
    {#if manage}
      <a href="#/compose?mode=build" class="btn font-semibold">New condition rule</a>
      <button type="button" class="btn font-semibold" disabled={importing} onclick={() => picker.click()}>{importing ? 'Importing…' : 'Import rules'}</button>
    {/if}
    <button type="button" class="btn font-semibold" disabled={exporting} onclick={exportRules}>{exporting ? 'Exporting…' : 'Export rules'}</button>
    <input bind:this={picker} type="file" accept=".yaml,.yml" hidden onchange={importRules} />
    {#if !manage}<span class="text-[13px] text-secondary">{managedNote}</span>{/if}
  </div>
  {#if importing}
    <Waiting text="Checking and saving your rules file" />
  {:else if imported?.ok}
    <div role="status" class="rounded bg-selected p-3 text-[13px]">{imported.text}</div>
  {:else if imported}
    <div role="alert" class="rounded border border-warn-line bg-warn-bg px-3 py-2.5 text-[13px] whitespace-pre-line text-warn">Nothing was imported. {imported.text}</div>
  {/if}
  {#if rules.error}
    <div role="alert" class="flex flex-wrap items-center justify-between gap-3 rounded border border-warn-line bg-warn-bg px-3 py-2.5 text-[13px] text-warn">
      <span>Your rules could not be loaded. {rules.error}</span>
      <button type="button" class="btn font-semibold" onclick={load}>Retry</button>
    </div>
  {/if}
  {#if rules.loaded && !rules.list.length}
    <section class="card flex flex-col items-start gap-3 p-[18px]">
      <p>No rules yet.</p>
      {#if manage}
        <div class="flex flex-wrap gap-2">
          <a href="#/compose" class="btn-primary">Add rules</a>
          <button type="button" class="btn font-semibold" onclick={() => picker.click()}>Import rules</button>
        </div>
      {/if}
    </section>
  {:else if rules.list.length}
  <div class="flex flex-wrap items-start gap-[18px]">
    <section aria-label="Rule list" class="card min-w-0 flex-[3_1_560px] overflow-hidden">
      <ul class="m-0 list-none p-0">
        {#each rules.list as r, i (r.id)}
          {@const k = kind(r)}
          <li
            draggable={manage}
            ondragstart={() => (dragId = r.id)}
            ondragover={(e) => e.preventDefault()}
            ondrop={() => manage && move(dragId, i)}
            ondragend={() => (dragId = 0)}
            class="flex flex-wrap items-center gap-x-3.5 gap-y-2.5 border-t border-l-[3px] border-line-divider px-4 py-3.5 {r.id === sel.id ? 'border-l-signal bg-selected-row' : 'border-l-transparent'} {r.enabled ? '' : 'opacity-55'}"
          >
            {#if manage}
              <div class="flex flex-col gap-0.5 max-md:flex-row max-md:gap-2">
                <button type="button" class="grid h-[22px] w-7 place-items-center rounded-sm border border-line-card bg-surface p-0 text-secondary max-md:size-11" disabled={i === 0} aria-label="Move {r.name} up" onclick={() => move(r.id, i - 1)}>
                  <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.5" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="m6 15 6-6 6 6" /></svg>
                </button>
                <button type="button" class="grid h-[22px] w-7 place-items-center rounded-sm border border-line-card bg-surface p-0 text-secondary max-md:size-11" disabled={i === rules.list.length - 1} aria-label="Move {r.name} down" onclick={() => move(r.id, i + 1)}>
                  <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.5" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="m6 9 6 6 6-6" /></svg>
                </button>
              </div>
            {/if}
            <span class="w-[18px] font-mono text-[12.5px] text-muted">{i + 1}</span>
            <button type="button" class="flex min-w-0 flex-[1_1_260px] flex-col gap-0.5 border-0 bg-transparent p-0 text-left" aria-pressed={r.id === sel.id} onclick={() => select(r.id)}>
              <span class="flex flex-wrap items-center gap-2"><span class="font-semibold">{r.name}</span><span class={k.chip}>{k.label}</span></span>
              <span class="text-[12.5px] text-secondary">{summary(r)}</span>
              <span class="text-[12.5px] text-muted">Then: {actionsText(r.actions, trashTo)}{extrasText(r, only(r))} · {r.hits_week} this week{r.last_match_at ? ' · last match ' + day(r.last_match_at) : ''}</span>
              {#if r.mailbox_removed}
                <span id="removed-{r.id}" class="text-[12.5px] font-semibold text-warn">Its mailbox was removed</span>
              {/if}
            </button>
            <label class="flex items-center gap-2 text-[12.5px] text-secondary max-md:min-h-11" title={r.mailbox_removed ? MAILBOX_REMOVED : undefined}>
              <input type="checkbox" checked={r.enabled} disabled={r.mailbox_removed || !manage} aria-describedby={r.mailbox_removed ? `removed-${r.id} removed-why` : undefined} onchange={(e) => toggle(r, e.currentTarget)} />On
            </label>
          </li>
        {/each}
      </ul>
      <span id="removed-why" hidden>{MAILBOX_REMOVED}</span>
    </section>

    {#if sel}
      <aside bind:this={editor} aria-label="Edit rule" class="card flex min-w-0 flex-[2_1_360px] flex-col gap-3.5 p-[18px] max-md:scroll-mt-20">
        <div class="text-xs font-medium tracking-[0.06em] text-muted uppercase">{manage ? 'Edit rule' : 'Rule'}</div>
        {#if sel.mailbox_removed}
          <div role="note" class="rounded border border-warn-line bg-warn-bg px-3 py-2.5 text-[13px] text-warn">{MAILBOX_REMOVED}</div>
        {/if}
        <!-- A member sees every field, none of them changeable: the daemon refuses their edits. -->
        <!-- Typing in a rule selects it, so it stays open when the order is changed elsewhere. -->
        <fieldset disabled={!manage} class="contents" oninput={() => (selectedId = sel.id)}>
        <div class="flex flex-col gap-1.5">
          <label for="rule-name" class="text-[13px] font-semibold">Name</label>
          <input id="rule-name" class="field" value={name.value} oninput={(e) => (name.value = e.currentTarget.value)} onchange={rename} onblur={() => name.leave()} />
          {@render problem('name')}
        </div>
        {#if sel.template}
          <div class="text-[13px] text-secondary">Added from the {sel.template} template</div>
        {/if}
        {#if sel.said}
          <div class="border-l-[3px] border-line-card py-1 pl-3">
            <div class="text-xs text-muted">You said</div>
            <div class="text-[13.5px] text-nav italic">“{sel.said}”</div>
          </div>
        {/if}
        {#if sel.intent}
          <div class="flex flex-col gap-1.5">
            <label for="rule-intent" class="text-[13px] font-semibold">When the email is about</label>
            <textarea id="rule-intent" rows="2" class="field h-auto resize-y py-2.5" value={intent.value} oninput={(e) => (intent.value = e.currentTarget.value)} onchange={saveIntent} onblur={() => intent.leave()}></textarea>
            {@render problem('intent')}
          </div>
        {/if}
        {#if rulesApi.leaves(sel.conditions).length}
          <div class="flex flex-col gap-1.5">
            <div class="text-[13px] font-semibold">Conditions</div>
            <div class="flex flex-wrap gap-1.5">
              {#each rulesApi.leaves(sel.conditions) as c}
                <span class="rounded bg-neutral px-2 py-1 font-mono text-[12.5px] text-ink-soft">{condText(c)}</span>
              {/each}
            </div>
          </div>
        {/if}
        {#if treeWords(sel.exceptions)}
          <div class="text-[13px]"><span class="font-semibold">Unless</span> <span class="text-nav">{treeWords(sel.exceptions)}</span></div>
        {/if}
        <div class="text-[13px]"><span class="font-semibold">Then</span> <span class="text-nav">{actionsText(sel.actions, trashTo)}</span></div>
        <div class="flex flex-col gap-2.5 rounded-md border border-line-divider bg-selected-row p-3">
          {#key sel.id}
            <MoreOptions id="rule" value={sel} onchange={save} stackLabel="Stacks: also applies after another rule matched" {problems} />
          {/key}
        </div>
        <div class="flex flex-wrap gap-3.5">
          <div class="flex flex-[1_1_160px] flex-col gap-1.5">
            {#key sel.id}
              <ModelPicker id="rule-model" value={sel.model} invalid={problems.some((p) => p.part === 'model') ? { 'aria-invalid': true } : {}} onchange={(model) => save({ model })} onback={() => putBack('model')} />
            {/key}
            {@render problem('model')}
          </div>
          <div class="flex flex-[1_1_160px] flex-col gap-1.5">
            <Threshold id="rule-thr" value={sel.min_confidence} disabled={!sel.intent} onchange={(v) => save({ min_confidence: v })} />
            {@render problem('min_confidence')}
          </div>
        </div>
        </fieldset>
        <div class="flex flex-wrap items-center gap-2">
          {#if manage}
            <a href="#/compose?edit={sel.id}" class="btn-primary">Edit conditions</a>
            <button type="button" class="btn font-semibold" aria-expanded={rewriting === sel.id} onclick={() => ((rewriting = rewriting === sel.id ? 0 : sel.id), (improving = 0))}>Rewrite with AI</button>
            <button type="button" class="btn font-semibold" onclick={() => ((rewriting = sel.id), improving++)}>Improve rule</button>
            <TestRunner run={test} />
          {/if}
          <button type="button" class="btn" disabled={undoing} aria-expanded={askingUndo === sel.id} onclick={() => (askingUndo = sel.id)}>{undoing ? 'Undoing…' : 'Undo what it did today'}</button>
          {#if manage}
            <button type="button" class="min-h-10 rounded border-0 bg-transparent px-3.5 text-trash max-md:min-h-11" onclick={del}>Delete rule</button>
          {/if}
        </div>
        {#if askingUndo === sel.id}
          <ConfirmBox
            question="Put every email {sel.name} moved today back where it was?"
            note={UNDO_IGNORES_DRY_RUN}
            confirm="Yes, undo today"
            onconfirm={undo}
            oncancel={() => (askingUndo = 0)}
          />
        {/if}
        {#if undoing}
          <Waiting text="Putting the emails back where they were" />
        {/if}
        {#if result?.ok}
          <div role="status" class="rounded bg-selected p-3 text-[13px]">{result.text}</div>
        {:else if result?.text}
          <div role="alert" class="rounded border border-warn-line bg-warn-bg px-3 py-2.5 text-[13px] text-warn">{result.text}</div>
        {:else if result}
          <div role="status" class="rounded bg-selected p-3 text-[13px]"><a href="#/accounts" class="font-semibold underline">Connect a mailbox</a> to test rules.</div>
        {/if}
      </aside>
    {/if}
  </div>
  {#if sel && rewriting === sel.id}
    {#key `${sel.id}-${improving}`}
      <Rewrite rule={sel} improve={improving > 0} onclose={() => ((rewriting = 0), (improving = 0))} />
    {/key}
  {/if}
  {/if}
</div>
