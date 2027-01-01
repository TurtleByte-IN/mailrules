<script lang="ts">
  import { onMount } from 'svelte';
  import { TRASH_FOLDER } from '../lib/api/settings';
  import AccountCard from './settings/AccountCard.svelte';
  import CompanySignInCard from './settings/CompanySignInCard.svelte';
  import DeciderFields from './settings/DeciderFields.svelte';
  import KeyFields from './settings/KeyFields.svelte';
  import { keyOrder, keysInUse } from './settings/keysInUse';
  import NotificationsCard from './settings/NotificationsCard.svelte';
  import SummaryCard from './settings/SummaryCard.svelte';
  import { confidence } from '../lib/format';
  import { canManage, isOwner, managedNote } from '../lib/state/auth.svelte';
  import { Draft } from '../lib/state/draft.svelte';
  import { plan } from '../lib/state/plan.svelte';
  import { rules } from '../lib/state/rules.svelte';
  import { findWorkspace, hosted, load, patch, settings, toggleDryRun } from '../lib/state/settings.svelte';
  import { choose, stored, type Choice } from '../lib/theme';

  const s = $derived(settings.value);
  // The text, number and slider fields: each holds its control's own text.
  const field = {
    fallback_model: new Draft(() => s.fallback_model),
    composer_model: new Draft(() => s.composer_model),
    retention_days: new Draft(() => String(s.retention_days)),
    escalate_below: new Draft(() => String(Math.round(s.escalate_below * 100))),
    min_confidence: new Draft(() => String(Math.round(s.min_confidence * 100))),
  };
  const inUse = $derived(keysInUse({ decider: s.decider, fallback_model: s.fallback_model, composer_model: s.composer_model, keys: s.keys, ruleModels: rules.list.map((r) => r.model) }));

  // The shell loaded the settings once; a warning may have appeared since (a Claude request
  // refused for want of a workspace), so the screen reads them afresh when it opens. A failed
  // load is left to its Retry.
  onMount(async () => {
    if (!settings.loaded) return;
    await load();
    await findWorkspace();
  });

  /** Saves one text, number or slider field; a refused value snaps back to the saved one. */
  function saveField(e: Event & { currentTarget: HTMLInputElement }, name: keyof typeof field) {
    const el = e.currentTarget;
    field[name].value = el.value;
    const value = el.type === 'range' ? el.valueAsNumber / 100 : el.type === 'number' ? el.valueAsNumber : el.value.trim();
    return field[name].save(() => patch({ [name]: value }));
  }

  /** Saves one switch; a refused change unticks or reticks the box to what is saved. */
  async function saveSwitch(e: Event & { currentTarget: HTMLInputElement }, name: 'trash_to_folder' | 'leave_own_mail') {
    const el = e.currentTarget;
    if (!(await patch({ [name]: el.checked }))) el.checked = s[name];
  }
</script>

