<script>
  // A shell in one of the service's running containers. The server side is
  // internal/api/terminal.go. This component stays mounted while the user
  // looks at the service's other tabs, so a running command isn't cut off.
  import { onMount, tick } from 'svelte';
  import { api } from '../lib/api.js';
  import { ui } from '../lib/state.svelte.js';
  import { copyText } from '../lib/clipboard.js';
  import Icon from './Icon.svelte';

  let { aid, pid, isDb = false, canQuery = false, visible = true } = $props();

  let phase = $state('loading'); // loading | connecting | open | ended | stopped
  let message = $state('');
  let opened = $state(false); // this attempt got a shell, so there is output to show
  let containers = $state([]);
  let picked = $state(''); // task ID; empty: the first one
  let current = $state(null); // the container we are in
  let shell = $state('auto');
  let root = $state(false);
  let idleMinutes = $state(30);
  let hasSelection = $state(false);
  let host = $state();

  let term, fit, ws;
  let ctrl = $state(false); // the on-screen Ctrl key is armed
  const encoder = new TextEncoder();
  const CHUNK = 16 * 1024; // pastes are sent in pieces of this size

  // Colours come from theme.css, like everywhere else.
  function theme() {
    const css = getComputedStyle(document.documentElement);
    const v = (n) => css.getPropertyValue(n).trim();
    const t = { background: v('--sp-bg-code'), foreground: v('--sp-text'), cursor: v('--sp-text'), cursorAccent: v('--sp-bg-code'), selectionBackground: v('--sp-syn-selection') };
    for (const c of ['black', 'red', 'green', 'yellow', 'blue', 'magenta', 'cyan', 'white']) {
      t[c] = v(`--sp-term-${c}`);
      t['bright' + c[0].toUpperCase() + c.slice(1)] = v(`--sp-term-bright-${c}`);
    }
    return t;
  }

  async function setup() {
    // Loaded on first use: the terminal emulator is larger than the rest
    // of a page, and most visits don't need it.
    const [{ Terminal }, { FitAddon }] = await Promise.all([import('@xterm/xterm'), import('@xterm/addon-fit'), import('@xterm/xterm/css/xterm.css')]);
    if (!host) return false; // left the page meanwhile
    const css = getComputedStyle(document.documentElement);
    term = new Terminal({ fontFamily: css.getPropertyValue('--sp-font-mono').trim(), fontSize: 13, cursorBlink: true, scrollback: 5000, theme: theme() });
    fit = new FitAddon();
    term.loadAddon(fit);
    term.open(host);
    fit.fit();
    term.onData((d) => {
      if (ctrl) {
        ctrl = false;
        if (d.length === 1 && /[a-z@[\\\]^_]/i.test(d)) d = String.fromCharCode(d.toUpperCase().charCodeAt(0) & 31);
      }
      send(d);
    });
    term.onBinary((d) => sendBytes(Uint8Array.from(d, (c) => c.charCodeAt(0))));
    term.onResize(({ cols, rows }) => {
      if (ws?.readyState === WebSocket.OPEN) ws.send(JSON.stringify({ type: 'resize', cols, rows }));
    });
    term.onSelectionChange(() => (hasSelection = term.hasSelection()));
    term.attachCustomKeyEventHandler((e) => {
      const k = e.key.toLowerCase();
      if (!e.ctrlKey || e.altKey || e.metaKey) return true;
      // Ctrl+C copies while text is selected and interrupts otherwise.
      if (k === 'c' && (e.shiftKey || term.hasSelection())) {
        if (e.type === 'keydown') {
          e.preventDefault();
          copy();
        }
        return false;
      }
      // Leave Ctrl+V to the browser, which pastes into the terminal.
      return k !== 'v';
    });
    return true;
  }

  function send(text) {
    sendBytes(encoder.encode(text));
  }
  function sendBytes(b) {
    if (ws?.readyState !== WebSocket.OPEN || phase !== 'open') return;
    for (let i = 0; i < b.length; i += CHUNK) ws.send(b.subarray(i, i + CHUNK));
  }

  async function copy() {
    const text = term.getSelection();
    if (!text) return;
    try {
      await copyText(text);
      term.clearSelection();
    } catch (err) {
      message = err.message;
    }
    term.focus();
  }

  function key(seq) {
    send(seq);
    term.focus();
  }

  let attempt = 0;
  async function connect() {
    const mine = ++attempt;
    disconnect();
    phase = 'connecting';
    message = '';
    opened = false;
    current = null;
    await tick(); // the emulator needs its box visible to measure it
    try {
      const info = await api.get(`/apps/${aid}/terminal`);
      if (mine !== attempt) return;
      containers = info.containers;
      idleMinutes = info.idleMinutes;
      if (!containers.some((c) => c.task === picked)) picked = '';
      if (!containers.length) {
        phase = 'stopped';
        return;
      }
      if (!term && !(await setup())) return;
      if (mine !== attempt) return;
    } catch (err) {
      if (mine !== attempt) return;
      phase = 'ended';
      message = err.message;
      return;
    }
    term.reset();
    fit.fit();
    const q = new URLSearchParams({ container: picked, shell, root: root ? '1' : '0', cols: term.cols, rows: term.rows });
    const sock = new WebSocket(`${location.origin.replace(/^http/, 'ws')}/api/apps/${aid}/terminal/ws?${q}`);
    sock.binaryType = 'arraybuffer';
    ws = sock;
    sock.onmessage = (e) => {
      if (ws !== sock) return;
      if (typeof e.data !== 'string') {
        term.write(new Uint8Array(e.data));
        return;
      }
      const m = JSON.parse(e.data);
      if (m.type === 'ready') {
        phase = 'open';
        opened = true;
        current = m.container;
        sock.send(JSON.stringify({ type: 'resize', cols: term.cols, rows: term.rows }));
        if (visible) term.focus();
      } else if (m.type === 'end') {
        ended(m.message);
      }
    };
    sock.onclose = () => {
      if (ws === sock) ended('The connection was lost.');
    };
  }

  function ended(msg) {
    disconnect();
    phase = 'ended';
    message = msg ? msg[0].toUpperCase() + msg.slice(1) + (/[.!?]$/.test(msg) ? '' : '.') : '';
  }

  function disconnect() {
    const old = ws;
    ws = null;
    old?.close();
  }

  // Which running copy, when there is more than one.
  const label = (c) => `Copy ${c.slot || 1}, started ${new Date(c.startedAt * 1000).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' })}`;

  $effect(() => {
    ui.theme;
    // After the theme attribute has changed.
    tick().then(() => term && (term.options.theme = theme()));
  });

  // Coming back to the tab: the size may have changed while hidden.
  $effect(() => {
    if (visible && phase === 'open')
      tick().then(() => {
        fit?.fit();
        term?.focus();
      });
  });

  onMount(() => {
    connect();
    const ro = new ResizeObserver(() => {
      if (host?.clientWidth && host.clientHeight) fit?.fit();
    });
    ro.observe(host);
    return () => {
      attempt++;
      ro.disconnect();
      disconnect();
      term?.dispose();
    };
  });
