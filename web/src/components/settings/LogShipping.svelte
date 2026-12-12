<script>
  // Settings → Log shipping: send service logs to outside tools (Grafana
  // Loki, syslog, OpenTelemetry, any HTTP endpoint) for longer history.
  // The panel forwards them itself, so there's nothing to install.
  import { onMount, onDestroy } from 'svelte';
  import { api } from '../../lib/api.js';
  import { ui, timeAgo } from '../../lib/state.svelte.js';
  import { logKinds, kindOf, authLabels, facilities, emptyDestination } from '../../lib/logship.js';
  import Modal from '../Modal.svelte';
  import Icon from '../Icon.svelte';

  let dests = $state([]);
  let loaded = $state(false);
  let err = $state('');
  let editing = $state(null);
  let formErr = $state('');
  let testMsg = $state('');
  let busy = $state('');
  let removing = $state(null);
  let projects = $state([]); // [{ id, name, apps: [{ id, name }] }]
  let timer;

  async function load() {
    try {
      dests = await api.get('/log-destinations');
      err = '';
    } catch (e) {
      err = e.message;
    } finally {
      loaded = true;
    }
  }
  async function loadServices() {
    try {
      const ps = await api.get('/projects');
      projects = await Promise.all(
        ps.map(async (p) => ({ id: p.id, name: p.name, apps: (await api.get(`/projects/${p.id}/apps`)).filter((a) => !a.parentAppId).map((a) => ({ id: a.id, name: a.name })) })),
      );
    } catch {
      projects = [];
    }
  }
  onMount(() => {
    load();
    loadServices();
    timer = setInterval(() => !editing && load(), 5000);
  });
  onDestroy(() => clearInterval(timer));

  function serviceName(id) {
    for (const p of projects) {
      const a = p.apps.find((x) => x.id === id);
      if (a) return `${p.name}/${a.name}`;
    }
    return null;
  }
  function scope(d) {
    if (d.allApps) return 'all services';
    const n = d.appIds.filter((id) => serviceName(id)).length;
    return n === 1 ? serviceName(d.appIds.find((id) => serviceName(id))) : `${n} services`;
  }
  function target(d) {
    return d.kind === 'syslog' ? `${d.protocol.toUpperCase()} ${d.url}` : d.url;
  }

  function reset() {
    formErr = testMsg = '';
  }
  function openNew() {
    reset();
    editing = emptyDestination('loki');
  }
  function openEdit(d) {
    reset();
    editing = { ...emptyDestination(d.kind), ...d, secret: '', appIds: [...d.appIds] };
  }
  function pick(key) {
    const prev = kindOf(editing.kind);
    const k = kindOf(key);
    if (!editing.name || editing.name === prev.label) editing.name = k.label;
    editing.kind = key;
    if (!k.auths.includes(editing.auth)) editing.auth = k.defaultAuth;
    reset();
  }
  function toggleApp(id, on) {
    editing.appIds = on ? [...editing.appIds, id] : editing.appIds.filter((x) => x !== id);
  }

  let kind = $derived(editing ? kindOf(editing.kind) : null);
  let secretLabel = $derived(
    editing?.auth === 'basic' ? (editing.kind === 'loki' ? 'Password or access token' : 'Password') : editing?.auth === 'header' ? 'Header value' : 'Token',
  );
  let plainHTTP = $derived(editing && editing.kind !== 'syslog' && /^http:\/\//i.test(editing.url.trim()));

  function body() {
    const b = { ...editing, facility: Number(editing.facility) };
    delete b.status;
    return b;
  }

  async function test() {
    reset();
    busy = 'test';
    try {
      await api.post('/log-destinations/test', { ...body(), id: editing.id || 0 });
      testMsg = `Sent a test message to ${editing.name}. Look for “SimplePanel test message” there.`;
    } catch (e) {
      formErr = e.message;
    } finally {
      busy = '';
    }
  }

  async function save(e) {
    e?.preventDefault();
    reset();
    if (!editing.allApps && editing.appIds.length === 0) {
      formErr = 'Pick at least one service, or send logs from all services.';
      return;
    }
    busy = 'save';
    try {
      if (editing.id) await api.put(`/log-destinations/${editing.id}`, body());
      else await api.post('/log-destinations', body());
      editing = null;
      await load();
    } catch (e2) {
      formErr = e2.message;
    } finally {
      busy = '';
    }
  }

  async function setEnabled(d, on) {
    err = '';
    try {
      await api.put(`/log-destinations/${d.id}`, { ...d, enabled: on, secret: '' });
      await load();
    } catch (e) {
      err = e.message;
    }
  }

  async function remove() {
    err = '';
    try {
      await api.del(`/log-destinations/${removing.id}`);
      removing = null;
      await load();
    } catch (e) {
      err = e.message;
    }
  }

  function statusText(d) {
    const s = d.status;
    if (s.state === 'off') return 'Off';
    if (s.state === 'error') return `Failing ${timeAgo(s.lastErrorAt)}`;
    if (s.state === 'ok') return `Sending · last sent ${timeAgo(s.lastSent)}`;
    return s.services ? 'Waiting for new log lines' : 'On · no running services to follow yet';
  }
  function dotClass(d) {
    return { off: '', error: 'failed', ok: 'running', waiting: 'starting' }[d.status.state] || '';
  }
  function fmt(n) {
    return n >= 1e6 ? (n / 1e6).toFixed(1) + 'M' : n >= 1e4 ? Math.round(n / 1e3) + 'k' : String(n);
  }
</script>

<section class="card">
  <div class="row between">
    <h2>Log shipping</h2>
    <button class="btn primary" onclick={openNew}><Icon name="plus" size={16} /> Add destination</button>
  </div>
  <p class="muted">
    Send your services’ logs to Grafana Loki, a syslog server or any OpenTelemetry or HTTP log service, to keep them longer and search them there.
    SimplePanel forwards them itself, so there’s nothing to install, and its own Logs tab keeps working as before.
  </p>
  {#if err}<p class="error">{err}</p>{/if}

  {#if loaded && dests.length === 0}
    <p class="faint">No destinations yet. Logs stay on this server only, where Docker keeps a limited amount per service.</p>
  {/if}
  {#if dests.length}
    <ul class="dests">
      {#each dests as d (d.id)}
        {@const k = kindOf(d.kind)}
        <li>
          <span class="logo" aria-hidden="true">{k.badge}</span>
          <div class="grow">
            <div class="name">{d.name} <span class="kind">{k.short}</span></div>
            <div class="faint small"><span class="mono">{target(d)}</span> · {scope(d)}{d.builds ? ' · builds' : ''}{d.cron ? ' · cron' : ''}</div>
            <div class="status small">
              <span class="dot {dotClass(d)}"></span>
              <span class:danger={d.status.state === 'error'}>{statusText(d)}</span>
              {#if d.enabled && (d.status.sent || d.status.dropped)}
                <span class="faint">· {fmt(d.status.sent)} lines sent{d.status.dropped ? ` · ${fmt(d.status.dropped)} dropped` : ''}</span>
              {/if}
            </div>
            {#if d.status.state === 'error' && d.status.lastError}
              <div class="lasterr small mono">{d.status.lastError}</div>
            {/if}
            {#if ui.advanced && d.enabled}
              <div class="faint small">Following {d.status.services} service{d.status.services === 1 ? '' : 's'} · {d.status.queued} lines queued</div>
            {/if}
          </div>
          <div class="actions">
            <label class="switch" title={d.enabled ? 'Turn off' : 'Turn on'}>
              <input type="checkbox" checked={d.enabled} onchange={(e) => setEnabled(d, e.currentTarget.checked)} aria-label="Send logs to {d.name}" />
              <span class="track"><span class="thumb"></span></span>
            </label>
            <button class="btn ghost small" onclick={() => openEdit(d)}>Edit</button>
            <button class="btn ghost small icon" title="Remove {d.name}" aria-label="Remove {d.name}" onclick={() => (removing = d)}><Icon name="trash" size={16} /></button>
          </div>
        </li>
      {/each}
    </ul>
    <small class="faint">
      Lines are sent within a few seconds. If a destination is down, SimplePanel retries and keeps up to 5,000 lines waiting; older ones are dropped so the server never runs out of memory.
    </small>
  {/if}
</section>

{#if editing}
  <Modal title={editing.id ? `Edit ${editing.name}` : 'Add a log destination'} onclose={() => (editing = null)}>
    <form class="form" onsubmit={save}>
      {#if !editing.id}
        <div class="field">
          <span>Send to</span>
          <div class="segmented wrap" role="radiogroup" aria-label="Destination type">
            {#each logKinds as k (k.key)}
              <button type="button" role="radio" aria-checked={editing.kind === k.key} class:active={editing.kind === k.key} onclick={() => pick(k.key)}>{k.label}</button>
            {/each}
          </div>
        </div>
      {/if}
      <small class="help">{kind.help}</small>

      <div class="row">
        <label class="field">
          <span>Name</span>
          <input type="text" bind:value={editing.name} maxlength="60" required />
        </label>
        {#if editing.kind === 'syslog'}
          <label class="field narrow">
            <span>Protocol</span>
            <select bind:value={editing.protocol}>
              <option value="tls">TLS (encrypted)</option>
              <option value="tcp">TCP</option>
              <option value="udp">UDP</option>
            </select>
          </label>
        {/if}
      </div>
      <label class="field">
        <span>{kind.urlLabel}</span>
        <input type="text" class="mono" bind:value={editing.url} placeholder={kind.urlHint} required autocomplete="off" spellcheck="false" />
      </label>
      {#if editing.kind === 'syslog' && editing.protocol !== 'tls'}
        <small class="help warn-text">Without TLS, logs travel unencrypted. Use it only inside a private network.</small>
      {/if}

      {#if kind.auths.length > 1}
        <div class="field">
          <span>Sign in with</span>
          <div class="segmented wrap" role="radiogroup" aria-label="Sign in with">
            {#each kind.auths as a (a)}
              <button type="button" role="radio" aria-checked={editing.auth === a} class:active={editing.auth === a} onclick={() => (editing.auth = a)}>{authLabels[a]}</button>
            {/each}
          </div>
        </div>
        {#if editing.auth !== 'none'}
          <div class="row">
            {#if editing.auth === 'basic'}
              <label class="field">
                <span>{editing.kind === 'loki' ? 'Username or user ID' : 'Username'}</span>
                <input type="text" bind:value={editing.username} autocomplete="off" required />
              </label>
            {:else if editing.auth === 'header'}
              <label class="field">
                <span>Header name</span>
                <input type="text" class="mono" bind:value={editing.header} placeholder="X-Api-Key" autocomplete="off" required />
              </label>
            {/if}
            <label class="field">
              <span>{secretLabel}</span>
              <input type="password" bind:value={editing.secret} autocomplete="new-password" placeholder={editing.id && editing.hasSecret ? 'Unchanged' : ''} required={!(editing.id && editing.hasSecret)} />
            </label>
          </div>
          {#if plainHTTP}
            <small class="help warn-text">This URL isn’t https://, so the {editing.auth === 'basic' ? 'password' : 'key'} would travel unencrypted. SimplePanel only allows that for services on this server or a private network.</small>
          {/if}
        {/if}
      {/if}

      <div class="field">
        <span>Send logs from</span>
        <div class="segmented wrap" role="radiogroup" aria-label="Send logs from">
          <button type="button" role="radio" aria-checked={editing.allApps} class:active={editing.allApps} onclick={() => (editing.allApps = true)}>All services</button>
          <button type="button" role="radio" aria-checked={!editing.allApps} class:active={!editing.allApps} onclick={() => (editing.allApps = false)}>Only some services</button>
        </div>
        {#if !editing.allApps}
          <div class="picker">
            {#each projects as p (p.id)}
              {#if p.apps.length}
                <div class="proj faint small">{p.name}</div>
                {#each p.apps as a (a.id)}
                  <label class="check"><input type="checkbox" checked={editing.appIds.includes(a.id)} onchange={(e) => toggleApp(a.id, e.currentTarget.checked)} /> {a.name}</label>
                {/each}
              {/if}
            {:else}
              <span class="faint small">No services yet.</span>
            {/each}
          </div>
          <small class="help">New services aren’t added automatically. Pull request previews follow their app.</small>
        {:else}
          <small class="help">Includes services added later and pull request previews.</small>
        {/if}
      </div>
      <div class="checks">
        <label class="check"><input type="checkbox" bind:checked={editing.builds} /> Also send build and deploy logs</label>
        <label class="check"><input type="checkbox" bind:checked={editing.cron} /> Also send cron job output</label>
      </div>

      {#if ui.advanced}
        <div class="advanced">
          <div class="adv-title faint small">Advanced</div>
          {#if editing.kind === 'loki'}
            <label class="field">
              <span>Tenant ID <small class="faint">(X-Scope-OrgID, for multi-tenant Loki)</small></span>
              <input type="text" class="mono" bind:value={editing.tenant} autocomplete="off" />
            </label>
          {/if}
          {#if editing.kind === 'syslog'}
            <div class="row">
              {#if editing.protocol !== 'udp'}
                <label class="field">
                  <span>Framing</span>
                  <select bind:value={editing.framing}>
                    <option value="octet">Octet counting (RFC 6587)</option>
                    <option value="newline">Newline-delimited</option>
                  </select>
                </label>
              {/if}
              <label class="field">
                <span>Facility</span>
                <select bind:value={editing.facility}>
                  {#each facilities as [n, label] (n)}<option value={n}>{label}</option>{/each}
                </select>
              </label>
            </div>
          {:else}
            <label class="field">
              <span>Extra {editing.kind === 'loki' ? 'labels' : 'attributes'} <small class="faint">(key=value, one per line)</small></span>
              <textarea class="mono" rows="2" bind:value={editing.labels} placeholder="env=production"></textarea>
            </label>
            <small class="help">
              {#if editing.kind === 'loki'}Every line already has the labels job, host, project, service, source (app, build or cron) and stream (stdout or stderr).
              {:else if editing.kind === 'otlp'}Logs carry service.name, service.namespace (the project) and host.name; stderr lines have severity ERROR.
              {:else}Each entry has time, message, level, stream, source, project, service, host and container.{/if}
            </small>
          {/if}
          {#if editing.kind !== 'syslog' || editing.protocol === 'tls'}
            <label class="field">
              <span>Extra CA certificate <small class="faint">(PEM, for a server with a private certificate)</small></span>
              <textarea class="mono" rows="3" bind:value={editing.caCert} placeholder="-----BEGIN CERTIFICATE-----"></textarea>
            </label>
          {/if}
        </div>
      {/if}

      {#if formErr}<p class="error">{formErr}</p>{/if}
      {#if testMsg}<p class="ok">{testMsg}</p>{/if}
      <div class="row end">
        <button type="button" class="btn ghost" onclick={() => (editing = null)}>Cancel</button>
        <button type="button" class="btn" disabled={!!busy} onclick={test}>{busy === 'test' ? 'Sending…' : 'Send test message'}</button>
        <button class="btn primary" disabled={!!busy}>{busy === 'save' ? 'Saving…' : 'Save'}</button>
      </div>
    </form>
  </Modal>
{/if}

{#if removing}
  <Modal title="Remove {removing.name}?" onclose={() => (removing = null)}>
    <p class="muted">SimplePanel stops sending logs there. Logs it already sent stay at {removing.name}.</p>
    <div class="row end">
      <button class="btn ghost" onclick={() => (removing = null)}>Cancel</button>
      <button class="btn danger" onclick={remove}>Remove destination</button>
    </div>
  </Modal>
{/if}

<style>
  .dests {
    list-style: none;
    margin: 0;
    padding: 0;
    border: 1px solid var(--sp-border);
    border-radius: var(--sp-radius-md);
  }
  .dests li {
    display: flex;
    align-items: flex-start;
    gap: var(--sp-space-3);
    padding: var(--sp-space-3);
  }
  .dests li + li {
    border-top: 1px solid var(--sp-border);
  }
  .actions {
    display: flex;
    align-items: center;
    gap: var(--sp-space-1);
    flex: none;
  }
  .logo {
    display: inline-grid;
    place-items: center;
    width: 28px;
    height: 28px;
    border-radius: var(--sp-radius-md);
    background: var(--sp-bg-active);
    font-size: var(--sp-text-xs);
    font-weight: var(--sp-weight-bold);
    flex: none;
  }
  .grow {
    flex: 1;
    min-width: 0;
    overflow-wrap: anywhere;
    display: flex;
    flex-direction: column;
    gap: 2px;
  }
  .name {
    font-weight: var(--sp-weight-bold);
  }
  .kind {
    font-size: var(--sp-text-xs);
    font-weight: var(--sp-weight-medium);
    color: var(--sp-text-muted);
    border: 1px solid var(--sp-border);
    border-radius: var(--sp-radius-round);
    padding: 0 var(--sp-space-2);
    margin-left: var(--sp-space-1);
  }
  .small {
    font-size: var(--sp-text-sm);
  }
  .status {
    display: flex;
    align-items: center;
    gap: var(--sp-space-2);
    flex-wrap: wrap;
  }
  .danger {
    color: var(--sp-danger);
  }
  .lasterr {
    color: var(--sp-danger);
    font-size: var(--sp-text-xs);
  }
  .switch {
    position: relative;
    display: inline-flex;
    align-items: center;
    cursor: pointer;
    margin-right: var(--sp-space-1);
  }
  .switch input {
    position: absolute;
    opacity: 0;
    width: 1px;
    height: 1px;
  }
  .track {
    width: 34px;
    height: 20px;
    border-radius: var(--sp-radius-round);
    background: var(--sp-bg-active);
    border: 1px solid var(--sp-border-strong);
    position: relative;
    transition: background 0.15s;
  }
  .thumb {
    position: absolute;
    top: 2px;
    left: 2px;
    width: 14px;
    height: 14px;
    border-radius: 50%;
    background: var(--sp-text-muted);
    transition: transform 0.15s;
  }
  .switch input:checked + .track {
    background: var(--sp-accent);
    border-color: var(--sp-accent);
  }
  .switch input:checked + .track .thumb {
    transform: translateX(14px);
    background: #fff;
  }
  .switch input:focus-visible + .track {
    outline: 2px solid var(--sp-accent);
    outline-offset: 2px;
  }
  .form {
    display: flex;
    flex-direction: column;
    gap: var(--sp-space-3);
  }
  .segmented.wrap {
    flex-wrap: wrap;
    align-self: flex-start;
  }
  .help {
    color: var(--sp-text-muted);
  }
  .warn-text {
    color: var(--sp-warning);
  }
  .narrow {
    flex: 0 1 180px !important;
  }
  .picker {
    display: flex;
    flex-direction: column;
    gap: var(--sp-space-1);
    max-height: 200px;
    overflow: auto;
    border: 1px solid var(--sp-border);
    border-radius: var(--sp-radius-md);
    padding: var(--sp-space-2) var(--sp-space-3);
  }
  .proj {
    margin-top: var(--sp-space-1);
    text-transform: uppercase;
    letter-spacing: 0.04em;
    font-size: var(--sp-text-xs);
  }
  .checks {
    display: flex;
    flex-direction: column;
    gap: var(--sp-space-1);
  }
  .check {
    display: flex;
    align-items: center;
    gap: var(--sp-space-2);
    font-size: var(--sp-text-sm);
  }
  .advanced {
    display: flex;
    flex-direction: column;
    gap: var(--sp-space-3);
    border-top: 1px dashed var(--sp-border);
    padding-top: var(--sp-space-3);
  }
  @media (max-width: 760px) {
    .dests li {
      flex-wrap: wrap;
    }
    .grow {
      flex-basis: calc(100% - 40px);
    }
    .actions {
      width: 100%;
      justify-content: flex-end;
    }
  }
  .adv-title {
    text-transform: uppercase;
    letter-spacing: 0.04em;
    font-size: var(--sp-text-xs);
  }
</style>
