<script>
  // Service settings → Log shipping: which log destinations get this
  // service's logs. Owners and admins can add it to destinations that take
  // only some services.
  import { onMount } from 'svelte';
  import { api } from '../lib/api.js';
  import { kindOf } from '../lib/logship.js';

  let { appId, isPreview = false } = $props();
  let info = $state(null);
  let err = $state('');
  let busy = $state(0);

  async function load() {
    try {
      info = await api.get(`/apps/${appId}/log-shipping`);
    } catch (e) {
      err = e.message;
    }
  }
  onMount(load);

  async function set(d, include) {
    err = '';
    busy = d.id;
    try {
      await api.put(`/apps/${appId}/log-shipping`, { destinationId: d.id, include });
      await load();
    } catch (e) {
      err = e.message;
    } finally {
      busy = 0;
    }
  }
</script>

{#if info && (info.destinations.length || info.canEdit)}
  <section class="card">
    <h3>Log shipping</h3>
    {#if info.destinations.length === 0}
      <p class="muted">This service’s logs stay on this server. <a href="#/settings/logs">Add a destination</a> to also send them to Grafana Loki, syslog or another log service.</p>
    {:else}
      <p class="muted">Where this service’s logs are also sent, besides the Logs tab.</p>
      <ul class="list">
        {#each info.destinations as d (d.id)}
          <li>
            {#if d.allApps || isPreview || !info.canEdit}
              <span class="dot" class:running={d.enabled && (d.included || d.viaParent)}></span>
              <span class="grow">{d.name} <span class="faint">· {kindOf(d.kind).short}</span></span>
              <span class="faint small">
                {#if !d.enabled}off{:else if d.allApps}all services{:else if d.included || d.viaParent}sent{isPreview && d.viaParent ? ' (follows its app)' : ''}{:else}not sent{/if}
              </span>
            {:else}
              <label class="check grow">
                <input type="checkbox" checked={d.included} disabled={busy === d.id} onchange={(e) => set(d, e.currentTarget.checked)} />
                Send to {d.name} <span class="faint">· {kindOf(d.kind).short}{d.enabled ? '' : ' · off'}</span>
              </label>
            {/if}
          </li>
        {/each}
      </ul>
      {#if info.canEdit}<small class="faint">Change destinations under <a href="#/settings/logs">Settings › Log shipping</a>.</small>{/if}
    {/if}
    {#if err}<p class="error">{err}</p>{/if}
  </section>
{/if}

<style>
  .list {
    list-style: none;
    margin: 0;
    padding: 0;
    display: flex;
    flex-direction: column;
    gap: var(--sp-space-2);
  }
  .list li {
    display: flex;
    align-items: center;
    gap: var(--sp-space-2);
    font-size: var(--sp-text-sm);
  }
  .grow {
    flex: 1;
    min-width: 0;
  }
  .small {
    font-size: var(--sp-text-sm);
  }
  .check {
    display: flex;
    align-items: center;
    gap: var(--sp-space-2);
  }
</style>
