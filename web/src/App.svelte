<script lang="ts">
  import Router, { replace } from 'svelte-spa-router';
  import { close as closeEvents, onReconnect, open as openEvents } from './lib/api/events';
  import Nav from './lib/components/Nav.svelte';
  import PlanBanner from './lib/components/PlanBanner.svelte';
  import StarLink from './lib/components/StarLink.svelte';
  import { accounts, load as loadAccounts } from './lib/state/accounts.svelte';
  import { auth, canManage, start } from './lib/state/auth.svelte';
  import { firstRun, settle } from './lib/state/firstrun.svelte';
  import { setupReturn } from './lib/state/oneclick';
  import { load as loadPlan } from './lib/state/plan.svelte';
  import { refresh } from './lib/state/refresh';
  import { load as loadReview } from './lib/state/review.svelte';
  import { load as loadRules } from './lib/state/rules.svelte';
  import { load as loadSettings, settings, toggleDryRun } from './lib/state/settings.svelte';
  import { starShown } from './lib/state/star.svelte';
  import { toast } from './lib/state/toast.svelte';
  import { followPathRoute, routes } from './routes';
  import Login from './screens/Login.svelte';

  // An address without the hash (/rules) opens its screen, not Overview.
  followPathRoute();

  // A one-click sign-in started from first-run setup comes back to Mailboxes like any other:
  // the guide takes it up again at its mailbox step, before the screens are drawn.
  const resume = setupReturn(location.hash);
  if (resume) {
    firstRun.step = 'mailbox';
    replace(resume.slice(1));
  }

  start();
  onReconnect(refresh);

  $effect(() => {
    if (auth.status === 'in') {
      openEvents();
      loadAccounts();
      loadRules();
      loadReview();
      loadSettings();
    } else {
      closeEvents();
    }
  });

  // Only a build that sells plans has one. Everyone reads its status, so the shell tells every
  // role when it is about to end or has ended; only an Owner sees what is on sale.
  const billing = $derived(settings.value.features.billing);
  $effect(() => {
    if (auth.status === 'in' && billing) loadPlan();
  });

  // Right after the admin account is created, the first-run guide opens once the mailboxes
  // are listed, unless there already is one.
  $effect(() => {
    if (firstRun.offered && accounts.loaded) settle(accounts.list.length);
  });
</script>

{#if auth.status === 'setup' || auth.status === 'login'}
  <Login />
{:else if auth.status === 'in'}
  <div class="flex min-h-screen flex-wrap max-md:flex-col max-md:flex-nowrap">
    <Nav />

    <main class="flex min-w-0 flex-col flex-[999_1_480px] p-6 max-md:p-4">
      <div class="mx-auto flex w-full max-w-[1280px] flex-1 flex-col gap-[22px]">
        {#if settings.value.dry_run}
          <div role="status" class="flex flex-wrap items-center justify-between gap-2.5 rounded-md border border-warn-line bg-warn-bg px-4 py-3 text-warn">
            <span><strong>Dry-run is on.</strong> MailRules logs what it would do but doesn't touch your mailbox.</span>
            {#if canManage()}
              <button type="button" class="min-h-9 rounded border border-warn-strong bg-surface px-3 font-semibold text-warn max-md:min-h-11" onclick={toggleDryRun}>Go live</button>
            {/if}
          </div>
        {/if}
        <PlanBanner />
        <Router {routes} />
        {#if starShown()}
          <div class="mt-auto flex justify-end border-t border-line-card pt-4"><StarLink /></div>
        {/if}
      </div>
    </main>
  </div>
{/if}

<div aria-live="polite" class="pointer-events-none fixed inset-x-0 bottom-6 flex justify-center px-4">
  {#if toast.text}
    <div class="rounded bg-ink px-4 py-2.5 text-surface">{toast.text}</div>
  {/if}
</div>
