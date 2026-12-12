<script>
  // Full-width strip across the top of every page, in the colour and with
  // the text chosen in Settings → General. Text is plain (escaped) text.
  import { brand, stripColors } from '../lib/branding.svelte.js';

  // preview: show these values instead of the saved ones (settings page).
  let { preview = null } = $props();
  let b = $derived(preview || brand);
  let colors = $derived(stripColors(b.color));
  let height = $state(0);

  // The mobile menu sits below the strip, so it stays visible.
  $effect(() => {
    if (preview) return;
    document.documentElement.style.setProperty('--sp-strip-height', `${colors ? height : 0}px`);
    return () => document.documentElement.style.setProperty('--sp-strip-height', '0px');
  });
</script>

{#if colors}
  <div
    class="strip"
    class:slim={!b.text}
    class:inline={!!preview}
    role={preview ? undefined : 'banner'}
    aria-label={b.text ? undefined : `${b.name || 'Server'} banner`}
    style="--strip-bg: {colors.bg}; --strip-fg: {colors.fg}"
    bind:offsetHeight={height}
  >
    {#if b.text}<span class="text">{b.text}</span>{/if}
  </div>
{/if}

<style>
  .strip {
    flex: none;
    width: 100%;
    background: var(--strip-bg);
    color: var(--strip-fg);
    border-bottom: 1px solid var(--sp-strip-edge);
    padding: var(--sp-space-1) var(--sp-space-4);
    text-align: center;
    font-size: var(--sp-text-sm);
    font-weight: var(--sp-weight-bold);
    letter-spacing: 0.04em;
    line-height: 1.4;
    position: relative;
    z-index: 30;
  }
  .strip.slim {
    padding: 0;
    height: var(--sp-strip-height-slim);
  }
  .strip.inline {
    border-radius: var(--sp-radius-md);
    border: 1px solid var(--sp-strip-edge);
    z-index: auto;
  }
  .strip.inline.slim {
    height: calc(var(--sp-strip-height-slim) + 2px);
  }
  .text {
    overflow-wrap: anywhere;
  }
</style>
