<script>
  // Server name and top strip: tells this server apart from others.
  import { api } from '../../lib/api.js';
  import { ui } from '../../lib/state.svelte.js';
  import { brand, setBrand, PRESETS, PRESET_LABELS, stripColors } from '../../lib/branding.svelte.js';
  import BrandStrip from '../BrandStrip.svelte';

  let name = $state(brand.name);
  let color = $state(brand.color);
  let text = $state(brand.text);
  let signIn = $state(brand.signIn);
  let custom = $state(/^#/.test(brand.color) ? brand.color : '#c4262e');
  let msg = $state('');
  let err = $state('');
  let busy = $state(false);

  let isCustom = $derived(/^#/.test(color));
  let colorLabel = $derived(!color ? 'None' : isCustom ? `Custom (${color})` : PRESET_LABELS[color]);
  let changed = $derived(name !== brand.name || color !== brand.color || text !== brand.text || signIn !== brand.signIn);

  function pickCustom(v) {
    custom = v.toLowerCase();
    if (/^#[0-9a-f]{6}$/.test(custom)) color = custom;
  }

  async function save(e) {
    e.preventDefault();
    msg = err = '';
    busy = true;
    try {
      const r = await api.put('/branding', { name, color, text, signIn });
      setBrand(r);
      name = r.name;
      color = r.color;
      text = r.text;
      signIn = r.signIn;
      msg = 'Saved. Everyone signed in sees the change the next time they load the panel.';
    } catch (e2) {
      err = e2.message;
    } finally {
      busy = false;
    }
  }
</script>

<form class="card" onsubmit={save}>
  <h2>Server name and banner</h2>
  <p class="muted">
    Name this server and give it a coloured strip across the top of every page, so you can tell it apart from your other servers at a glance.
  </p>

  <label class="field">
    <span>Display name</span>
    <input type="text" bind:value={name} maxlength="40" placeholder="Production EU" />
    <small>Shown in the browser tab and the panel. Leave empty to show “SimplePanel”.</small>
  </label>

  <fieldset class="field colors">
    <legend>Banner colour <span class="faint">· {colorLabel}</span></legend>
    <div class="swatches">
      <label class="swatch none" title="None">
        <input type="radio" name="strip-color" value="" bind:group={color} aria-label="No banner" />
        <span class="dot"></span>
      </label>
      {#each PRESETS as p (p)}
        <label class="swatch" title={PRESET_LABELS[p]} style="--sw: var(--sp-strip-{p})">
          <input type="radio" name="strip-color" value={p} bind:group={color} aria-label={PRESET_LABELS[p]} />
          <span class="dot"></span>
        </label>
      {/each}
      {#if isCustom || ui.advanced}
        <label class="swatch" title="Custom" style="--sw: {custom}">
          <input type="radio" name="strip-color" value={custom} bind:group={color} aria-label="Custom colour" />
          <span class="dot"></span>
        </label>
      {/if}
    </div>
  </fieldset>

  <label class="field">
    <span>Banner text</span>
    <input type="text" bind:value={text} maxlength="100" placeholder="THIS IS PRODUCTION, BE CAREFUL" disabled={!color} />
    <small>{color ? 'Optional. Leave empty for a thin coloured line.' : 'Pick a colour to turn the banner on.'}</small>
  </label>

  {#if stripColors(color)}
    <div class="preview">
      <span class="faint small">Preview</span>
      <BrandStrip preview={{ name, color, text }} />
    </div>
  {/if}

  {#if ui.advanced}
    <div class="advanced">
      <div class="row">
        <label class="field custom">
          <span>Custom colour</span>
          <div class="pick">
            <input type="color" value={custom} oninput={(e) => pickCustom(e.currentTarget.value)} aria-label="Pick a custom colour" />
            <input type="text" class="mono" value={custom} maxlength="7" spellcheck="false" oninput={(e) => pickCustom(e.currentTarget.value)} />
          </div>
          <small>The text turns black or white, whichever reads better.</small>
        </label>
      </div>
      <label class="check">
        <input type="checkbox" bind:checked={signIn} />
        <span>Also show the name and banner on the sign-in page<small class="faint">Anyone who opens the panel's address sees them, without signing in.</small></span>
      </label>
    </div>
  {/if}

  <div class="row end">
    <button class="btn primary" disabled={busy || !changed}>Save</button>
  </div>
  {#if msg}<p class="ok">{msg}</p>{/if}
  {#if err}<p class="error">{err}</p>{/if}
</form>

<style>
  .colors {
    border: 0;
    margin: 0;
    padding: 0;
    min-width: 0;
  }
  .colors legend {
    padding: 0;
    margin-bottom: var(--sp-space-2);
    font-size: var(--sp-text-sm);
    font-weight: var(--sp-weight-medium);
  }
  .swatches {
    display: flex;
    flex-wrap: wrap;
    gap: var(--sp-space-2);
  }
  .swatch {
    position: relative;
    cursor: pointer;
  }
  .swatch input {
    position: absolute;
    opacity: 0;
    inset: 0;
    margin: 0;
    cursor: pointer;
  }
  .dot {
    display: block;
    width: 32px;
    height: 32px;
    border-radius: var(--sp-radius-round);
    background: var(--sw);
    border: 1px solid var(--sp-border-strong);
    box-shadow: 0 0 0 2px var(--sp-bg-elevated);
    transition: box-shadow var(--sp-transition);
  }
  .none .dot {
    background: linear-gradient(135deg, transparent 45%, var(--sp-text-faint) 45%, var(--sp-text-faint) 55%, transparent 55%), var(--sp-bg-input);
  }
  .swatch input:checked + .dot {
    box-shadow: 0 0 0 2px var(--sp-bg-elevated), 0 0 0 4px var(--sp-accent);
  }
  .swatch input:focus-visible + .dot {
    box-shadow: 0 0 0 2px var(--sp-bg-elevated), 0 0 0 4px var(--sp-focus-ring);
  }
  .preview {
    display: flex;
    flex-direction: column;
    gap: var(--sp-space-1);
  }
  .small {
    font-size: var(--sp-text-xs);
  }
  .advanced {
    display: flex;
    flex-direction: column;
    gap: var(--sp-space-3);
    border-top: 1px solid var(--sp-border);
    padding-top: var(--sp-space-3);
  }
  .custom {
    max-width: 280px;
  }
  .pick {
    display: flex;
    gap: var(--sp-space-2);
    align-items: center;
  }
  .pick input[type='color'] {
    width: 40px;
    height: 34px;
    padding: 2px;
    flex: none;
    border-radius: var(--sp-radius-sm);
    border: 1px solid var(--sp-border-strong);
    background: var(--sp-bg-input);
    cursor: pointer;
  }
  .check {
    display: flex;
    gap: var(--sp-space-2);
    align-items: flex-start;
    font-size: var(--sp-text-sm);
  }
  .check input {
    margin-top: 3px;
  }
  .check span {
    display: flex;
    flex-direction: column;
  }
</style>
