<script>
  // One service on the project overview's large view: status and its CPU,
  // memory and network graphs. Refreshes every 30 seconds.
  import { onMount } from 'svelte';
  import { api } from '../lib/api.js';
  import { bytes, rate, pct } from '../lib/format.js';
  import { isLong, memLimitOf, cpuLimitOf } from '../lib/metrics.js';
  import { appIcon } from '../lib/state.svelte.js';
  import Chart from './Chart.svelte';
  import Icon from './Icon.svelte';
  import StatusBadge from './StatusBadge.svelte';

  let { app, projectId, range } = $props();

  let m = $state(null);
  let err = $state('');

  async function load() {
    const asked = range;
    try {
      const r = await api.get(`/apps/${app.id}/metrics?range=${asked}`);
      if (asked !== range) return; // another range was picked meanwhile
      m = r;
      err = '';
    } catch (e) {
      if (asked === range) err = e.message;
    }
  }
  onMount(() => {
    const t = setInterval(() => !document.hidden && load(), 30000);
    return () => clearInterval(t);
  });
  $effect(() => {
    range;
    load();
  });

  let pts = $derived(m?.samples ?? []);
  let last = $derived(pts[pts.length - 1]);
  let long = $derived(isLong(range));
  let memLimit = $derived(memLimitOf(m));
</script>

<section class="card service" aria-label={app.name}>
  <div class="head">
    <a class="name" href="#/p/{projectId}/a/{app.id}">{app.name}</a>
    <StatusBadge status={app.status} />
    <span class="src faint mono">
      <Icon name={appIcon(app)} size={14} />
      <span class="text">{app.source === 'git' ? app.gitUrl.replace('https://', '') : app.image}</span>
    </span>
    {#if last && memLimit}<span class="faint small">{pct((last.mem / memLimit) * 100)} of the {bytes(memLimit, 0)} memory limit</span>{/if}
  </div>
  {#if err}<p class="error">{err}</p>{/if}
  {#if m}
    <div class="charts">
      <Chart title="CPU" series={[{ key: 'cpu', label: 'CPU', color: 'var(--sp-series-1)' }]} points={pts} format={(v) => pct(v)} limit={cpuLimitOf(m)} limitLabel="CPU limit" {long} table={false} />
      <Chart title="Memory" series={[{ key: 'mem', label: 'Memory', color: 'var(--sp-series-1)' }]} points={pts} format={(v) => bytes(v, 0)} limit={memLimit} limitLabel="Memory limit" {long} table={false} />
      <Chart
        title="Network"
        series={[
          { key: 'rx', label: 'In', color: 'var(--sp-series-1)' },
          { key: 'tx', label: 'Out', color: 'var(--sp-series-2)' },
        ]}
        points={pts}
        format={rate}
        {long}
        table={false}
      />
    </div>
  {:else if !err}
    <div class="loading faint">Loading…</div>
  {/if}
</section>

<style>
  .service {
    display: flex;
    flex-direction: column;
    gap: var(--sp-space-3);
    min-width: 0;
  }
  .head {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    gap: var(--sp-space-2) var(--sp-space-3);
  }
  .name {
    font-weight: var(--sp-weight-bold);
    color: var(--sp-text);
  }
  .src {
    display: flex;
    align-items: center;
    gap: var(--sp-space-1);
    min-width: 0;
    flex: 1 1 160px;
  }
  .text {
    overflow: hidden;
    white-space: nowrap;
    text-overflow: ellipsis;
  }
  .small {
    font-size: var(--sp-text-xs);
  }
  .charts {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(min(280px, 100%), 1fr));
    gap: var(--sp-space-4);
  }
  /* The charts' height, so the page doesn't jump when they arrive. */
  .loading {
    min-height: 178px;
    display: grid;
    place-items: center;
    font-size: var(--sp-text-sm);
  }
</style>
