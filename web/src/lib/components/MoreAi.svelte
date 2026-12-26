<script lang="ts">
  import type { Limits } from '../api/limits';
  import { canManage, isOwner } from '../state/auth.svelte';

  // What the signed-in person can do once the month's AI-sorted emails are used up: only an Owner can
  // buy more, an Admin can still add a model key, a Member can do neither.
  let { limits }: { limits: Limits } = $props();
</script>

{#if !canManage()}
  To have AI sort new mail again sooner, ask an Owner or Admin of your team.
{:else}
  <a href="#/settings" class="font-semibold underline">Add your own model key</a>{#if !isOwner() && limits.more}, or ask an Owner of your team for a larger plan or more seats,{:else if isOwner() && limits.more === 'seats'}{' or '}<a href="#/plan" class="font-semibold underline">add seats on Plan and billing</a>{:else if limits.upgrade_url}{' or '}<a href={limits.upgrade_url} class="font-semibold underline">upgrade</a>{/if} to have AI sort new mail again.
{/if}
