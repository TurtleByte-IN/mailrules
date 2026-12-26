<script lang="ts">
  import { Draft } from '../../lib/state/draft.svelte';
  import { modelChoice, modelNames } from './text';

  // The model that decides a rule's plain-English part. A listed model is saved as soon as it is
  // picked. OpenAI, Ollama and "Other" ask for a `name:model` first, and the daemon's own refusal
  // (its CheckModel text) is shown beside the field by the parent. A stored value the list does
  // not know stays selected as it is; nothing changes it until another is set, here or elsewhere.
  // `onchange` resolves false when the model was refused.
  let { id, value, onchange, invalid = {} }: { id: string; value: string; onchange: (v: string) => unknown; invalid?: Record<string, unknown> } = $props();

  // The choice made in the list and the name typed for it: what is saved, or what is not set yet.
  const saved = $derived({ choice: modelChoice(value), typed: value in modelNames ? '' : value });
  const entry = new Draft(() => saved);
  const choice = $derived(entry.value.choice);
  const typed = $derived(entry.value.typed);
  const custom = $derived(!(choice in modelNames));
  const hints: Record<string, string> = { openai: 'openai:gpt-4o-mini', ollama: 'ollama:llama3.2', other: 'name:model' };

  function pick(v: string) {
    const listed = v in modelNames;
    entry.value = v === saved.choice ? saved : { choice: v, typed: listed || v === 'other' ? '' : v + ':' };
    if (listed) set(v);
  }

  // Saved: both follow the stored value again. Refused: the choice and the text stay for a fix.
  const set = (v: string) => entry.save(() => onchange(v), 'keep');
</script>

<label for={id} class="text-[13px] font-semibold">Model</label>
<select {id} class="field px-2.5" value={choice} onchange={(e) => pick(e.currentTarget.value)} {...invalid}>
  {#each Object.entries(modelNames) as [v, name] (v)}
    <option value={v}>{name}</option>
  {/each}
  <option value="openai">OpenAI-compatible…</option>
  <option value="ollama">Ollama…</option>
  <option value="other">Other (name:model)…</option>
</select>
{#if custom}
  <div class="flex flex-wrap gap-2">
    <input
      class="field min-w-0 flex-[1_1_150px] font-mono"
      aria-label="Model as name:model"
      placeholder={hints[choice]}
      autocomplete="off"
      spellcheck="false"
      bind:value={() => typed, (typed) => (entry.value = { choice, typed })}
      onkeydown={(e) => e.key === 'Enter' && typed.trim() && typed.trim() !== value && set(typed.trim())}
      {...invalid}
    />
    <button type="button" class="btn font-semibold" disabled={!typed.trim() || typed.trim() === value} onclick={() => set(typed.trim())}>Set model</button>
  </div>
{/if}