<div class="flex max-w-[760px] flex-col gap-[18px]">
  <header>
    <h1>Settings</h1>
    <p class="mt-1 text-secondary">How MailRules decides, and how careful it is.</p>
    {#if !canManage()}<p class="mt-1 text-[13px] text-secondary">{managedNote}</p>{/if}
  </header>

  {#if settings.error}
    <div role="alert" class="flex flex-wrap items-center justify-between gap-2 rounded bg-trash-bg px-[18px] py-3 text-trash">
      <span>Could not load the settings. {settings.error}</span>
      <button type="button" class="btn" onclick={load}>Retry</button>
    </div>
  {/if}

  {#if settings.loaded}
    <!-- The team's settings: a Member sees them, every control off, since the daemon refuses their
         changes. Appearance and their own account stay theirs. -->
    <fieldset disabled={!canManage()} class="contents">
    <section class="card flex flex-col gap-[18px] p-5">
      <DeciderFields />
      <div class="flex flex-col gap-1.5">
        <label for="set-fallback" class="text-[13px] font-semibold">Fallback model</label>
        <input id="set-fallback" aria-describedby={s.fallback_note ? 'set-fallback-note' : undefined} class="field h-11 max-w-[360px] font-mono text-[13px]" autocomplete="off" value={field.fallback_model.value} oninput={(e) => (field.fallback_model.value = e.currentTarget.value)} onchange={(e) => saveField(e, 'fallback_model')} onblur={() => field.fallback_model.leave()} />
        <div class="text-[12.5px] text-secondary">Second opinion when the decision model is unsure. It is not asked when the decision model cannot be reached: that email is tried again, then waits in Needs review. Leave empty to turn the fallback off.</div>
        {#if s.fallback_note}
          <div id="set-fallback-note" role="status" class="text-[12.5px] text-warn">{s.fallback_note}</div>
        {/if}
      </div>
      <div class="flex flex-col gap-1.5">
        <label for="set-composer" class="text-[13px] font-semibold">Rule composer model</label>
        <input id="set-composer" class="field h-11 max-w-[360px] font-mono text-[13px]" autocomplete="off" aria-describedby="set-composer-forms" value={field.composer_model.value} oninput={(e) => (field.composer_model.value = e.currentTarget.value)} onchange={(e) => saveField(e, 'composer_model')} onblur={() => field.composer_model.leave()} />
        <div class="text-[12.5px] text-secondary">Turns what you describe into rules.</div>
        <div id="set-composer-forms" class="text-[12.5px] text-secondary">A Claude model such as <code class="font-mono">claude-haiku-4-5</code>, or <code class="font-mono">openai:gpt-4o-mini</code> or <code class="font-mono">ollama:llama3.2</code>.</div>
      </div>
      <div class="flex max-w-[420px] flex-col gap-1.5">
        <label for="set-esc" class="text-[13px] font-semibold">Unsure below {confidence(Number(field.escalate_below.value) / 100)}</label>
        <input
          id="set-esc"
          type="range"
          min="0"
          max="100"
          class="h-10 accent-ink max-md:h-11"
          value={field.escalate_below.value}
          oninput={(e) => (field.escalate_below.value = e.currentTarget.value)}
          onchange={(e) => saveField(e, 'escalate_below')}
          onblur={() => field.escalate_below.leave()}
        />
        <div class="text-[12.5px] text-secondary">Below this, MailRules asks the fallback; if still unsure, the email goes to Needs review.</div>
      </div>
      <div class="flex max-w-[420px] flex-col gap-1.5">
        <label for="set-act" class="text-[13px] font-semibold">Act at {confidence(Number(field.min_confidence.value) / 100)} or above</label>
        <input
          id="set-act"
          type="range"
          min="0"
          max="100"
          class="h-10 accent-ink max-md:h-11"
          value={field.min_confidence.value}
          oninput={(e) => (field.min_confidence.value = e.currentTarget.value)}
          onchange={(e) => saveField(e, 'min_confidence')}
          onblur={() => field.min_confidence.leave()}
        />
        <div class="text-[12.5px] text-secondary">The default for every rule; a rule can set its own.</div>
      </div>
      <div class="flex flex-col gap-1.5">
        <label for="set-ret" class="text-[13px] font-semibold">Keep email snippets for</label>
        <div class="flex items-center gap-2">
          <input id="set-ret" class="field h-11 w-[110px] px-2.5" type="number" min="1" max="3650" value={field.retention_days.value} oninput={(e) => (field.retention_days.value = e.currentTarget.value)} onchange={(e) => saveField(e, 'retention_days')} onblur={() => field.retention_days.leave()} />
          <span>days</span>
        </div>
        <div class="text-[12.5px] text-secondary">1 to 3650 days. Full email bodies are never stored.</div>
      </div>
      <label class="flex cursor-pointer items-center gap-2.5">
        <input type="checkbox" checked={s.dry_run} onchange={toggleDryRun} />
        <span><span class="font-semibold">Dry-run</span><span class="text-secondary">{' · '}log decisions without touching the mailbox</span></span>
      </label>
      <label class="flex cursor-pointer items-center gap-2.5">
        <input type="checkbox" checked={s.trash_to_folder} onchange={(e) => saveSwitch(e, 'trash_to_folder')} />
        <span><span class="font-semibold">Send trashed mail to {TRASH_FOLDER}</span><span class="text-secondary">{' · '}providers empty Trash on their own; MailRules' folder is never emptied, so mail trashed by mistake can still be found</span></span>
      </label>
      <label class="flex cursor-pointer items-center gap-2.5">
        <input type="checkbox" checked={s.leave_own_mail} onchange={(e) => saveSwitch(e, 'leave_own_mail')} />
        <span><span class="font-semibold">Leave my own emails alone</span><span class="text-secondary">{' · '}mail sent from this mailbox's own address is never sorted, trashed or sent to the AI</span></span>
      </label>
    </section>

    <SummaryCard />

    <section aria-label="Model API keys" class="card flex flex-col gap-3.5 p-5">
      <h2>Model API keys</h2>
      <p class="text-[13.5px] text-secondary">{hosted() ? 'Keys are encrypted and never logged.' : 'Keys are encrypted with your master key and never logged.'}</p>
      <KeyFields shown={keyOrder.filter((k) => inUse.has(k))} other={keyOrder.filter((k) => !inUse.has(k))} />
    </section>

    {#if s.features.notifications}
      <NotificationsCard />
    {/if}
    <!-- Company sign-in: its setup for Owners and Admins while the team may use it; else, to an Owner, how to get it. -->
    {#if (s.features.company_sign_in && canManage()) || (isOwner() && s.features.billing && plan.value?.company_sign_in && !plan.value.company_sign_in.allowed)}
      <CompanySignInCard />
    {/if}
    </fieldset>

    {#if s.server.mode === 'selfhost'}
      <section aria-label="Self-hosting" class="card p-5">
        <h2>Self-hosting</h2>
        <!-- A long folder is one word to the browser: it has to break, or it widens the page. -->
        <p class="mt-1 text-[13.5px] wrap-anywhere text-secondary">Version {s.server.version} · data in {s.server.data_dir} · listening on {s.server.listen}</p>
      </section>
    {/if}
  {/if}

  <section aria-label="Appearance" class="card flex flex-col gap-1.5 p-5">
    <label for="set-theme" class="text-[13px] font-semibold">Appearance</label>
    <select id="set-theme" class="field h-11 max-w-[360px] px-2.5" value={stored()} onchange={(e) => choose(e.currentTarget.value as Choice)}>
      <option value="system">System</option>
      <option value="light">Light</option>
      <option value="dark">Dark</option>
    </select>
    <div class="text-[12.5px] text-secondary">System follows your device's light or dark setting. Saved in this browser only.</div>
  </section>

  {#if settings.loaded && s.features.delete_account}
    <AccountCard />
  {/if}
</div>
