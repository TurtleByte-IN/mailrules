<script lang="ts">
  import type { Decider, UrlName } from '../../lib/api/settings';
  import { Draft } from '../../lib/state/draft.svelte';
  import { patch, settings, setUrl, warningId as needed } from '../../lib/state/settings.svelte';
  import { composerProvider } from './keysInUse';

  /**
   * The decision model, its model name, the URL of a decider on the user's own endpoint, and
   * the daemon's warnings about what is still missing. Used by Settings and by the first-run
   * guide. `chosen` is the decider picked in the list, saved or not yet (one that needs a model
   * name is saved once it has one).
   */
  let { chosen = $bindable() }: { chosen?: Decider } = $props();

  // needsModel: the daemon refuses these deciders without a model name (they have no default).
  const deciders: { id: Decider; name: string; note: string; needsModel?: true }[] = [
    { id: 'jev', name: 'Jev (recommended)', note: 'Decision model with calibrated confidence. About $0.32 per month at 100 emails a day.' },
    { id: 'clef', name: 'Clef', note: 'Jev-compatible decision model from Cloudflare. Uses your Cloudflare account.' },
    { id: 'anthropic', name: 'Claude Haiku 4.5 only', note: 'Every uncertain email goes to Claude Haiku 4.5. About $1.25 to $2.35 per month at 100 emails a day.' },
    { id: 'openai', name: 'OpenAI-compatible endpoint', note: 'Uses your OpenAI API key. Name the model below.', needsModel: true },
    { id: 'ollama', name: 'Ollama on my server', note: 'Runs on your own server. Free, private, slower on small machines. Name the model below.', needsModel: true },
    { id: 'ollama-decision', name: 'Ollama decision model', note: 'Jev-compatible decision model on your own server. Free and private. Needs Ollama 0.35 or later; uses tev1:4b unless you name another below.' },
  ];
  // Where a decider that runs on the user's own endpoint is reached; shown while the decider or
  // the rule composer model uses that provider.
  const urls: { id: UrlName; decider: Decider; also?: Decider; label: string; placeholder: string }[] = [
    { id: 'openai_base_url', decider: 'openai', label: 'Endpoint URL', placeholder: 'api.openai.com' },
    { id: 'ollama_url', decider: 'ollama', also: 'ollama-decision', label: 'Ollama server URL', placeholder: 'http://localhost:11434' },
  ];
  const guides: Partial<Record<Decider, string>> = { ollama: 'https://docs.ollama.com/quickstart', 'ollama-decision': 'https://docs.ollama.com/capabilities/decision' };

  const s = $derived(settings.value);
  // The decider and its model name are one choice: they are validated, saved and kept together.
  const choice = new Draft(() => ({ decider: s.decider, model: s.decider_model }));
  const decider = $derived(choice.value.decider);
  const picked = $derived(deciders.find((d) => d.id === decider));
  const unnamed = $derived(!!picked?.needsModel && !choice.value.model.trim());
  const shownUrls = $derived(urls.filter((u) => u.decider === decider || u.also === decider || u.decider === composerProvider(s.composer_model)));
  const url = { openai_base_url: new Draft(() => s.openai_base_url), ollama_url: new Draft(() => s.ollama_url) };
  let urlErrors = $state<Record<UrlName, string>>({ openai_base_url: '', ollama_url: '' });

  $effect(() => {
    chosen = decider;
  });

  // A decider that needs a model waits for one; a refused change snaps back to what is saved.
  async function saveDecider() {
    if (unnamed) return;
    const { decider, model } = choice.value;
    await choice.save(() => patch({ decider, decider_model: model.trim() }));
  }
</script>

<div class="flex flex-col gap-1.5">
  <label for="set-decider" class="text-[13px] font-semibold">Decision model</label>
  <select
    id="set-decider"
    class="field h-11 max-w-[360px] px-2.5"
    bind:value={() => decider, (d) => (choice.value = { decider: d, model: d === s.decider ? s.decider_model : '' })}
    onchange={saveDecider}
  >
    {#each deciders as d (d.id)}
      <option value={d.id}>{d.name}</option>
    {/each}
  </select>
  <div class="text-[12.5px] text-secondary">
    {picked?.note}
    {#if guides[decider]}
      <a href={guides[decider]} target="_blank" rel="noopener noreferrer" class="font-semibold">Setup guide</a>
    {/if}
  </div>
  {#each s.warnings as w (w.path)}
    <div id="warn-{w.path}" role="status" class="rounded-md border border-warn-line bg-warn-bg px-4 py-3 text-warn">{w.message}</div>
  {/each}
</div>
<div class="flex flex-col gap-1.5">
  <label for="set-decider-model" class="text-[13px] font-semibold">Decision model name</label>
  <input
    id="set-decider-model"
    class="field h-11 max-w-[360px] font-mono text-[13px]"
    autocomplete="off"
    placeholder={picked?.needsModel ? 'Required' : "Provider's default"}
    aria-invalid={unnamed}
    bind:value={() => choice.value.model, (model) => (choice.value = { decider, model })}
    onchange={saveDecider}
    onblur={() => unnamed || choice.leave()}
  />
  {#if picked && unnamed}
    <div role="alert" class="text-[12.5px] text-trash">{picked.name} has no default model. Name one to switch to it; until then MailRules keeps using the saved decision model.</div>
  {:else}
    <div class="text-[12.5px] text-secondary">Leave empty to use the provider's default.</div>
  {/if}
</div>
{#each shownUrls as u (u.id)}
  <div class="flex flex-col gap-1.5">
    <label for="set-{u.id}" class="text-[13px] font-semibold">{u.label}</label>
    <input
      id="set-{u.id}"
      class="field h-11 max-w-[360px] font-mono text-[13px]"
      type="url"
      autocomplete="off"
      placeholder={u.placeholder}
      aria-invalid={!!urlErrors[u.id]}
      aria-describedby={needed(u.id)}
      value={url[u.id].value}
      oninput={(e) => (url[u.id].value = e.currentTarget.value)}
      onchange={(e) => {
        const entered = (url[u.id].value = e.currentTarget.value);
        url[u.id].save(async () => !(urlErrors[u.id] = await setUrl(u.id, entered.trim())), 'keep');
      }}
      onblur={() => url[u.id].leave()}
    />
    {#if urlErrors[u.id]}
      <div role="alert" class="text-[12.5px] text-trash">{urlErrors[u.id]}</div>
    {/if}
    {#if needed(u.id)}
      <div class="text-[12.5px] text-warn">Needed</div>
    {/if}
  </div>
{/each}
