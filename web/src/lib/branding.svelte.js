// The server's display name and top strip (Settings → General). Shown in
// the browser tab, the panel and a coloured strip on every page, so people
// with several servers can tell them apart.
import { api } from './api.js';

export const PRESETS = ['red', 'orange', 'yellow', 'green', 'blue', 'purple', 'gray'];
export const PRESET_LABELS = { red: 'Red', orange: 'Orange', yellow: 'Yellow', green: 'Green', blue: 'Blue', purple: 'Purple', gray: 'Gray' };

export const brand = $state({ name: '', color: '', text: '', signIn: false });

export function setBrand(b) {
  brand.name = b?.name || '';
  brand.color = b?.color || '';
  brand.text = b?.text || '';
  brand.signIn = !!b?.signIn;
  applyBrand();
}

export async function loadBrand() {
  try {
    setBrand(await api.get('/branding'));
  } catch {
    /* keep what we have */
  }
}

const isHex = (c) => /^#[0-9a-f]{6}$/i.test(c || '');

// Black or white text, whichever reads better on a custom colour.
export function textOn(hex) {
  const lin = (i) => {
    const v = parseInt(hex.slice(i, i + 2), 16) / 255;
    return v <= 0.03928 ? v / 12.92 : ((v + 0.055) / 1.055) ** 2.4;
  };
  const l = 0.2126 * lin(1) + 0.7152 * lin(3) + 0.0722 * lin(5);
  return (1.05 / (l + 0.05)) >= ((l + 0.05) / 0.05) ? '#ffffff' : '#111111';
}

// CSS colours for a strip colour: presets come from theme tokens.
export function stripColors(color) {
  if (isHex(color)) return { bg: color, fg: textOn(color) };
  if (PRESETS.includes(color)) return { bg: `var(--sp-strip-${color})`, fg: `var(--sp-strip-${color}-text)` };
  return null;
}

function tokenValue(color) {
  if (isHex(color)) return color;
  if (!PRESETS.includes(color)) return '';
  return getComputedStyle(document.documentElement).getPropertyValue(`--sp-strip-${color}`).trim();
}

let defaultIcon = '';

// Tab title and favicon: the name goes first so it survives a narrow tab,
// and the icon takes the strip's colour.
export function applyBrand(show = true) {
  const name = show ? brand.name : '';
  document.title = name ? `${name} · SimplePanel` : 'SimplePanel';
  const link = document.querySelector('link[rel="icon"]');
  if (!link) return;
  if (!defaultIcon) defaultIcon = link.getAttribute('href');
  const fill = show ? tokenValue(brand.color) : '';
  if (!fill || !isHex(fill)) {
    link.setAttribute('href', defaultIcon);
    return;
  }
  const svg = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 32 32"><rect width="32" height="32" rx="8" fill="${fill}"/><path d="M9 11h14M9 16h14M9 21h9" stroke="${textOn(fill)}" stroke-width="2.5" stroke-linecap="round"/></svg>`;
  link.setAttribute('href', 'data:image/svg+xml,' + encodeURIComponent(svg));
}
