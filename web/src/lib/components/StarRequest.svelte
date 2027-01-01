<script lang="ts">
  import { tick } from 'svelte';
  import { finish, loadSorted, star } from '../state/star.svelte';
  import StarLink from './StarLink.svelte';

  loadSorted();

  let card = $state<HTMLElement>();

  // The pressed button goes with the card: the focus moves on to what follows it, not back to the top of the page.
  async function close() {
    const next = card?.nextElementSibling;
    finish();
    await tick();
    if (!(next instanceof HTMLElement)) return;
    next.tabIndex = -1;
    next.focus({ preventScroll: true });
  }
</script>

{#if star.sorted > 0}
  <aside bind:this={card} aria-label="Star MailRules on GitHub" class="relative flex flex-wrap items-center gap-x-5 gap-y-3 rounded-md border border-line-card bg-selected-row py-4 pr-14 pl-[18px]">
    <div class="flex-[1_1_275px]">
      <h2 class="text-base font-bold">MailRules sorted {star.sorted} {star.sorted === 1 ? 'email' : 'emails'} for you in the last 30 days</h2>
      <p class="mt-1 text-secondary">A GitHub star helps other people find the project.</p>
    </div>
    <StarLink primary onpress={close} />
    <button type="button" class="absolute top-1 right-1 grid size-11 place-items-center rounded border-0 bg-transparent p-0 text-secondary" aria-label="Don't ask again" title="Don't ask again" onclick={close}>
      <svg width="18" height="18" viewBox="0 0 20 20" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" aria-hidden="true"><path d="M4 4l12 12M16 4 4 16" /></svg>
    </button>
  </aside>
{/if}
