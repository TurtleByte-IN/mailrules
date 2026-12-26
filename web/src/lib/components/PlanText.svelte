<script lang="ts">
  import { isOwner } from '../state/auth.svelte';

  // A sentence about the plan, with the page it names as a link for the one role that has it.
  let { text }: { text: string } = $props();

  const page = 'Plan and billing';
  const parts = $derived(isOwner() ? text.split(page) : [text]);
</script>

{#each parts as part, i (i)}{#if i}<a href="#/plan" class="font-semibold underline">{page}</a>{/if}{part}{/each}
