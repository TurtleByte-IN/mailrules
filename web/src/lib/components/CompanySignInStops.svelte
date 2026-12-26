<script lang="ts">
  import type { PlanInfo } from '../api/plan';
  import { fullDay } from '../format';

  // When company sign-in stops, for a team that had it and lost it with its plan or seats. Nothing
  // while the team may use it, when it never could, and once the day has passed.
  let { info }: { info: PlanInfo | null } = $props();

  const at = $derived(info?.company_sign_in && !info.company_sign_in.allowed ? (info.company_sign_in.ends_at ?? 0) : 0);
</script>

{#if at * 1000 > Date.now()}
  <p class="rounded border border-warn-line bg-warn-bg px-3 py-2.5 text-[13px] text-warn">Company sign-in stops on {fullDay(at)}. From then on your team signs in by email.</p>
{/if}
