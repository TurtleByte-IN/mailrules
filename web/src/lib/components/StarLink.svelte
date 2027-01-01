<script lang="ts">
  import { finish } from '../state/star.svelte';

  let { primary = false, onpress = finish }: { primary?: boolean; onpress?: () => void } = $props();
</script>

<a
  class="{primary ? 'btn-primary' : 'btn font-semibold'} min-h-11 no-underline"
  href="https://github.com/TurtleByte-IN/mailrules"
  target="_blank"
  rel="noopener noreferrer"
  onclick={onpress}
>
  <svg class="text-signal" width="20" height="20" viewBox="0 0 24 24" fill="currentColor" stroke="currentColor" stroke-linejoin="round" aria-hidden="true">
    <path d="M12 2 15.1 8.5 22 9.4 17 14.4 18.3 21.5 12 18.1 5.7 21.5 7 14.4 2 9.4 8.9 8.5Z" />
  </svg>
  Star on GitHub
</a>
