<script lang="ts">
  import { age } from './schedule';

  /** One email of a schedule: what its next run takes, or what a past run did. */
  interface Row {
    key: number;
    from: string;
    subject: string;
    /** Mailbox and folder it is, or was, in. */
    where: string;
    received: number | null;
    /** The moment its age is told at, in seconds; now when left out. */
    at?: number;
    rule: string;
    to: string;
    trash: boolean;
  }
  /** `excluded` and `ontoggle` make the rows tickable. */
  let { rows, excluded, ontoggle }: { rows: Row[]; excluded?: ReadonlySet<number>; ontoggle?: (key: number) => void } = $props();

  const STEP = 20;
  let shown = $state(STEP);
  // On a phone the row stacks beside its checkbox.
  const grid = 'grid items-center gap-x-2 gap-y-1 border-t border-line-divider py-3 text-[13px] max-lg:grid-cols-[36px_minmax(0,1fr)] lg:grid-cols-[24px_minmax(0,1fr)_minmax(0,1.4fr)_minmax(0,0.6fr)_minmax(0,1fr)_minmax(0,1fr)]';
</script>

{#snippet cells(r: Row, skip: boolean)}
  <span class="font-mono break-words max-lg:col-start-2">{r.from}</span>
  <span class="break-words max-lg:col-start-2">{r.subject || '(no subject)'}<small class="block text-[13px] break-words text-secondary">{r.where}</small></span>
  <span class="max-lg:col-start-2">{age(r.received, r.at)}</span>
  <span class="break-words max-lg:col-start-2">{r.rule}</span>
  <span class="max-lg:col-start-2"><span class="chip break-words whitespace-normal! {!skip && r.trash ? 'chip-trash' : 'chip-neutral'}">{skip ? 'Stays here' : r.to}</span></span>
{/snippet}

<div class="min-w-0">
  <div class="{grid} text-muted max-lg:hidden" aria-hidden="true"><span></span><span>From</span><span>Subject</span><span>Age</span><span>Rule</span><span>Where it goes</span></div>
  <ul>
    {#each rows.slice(0, shown) as r (r.key)}
      <li>
        {#if ontoggle}
          {@const skip = excluded?.has(r.key) ?? false}
          <label class="{grid} cursor-pointer">
            <input type="checkbox" class="max-lg:m-1.5 max-lg:self-start" checked={!skip} aria-label="Move {r.from} · {r.subject}" onchange={() => ontoggle(r.key)} />
            {@render cells(r, skip)}
          </label>
        {:else}
          <div class={grid}><span class="max-lg:hidden"></span>{@render cells(r, false)}</div>
        {/if}
      </li>
    {/each}
  </ul>
  {#if rows.length > shown}
    <button type="button" class="btn" onclick={() => (shown += STEP)}>Show more emails</button>
  {/if}
</div>