</script>

<div class="terminal" hidden={!visible}>
  <div class="bar">
    <span class="state" role="status">
      <span class="dot" class:running={phase === 'open'} class:deploying={phase === 'connecting' || phase === 'loading'}></span>
      {#if phase === 'open'}Connected{#if root && ui.advanced}&nbsp;as root{/if}{:else if phase === 'connecting' || phase === 'loading'}Connecting…{:else}Not connected{/if}
    </span>
    {#if containers.length > 1}
      <label class="opt">
        <span>Container</span>
        <select bind:value={picked} onchange={connect}>
          <option value="">{current && !picked ? label(current) : 'First running copy'}</option>
          {#each containers.filter((c) => picked || c.task !== current?.task) as c (c.task)}<option value={c.task}>{label(c)}</option>{/each}
        </select>
      </label>
    {/if}
    {#if ui.advanced}
      <label class="opt">
        <span>Shell</span>
        <select bind:value={shell} onchange={connect}>
          <option value="auto">Automatic</option>
          <option value="bash">bash</option>
          <option value="sh">sh</option>
        </select>
      </label>
      <label class="check" title="Open as root instead of the user the image runs as"><input type="checkbox" bind:checked={root} onchange={connect} /> As root</label>
    {/if}
    <span class="grow"></span>
    {#if hasSelection}<button class="btn small" onclick={copy}><Icon name="copy" size={14} /> Copy</button>{/if}
    {#if phase === 'open'}<button class="btn small" onclick={() => ended('Disconnected.')}>Disconnect</button>
    {:else if phase === 'ended'}<button class="btn small primary" onclick={connect}><Icon name="refresh" size={14} /> Reconnect</button>{/if}
  </div>

  {#if phase === 'stopped'}
    <div class="empty">
      <Icon name="terminal" size={28} />
      <p>This {isDb ? 'database' : 'app'} isn't running, so there is no container to open. Start or deploy it, then try again.</p>
      <button class="btn" onclick={connect}>Try again</button>
    </div>
  {:else if message}
    <p class="notice" role="alert">{message}</p>
  {/if}

  <div class="screen" class:off={phase !== 'open'} hidden={phase === 'stopped' || (phase === 'ended' && !opened)}><div class="host" bind:this={host}></div></div>

  {#if phase === 'open'}
    <div class="keys" aria-label="Terminal keys">
      <button onclick={() => key('\x1b')}>Esc</button>
      <button onclick={() => key('\t')}>Tab</button>
      <button class:active={ctrl} aria-pressed={ctrl} onclick={() => { ctrl = !ctrl; term.focus(); }}>Ctrl</button>
      <button onclick={() => key('\x03')}>^C</button>
      <button aria-label="Left" onclick={() => key('\x1b[D')}>←</button>
      <button aria-label="Up" onclick={() => key('\x1b[A')}>↑</button>
      <button aria-label="Down" onclick={() => key('\x1b[B')}>↓</button>
      <button aria-label="Right" onclick={() => key('\x1b[C')}>→</button>
    </div>
  {/if}

  {#if phase !== 'stopped' && (phase !== 'ended' || opened)}
  <small class="faint">
    {#if isDb}
      Commands here can change or delete this database's data.{#if canQuery}{' '}To only look at data, use the <a href="#/p/{pid}/a/{aid}/query">Query</a> tab.{/if}
    {:else}
      You are inside the running container. Files you change outside its volumes are lost at the next deploy or restart.
    {/if}
    Closes when you leave this {isDb ? 'database' : 'app'}, or after {idleMinutes} quiet minutes.
  </small>
  {/if}
</div>

<style>
  .terminal {
    flex: 1;
    min-height: 0;
    display: flex;
    flex-direction: column;
    gap: var(--sp-space-3);
  }
  .terminal[hidden],
  .screen[hidden] {
    display: none;
  }
  .bar {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    gap: var(--sp-space-2) var(--sp-space-4);
    min-height: 34px;
    font-size: var(--sp-text-sm);
  }
  .state,
  .opt,
  .check {
    display: inline-flex;
    align-items: center;
    gap: var(--sp-space-2);
    white-space: nowrap;
  }
  .state {
    gap: var(--sp-space-2);
    font-weight: var(--sp-weight-medium);
  }
  .opt span {
    color: var(--sp-text-muted);
  }
  .opt select {
    width: auto;
    padding-block: var(--sp-space-1);
  }
  .grow {
    flex: 1;
  }
  .notice {
    margin: 0;
    overflow-wrap: anywhere;
  }
  .screen {
    flex: 1;
    min-height: 260px;
    position: relative;
    border: 1px solid var(--sp-border);
    border-radius: var(--sp-radius-lg);
    background: var(--sp-bg-code);
  }
  .screen:focus-within {
    border-color: var(--sp-accent);
  }
  .screen.off .host {
    opacity: 0.55;
  }
  /* The emulator measures this box, so it has no padding of its own, and
     is out of the flow so that its contents can't keep the box large. */
  .host {
    position: absolute;
    inset: var(--sp-space-3);
    overflow: hidden;
  }
  .empty {
    flex: 1;
    display: flex;
    flex-direction: column;
    align-items: center;
    justify-content: center;
    gap: var(--sp-space-3);
    text-align: center;
    color: var(--sp-text-muted);
  }
  .empty p {
    margin: 0;
    max-width: 420px;
  }
  /* Touch keyboards have no Esc, Tab, Ctrl or arrows. */
  .keys {
    display: none;
    gap: var(--sp-space-1);
    overflow-x: auto;
  }
  @media (pointer: coarse) {
    .keys {
      display: flex;
    }
  }
  .keys button {
    flex: 1 0 auto;
    min-width: 40px;
    height: 36px;
    border: 1px solid var(--sp-border);
    border-radius: var(--sp-radius-md);
    background: var(--sp-bg-elevated);
    color: var(--sp-text);
    font: inherit;
    font-size: var(--sp-text-sm);
  }
  .keys button.active {
    background: var(--sp-accent);
    color: var(--sp-accent-contrast);
  }
</style>
