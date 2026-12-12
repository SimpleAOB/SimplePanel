<script>
  // Disk space and automatic cleanup of old Docker images and build cache.
  // Simple view: disk use, what can be freed, Clean up now, and on/off.
  // Advanced view: schedule, images kept per app, build cache limit, the
  // early-run disk level, and the list of images a run removes.
  import { onMount } from 'svelte';
  import { api } from '../../lib/api.js';
  import { ui } from '../../lib/state.svelte.js';
  import { bytes, dateTime } from '../../lib/format.js';

  let st = $state(null);
  let est = $state(null);
  let estErr = $state('');
  let err = $state('');
  let msg = $state('');
  let saveErr = $state('');
  let busy = $state(false);
  let showList = $state(false);
  // Advanced fields
  let hour = $state(4);
  let keep = $state(2);
  let cacheMb = $state(0);
  let diskPct = $state(85);

  function fill(s) {
    st = s;
    hour = s.effective.hour;
    keep = s.effective.keep;
    cacheMb = s.settings.cacheMb || 0;
    diskPct = s.settings.diskPct === -1 ? 0 : s.effective.diskPct;
  }

  async function load(withEstimate = true) {
    try {
      const s = await api.get('/cleanup' + (withEstimate ? '?estimate=1' : ''));
      fill(s);
      if (withEstimate) {
        est = s.estimate || null;
        estErr = s.estimateError || '';
      }
      return s;
    } catch (e) {
      err = e.message;
    }
  }

  let poll;
  function watch() {
    clearTimeout(poll);
    poll = setTimeout(async () => {
      const s = await load(false);
      if (s?.running) watch();
      else {
        busy = false;
        await load(true);
      }
    }, 1500);
  }

  onMount(() => {
    load().then((s) => s?.running && ((busy = true), watch()));
    return () => clearTimeout(poll);
  });

  async function runNow() {
    msg = saveErr = '';
    busy = true;
    try {
      fill(await api.post('/cleanup/run'));
      watch();
    } catch (e) {
      busy = false;
      saveErr = e.message;
    }
  }

  async function save(patch) {
    msg = saveErr = '';
    const body = {
      off: st.settings.off,
      hour: Number(hour),
      keep: Number(keep) || 0,
      cacheMb: Number(cacheMb) || 0,
      diskPct: Number(diskPct) > 0 ? Number(diskPct) : -1,
      ...patch,
    };
    try {
      fill(await api.put('/cleanup/settings', body));
      msg = 'Saved.';
      load(true);
    } catch (e) {
      saveErr = e.message;
    }
  }

  function submit(e) {
    e.preventDefault();
    save({});
  }

  let diskPctUsed = $derived(st?.diskTotal ? Math.round((st.diskUsed / st.diskTotal) * 100) : 0);
  let level = $derived(diskPctUsed >= 90 ? 'bad' : diskPctUsed >= 80 ? 'warn' : 'good');
  let last = $derived(st?.last);
  let pad = (h) => String(h).padStart(2, '0') + ':00';
  const reasons = { 'old-build': 'older build', 'deleted-app': 'deleted app or preview', 'old-panel': 'old SimplePanel version' };

  function lastSummary(r) {
    const parts = [];
    if (r.images) parts.push(`${r.images} old image${r.images === 1 ? '' : 's'}`);
    if (r.dangling) parts.push(`${r.dangling} untagged image${r.dangling === 1 ? '' : 's'}`);
    if (r.cacheFreed) parts.push(`${bytes(r.cacheFreed)} of build cache`);
    return parts.length ? parts.join(', ') : 'nothing to remove';
  }
  const triggers = { schedule: 'daily run', disk: 'disk was getting full', manual: 'started by hand' };
</script>

{#if err}<p class="error">{err}</p>{/if}
{#if st}
  <section class="card disk">
    <div class="head">
      <h3>Disk</h3>
      {#if st.diskTotal}<span class="faint">{bytes(st.diskTotal)} on this server</span>{/if}
    </div>

    {#if st.diskTotal}
      <div class="meter">
        <div class="label"><span>In use</span><span class="num {level}">{bytes(st.diskUsed)} · {diskPctUsed}%</span></div>
        <div class="bar"><span class="fill {level}" style:width="{Math.min(diskPctUsed, 100)}%"></span></div>
      </div>
    {/if}

    <div class="free">
      <div class="free-text">
        {#if busy || st.running}
          <strong>Cleaning up…</strong>
          <small class="faint">Removing old images and build cache. This can take a minute.</small>
        {:else if est}
          {#if est.total > 0}
            <strong>About {bytes(est.total)} can be freed</strong>
            <small class="faint">
              {[
                est.oldImages ? `${bytes(est.oldBytes)} in ${est.oldImages} old image${est.oldImages === 1 ? '' : 's'}` : '',
                est.danglingBytes ? `${bytes(est.danglingBytes)} in untagged images` : '',
                est.cacheFree ? `${bytes(est.cacheFree)} of build cache` : '',
              ]
                .filter(Boolean)
                .join(', ')}.
              Docker uses {bytes(est.imagesBytes)} for images and {bytes(est.cacheBytes)} for build cache in total.
            </small>
          {:else}
            <strong>Nothing to clean up</strong>
            <small class="faint">Docker uses {bytes(est.imagesBytes)} for images and {bytes(est.cacheBytes)} for build cache. All of it is in use or within the limits.</small>
          {/if}
        {:else if estErr}
          <small class="error">Couldn't measure: {estErr}</small>
        {:else}
          <small class="faint">Measuring…</small>
        {/if}
      </div>
      <button class="btn primary" disabled={busy || !!st.running} onclick={runNow}>Clean up now</button>
    </div>

    <label class="check">
      <input type="checkbox" checked={!st.settings.off} onchange={(e) => save({ off: !e.currentTarget.checked })} />
      Clean up automatically every day
    </label>
    <small class="faint">
      Removes images from older deploys, images of deleted apps and previews, untagged leftovers and extra build cache. Each app
      keeps the image it runs and the one before it, so rollbacks still work. Databases and volumes with your data are never
      touched.
      {#if st.nextRun}Next run: {dateTime(st.nextRun)}{#if st.effective.diskPct > 0 && st.settings.diskPct !== -1}, or sooner if the disk is more than {st.effective.diskPct}% full{/if}.{/if}
    </small>

    {#if last}
      <p class="last" class:warn-text={last.errors?.length}>
        Last cleanup {dateTime(last.at)} ({triggers[last.trigger] || last.trigger}): freed {bytes(last.freed)}, {lastSummary(last)}.
        {#if last.skipped}{last.skipped} image{last.skipped === 1 ? ' was' : 's were'} kept because a stopped container still uses {last.skipped === 1 ? 'it' : 'them'}.{/if}
        {#if last.errors?.length}<br />{last.errors.length} problem{last.errors.length === 1 ? '' : 's'}: {last.errors.slice(0, 3).join('; ')}{/if}
      </p>
    {/if}
    {#if saveErr}<p class="error">{saveErr}</p>{/if}

    {#if ui.advanced}
      <form class="adv" onsubmit={submit}>
        <div class="grid">
          <label class="field">
            <span>Daily run at</span>
            <select class="hour" bind:value={hour}>
              {#each Array.from({ length: 24 }, (_, i) => i) as h (h)}<option value={h}>{pad(h)}</option>{/each}
            </select>
            <small>Server time ({st.timeZone}).</small>
          </label>
          <label class="field">
            <span>Builds kept per app</span>
            <div class="unit"><input type="number" min="1" max="20" bind:value={keep} /><span class="faint">images</span></div>
            <small>Newest images of each Git or static-site app. 2 = current and previous.</small>
          </label>
          <label class="field">
            <span>Build cache limit</span>
            <div class="unit"><input type="number" min="-1" step="256" bind:value={cacheMb} /><span class="faint">MB</span></div>
            <small>0 = automatic ({bytes(st.effective.autoCacheBytes)}), -1 = clear it all. More cache makes builds faster.</small>
          </label>
          <label class="field">
            <span>Run early when disk is over</span>
            <div class="unit"><input type="number" min="0" max="99" bind:value={diskPct} /><span class="faint">%</span></div>
            <small>0 = only on schedule. At most every 6 hours.</small>
          </label>
        </div>
        <div class="row end">
          {#if msg}<span class="ok">{msg}</span>{/if}
          <button class="btn primary">Save</button>
        </div>

        {#if est?.removals?.length}
          <button type="button" class="linkish" onclick={() => (showList = !showList)}>
            {showList ? 'Hide' : 'Show'} the {est.removals.length} image{est.removals.length === 1 ? '' : 's'} a cleanup removes
          </button>
          {#if showList}
            <ul class="list">
              {#each est.removals as r (r.ref)}
                <li><code>{r.ref}</code><span class="faint">{reasons[r.reason] || r.reason}{r.bytes ? ` · ${bytes(r.bytes)}` : ''}</span></li>
              {/each}
            </ul>
          {/if}
        {/if}
      </form>
    {/if}
  </section>
{/if}

<style>
  .disk {
    display: flex;
    flex-direction: column;
    gap: var(--sp-space-3);
  }
  .head {
    display: flex;
    justify-content: space-between;
    align-items: baseline;
    gap: var(--sp-space-3);
    flex-wrap: wrap;
  }
  .meter {
    display: flex;
    flex-direction: column;
    gap: var(--sp-space-1);
  }
  .label {
    display: flex;
    justify-content: space-between;
    gap: var(--sp-space-3);
    font-size: var(--sp-text-sm);
  }
  .num {
    font-variant-numeric: tabular-nums;
    font-weight: var(--sp-weight-medium);
  }
  .num.warn {
    color: var(--sp-warning);
  }
  .num.bad {
    color: var(--sp-danger);
  }
  .bar {
    height: 8px;
    border-radius: var(--sp-radius-round);
    background: var(--sp-bg-input);
    border: 1px solid var(--sp-border);
    overflow: hidden;
  }
  .fill {
    display: block;
    height: 100%;
  }
  .fill.good {
    background: var(--sp-success);
  }
  .fill.warn {
    background: var(--sp-warning);
  }
  .fill.bad {
    background: var(--sp-danger);
  }
  .free {
    display: flex;
    justify-content: space-between;
    align-items: center;
    gap: var(--sp-space-3);
    padding: var(--sp-space-3);
    border: 1px solid var(--sp-border);
    border-radius: var(--sp-radius-md);
    background: var(--sp-bg-input);
  }
  .free-text {
    display: flex;
    flex-direction: column;
    gap: var(--sp-space-1);
    min-width: 0;
  }
  .free .btn {
    flex: none;
  }
  .check {
    display: flex;
    gap: var(--sp-space-2);
    align-items: center;
    font-size: var(--sp-text-sm);
  }
  .last {
    margin: 0;
    font-size: var(--sp-text-sm);
    color: var(--sp-text-muted);
  }
  .warn-text {
    color: var(--sp-warning);
  }
  .adv {
    display: flex;
    flex-direction: column;
    gap: var(--sp-space-3);
    padding-top: var(--sp-space-3);
    border-top: 1px solid var(--sp-border);
  }
  .grid {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(190px, 1fr));
    gap: var(--sp-space-3);
  }
  .unit {
    display: flex;
    align-items: center;
    gap: var(--sp-space-2);
  }
  .unit input,
  .hour {
    width: 110px;
  }
  .end {
    justify-content: flex-end;
    align-items: center;
  }
  .linkish {
    align-self: flex-start;
  }
  .list {
    list-style: none;
    margin: 0;
    padding: 0;
    display: flex;
    flex-direction: column;
    gap: var(--sp-space-1);
    font-size: var(--sp-text-sm);
    max-height: 260px;
    overflow-y: auto;
  }
  .list li {
    display: flex;
    justify-content: space-between;
    gap: var(--sp-space-3);
  }
  .list code {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .list .faint {
    white-space: nowrap;
  }
  @media (max-width: 560px) {
    .free {
      flex-direction: column;
      align-items: stretch;
    }
  }
</style>
