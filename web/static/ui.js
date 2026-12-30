// SPDX-License-Identifier: AGPL-3.0-or-later
// Small UI library. All content is created through h(), text always as text nodes:
// device names and log lines come from the network and must never be interpreted as HTML.

import { t, locale } from './i18n.js';

const TEXT_ATTRS = new Set(['title', 'placeholder', 'aria-label', 'alt']);

export function h(tag, attrs, ...children) {
  const el = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v == null || v === false) continue;
    if (k === 'class') el.className = v;
    // style only as an object (CSSOM): style attributes would be blocked by the CSP
    else if (k === 'style') Object.assign(el.style, v);
    else if (k.startsWith('on') && typeof v === 'function') el.addEventListener(k.slice(2), v);
    else if (k === 'value') el.value = v;
    else if (k === 'checked') el.checked = !!v;
    else if (TEXT_ATTRS.has(k)) el.setAttribute(k, t(String(v)));
    else el.setAttribute(k, v === true ? '' : String(v));
  }
  append(el, children);
  return el;
}

function append(el, children) {
  for (const c of children) {
    // "" and false mean "nothing"; 0 as a number is shown deliberately (counters)
    if (c == null || c === false || c === '') continue;
    if (Array.isArray(c)) append(el, c);
    else if (c instanceof Node) el.appendChild(c);
    else el.appendChild(document.createTextNode(t(String(c))));
  }
}

// every calls fn regularly, but not while the tab is in the background; on returning
// once immediately. Returns the cleanup function for the view.
export function every(ms, fn) {
  const id = setInterval(() => { if (!document.hidden) fn(); }, ms);
  const onVis = () => { if (!document.hidden) fn(); };
  document.addEventListener('visibilitychange', onVis);
  return () => { clearInterval(id); document.removeEventListener('visibilitychange', onVis); };
}

export function clear(el) { while (el.firstChild) el.removeChild(el.firstChild); return el; }

// --- Icons (paths in the Lucide style, 24 grid) --------------------------------------
const ICONS = {
  wifi: 'M2 8.5a15 15 0 0 1 20 0M5 12a10.5 10.5 0 0 1 14 0M8.5 15.5a5.5 5.5 0 0 1 7 0M12 19h.01',
  dashboard: 'M3 13h8V3H3zM13 21h8V11h-8zM3 21h8v-6H3zM13 3v6h8V3z',
  devices: 'M4 6h16v10H4zM2 20h20M9 16v4M15 16v4',
  dns: 'M12 2a10 10 0 1 0 0 20 10 10 0 0 0 0-20zM2 12h20M12 2a15 15 0 0 1 0 20M12 2a15 15 0 0 0 0 20',
  shield: 'M12 2l8 4v6c0 5-3.5 8.5-8 10-4.5-1.5-8-5-8-10V6z',
  services: 'M4 4h16v6H4zM4 14h16v6H4zM8 7h.01M8 17h.01',
  container: 'M21 8l-9-5-9 5v8l9 5 9-5zM3 8l9 5 9-5M12 13v8',
  system: 'M12 15a3 3 0 1 0 0-6 3 3 0 0 0 0 6zM19.4 15a1.7 1.7 0 0 0 .3 1.8l.1.1a2 2 0 1 1-2.8 2.8l-.1-.1a1.7 1.7 0 0 0-1.8-.3 1.7 1.7 0 0 0-1 1.5V21a2 2 0 1 1-4 0v-.1a1.7 1.7 0 0 0-1.1-1.5 1.7 1.7 0 0 0-1.8.3l-.1.1a2 2 0 1 1-2.8-2.8l.1-.1a1.7 1.7 0 0 0 .3-1.8 1.7 1.7 0 0 0-1.5-1H3a2 2 0 1 1 0-4h.1a1.7 1.7 0 0 0 1.5-1.1 1.7 1.7 0 0 0-.3-1.8l-.1-.1a2 2 0 1 1 2.8-2.8l.1.1a1.7 1.7 0 0 0 1.8.3H9a1.7 1.7 0 0 0 1-1.5V3a2 2 0 1 1 4 0v.1a1.7 1.7 0 0 0 1 1.5 1.7 1.7 0 0 0 1.8-.3l.1-.1a2 2 0 1 1 2.8 2.8l-.1.1a1.7 1.7 0 0 0-.3 1.8V9a1.7 1.7 0 0 0 1.5 1H21a2 2 0 1 1 0 4h-.1a1.7 1.7 0 0 0-1.5 1z',
  tools: 'M14.7 6.3a4 4 0 0 0-5.4 5.4L3 18l3 3 6.3-6.3a4 4 0 0 0 5.4-5.4l-2.5 2.5-2.4-.6-.6-2.4z',
  settings: 'M4 21v-7M4 10V3M12 21v-9M12 8V3M20 21v-5M20 12V3M1 14h6M9 8h6M17 16h6',
  logout: 'M9 21H5a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h4M16 17l5-5-5-5M21 12H9',
  sun: 'M12 17a5 5 0 1 0 0-10 5 5 0 0 0 0 10zM12 1v2M12 21v2M4.2 4.2l1.4 1.4M18.4 18.4l1.4 1.4M1 12h2M21 12h2M4.2 19.8l1.4-1.4M18.4 5.6l1.4-1.4',
  moon: 'M21 12.8A9 9 0 1 1 11.2 3a7 7 0 0 0 9.8 9.8z',
  menu: 'M3 6h18M3 12h18M3 18h18',
  router: 'M3 14h18v6H3zM7 17h.01M11 17h.01M8.5 10.5a5 5 0 0 1 7 0M6 8a8.5 8.5 0 0 1 12 0M12 14v-1',
  cpu: 'M6 6h12v12H6zM9 9h6v6H9zM9 2v4M15 2v4M9 18v4M15 18v4M2 9h4M2 15h4M18 9h4M18 15h4',
  memory: 'M3 7h18v10H3zM7 7v10M11 7v10M15 7v10M19 7v10',
  thermo: 'M14 14.8V4a2 2 0 1 0-4 0v10.8a4 4 0 1 0 4 0z',
  clock: 'M12 22a10 10 0 1 0 0-20 10 10 0 0 0 0 20zM12 6v6l4 2',
  globe: 'M12 2a10 10 0 1 0 0 20 10 10 0 0 0 0-20zM2 12h20M12 2a15 15 0 0 1 0 20M12 2a15 15 0 0 0 0 20',
  home: 'M3 10l9-7 9 7v10a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2zM9 22V12h6v10',
  activity: 'M22 12h-4l-3 9L9 3l-3 9H2',
  check: 'M20 6L9 17l-5-5',
  alert: 'M10.3 3.9L1.8 18a2 2 0 0 0 1.7 3h17a2 2 0 0 0 1.7-3L13.7 3.9a2 2 0 0 0-3.4 0zM12 9v4M12 17h.01',
  info: 'M12 22a10 10 0 1 0 0-20 10 10 0 0 0 0 20zM12 16v-4M12 8h.01',
  plus: 'M12 5v14M5 12h14',
  edit: 'M12 20h9M16.5 3.5a2.1 2.1 0 0 1 3 3L7 19l-4 1 1-4z',
  trash: 'M3 6h18M8 6V4h8v2M19 6l-1 14H6L5 6',
  refresh: 'M23 4v6h-6M1 20v-6h6M3.5 9a9 9 0 0 1 14.9-3.4L23 10M1 14l4.6 4.4A9 9 0 0 0 20.5 15',
  list: 'M8 6h13M8 12h13M8 18h13M3 6h.01M3 12h.01M3 18h.01',
  play: 'M5 3l14 9-14 9z',
  stop: 'M5 5h14v14H5z',
  terminal: 'M4 17l6-5-6-5M12 19h8',
  power: 'M18.4 6.6a9 9 0 1 1-12.8 0M12 2v10',
  lock: 'M5 11h14v10H5zM8 11V7a4 4 0 0 1 8 0v4',
  search: 'M11 19a8 8 0 1 0 0-16 8 8 0 0 0 0 16zM21 21l-4.3-4.3',
  file: 'M14 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V8zM14 2v6h6',
  arrowRight: 'M5 12h14M12 5l7 7-7 7',
  pin: 'M12 22s7-7.5 7-12a7 7 0 1 0-14 0c0 4.5 7 12 7 12zM12 12.5a2.5 2.5 0 1 0 0-5 2.5 2.5 0 0 0 0 5z',
  folder: 'M3 6a2 2 0 0 1 2-2h4l2 2h8a2 2 0 0 1 2 2v10a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2z',
  download: 'M21 15v4a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2v-4M7 10l5 5 5-5M12 15V3',
  drive: 'M22 12H2M5.5 5h13l3.5 7v6a2 2 0 0 1-2 2H4a2 2 0 0 1-2-2v-6zM6 16h.01M10 16h.01',
};

// Filled glyphs on the same grid, for the navigation
const GLYPHS = {
  grid: 'M5 3h4a2 2 0 0 1 2 2v4a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2zM15 3h4a2 2 0 0 1 2 2v4a2 2 0 0 1-2 2h-4a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2zM5 13h4a2 2 0 0 1 2 2v4a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2v-4a2 2 0 0 1 2-2zM15 13h4a2 2 0 0 1 2 2v4a2 2 0 0 1-2 2h-4a2 2 0 0 1-2-2v-4a2 2 0 0 1 2-2z',
  house: 'M12 2.8l9.5 8.2-1.5 1.7-1-.9V19a2 2 0 0 1-2 2h-3v-6h-4v6H7a2 2 0 0 1-2-2v-7.2l-1 .9L2.5 11z',
  globe: 'M12 3a9 9 0 1 0 0 18 9 9 0 0 0 0-18zm-1 2.3V11H8.1c.2-2.7 1.3-4.9 2.9-5.7zM11 13v5.7c-1.6-.8-2.7-3-2.9-5.7zm2 5.7V13h2.9c-.2 2.7-1.3 4.9-2.9 5.7zM13 11V5.3c1.6.8 2.7 3 2.9 5.7zM7.4 6.7C6.7 7.9 6.2 9.4 6.1 11h-1c.3-1.7 1.1-3.2 2.3-4.3zM5.1 13h1c.1 1.6.6 3.1 1.3 4.3A7 7 0 0 1 5.1 13zm11.5 4.3c.7-1.2 1.2-2.7 1.3-4.3h1a7 7 0 0 1-2.3 4.3zM17.9 11c-.1-1.6-.6-3.1-1.3-4.3 1.2 1.1 2 2.6 2.3 4.3z',
  waves: 'M12 5C8 5 4.4 6.6 1.8 9.2l2 2a11.6 11.6 0 0 1 16.4 0l2-2A14.4 14.4 0 0 0 12 5zm0 5c-2.6 0-5 1-6.7 2.7l2 2a6.7 6.7 0 0 1 9.4 0l2-2A9.5 9.5 0 0 0 12 10zm0 5c-1.2 0-2.4.5-3.2 1.3L12 19.5l3.2-3.2A4.5 4.5 0 0 0 12 15z',
  station: 'M4 15h16a2 2 0 0 1 2 2v2a2 2 0 0 1-2 2H4a2 2 0 0 1-2-2v-2a2 2 0 0 1 2-2zM5 17v2h2.5v-2zM12 3a10.5 10.5 0 0 0-7.4 3.1l1.7 1.7a8.1 8.1 0 0 1 11.4 0l1.7-1.7A10.5 10.5 0 0 0 12 3zm0 5a5.5 5.5 0 0 0-3.9 1.6L12 13.5l3.9-3.9A5.5 5.5 0 0 0 12 8z',
  screen: 'M4 4h16a2 2 0 0 1 2 2v9a2 2 0 0 1-2 2h-6v2h3v1.5H7V19h3v-2H4a2 2 0 0 1-2-2V6a2 2 0 0 1 2-2z',
  bars: 'M4.5 13h2A1.5 1.5 0 0 1 8 14.5v5A1.5 1.5 0 0 1 6.5 21h-2A1.5 1.5 0 0 1 3 19.5v-5A1.5 1.5 0 0 1 4.5 13zM11 8h2a1.5 1.5 0 0 1 1.5 1.5v10A1.5 1.5 0 0 1 13 21h-2a1.5 1.5 0 0 1-1.5-1.5v-10A1.5 1.5 0 0 1 11 8zM17.5 3h2A1.5 1.5 0 0 1 21 4.5v15a1.5 1.5 0 0 1-1.5 1.5h-2a1.5 1.5 0 0 1-1.5-1.5v-15A1.5 1.5 0 0 1 17.5 3z',
  tag: 'M3 5a2 2 0 0 1 2-2h6.7a2 2 0 0 1 1.4.6l7.3 7.3a2 2 0 0 1 0 2.8l-6.7 6.7a2 2 0 0 1-2.8 0l-7.3-7.3a2 2 0 0 1-.6-1.4zM7.8 6a1.8 1.8 0 1 0 0 3.6 1.8 1.8 0 0 0 0-3.6z',
  guard: 'M12 2.5l8 3v6c0 5-3.3 8.6-8 10-4.7-1.4-8-5-8-10v-6z',
  swap: 'M7 3L2.5 7.5 7 12V9h13V6H7zM17 12v3H4v3h13v3l4.5-4.5z',
  jack: 'M5 4h14a2 2 0 0 1 2 2v12a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V6a2 2 0 0 1 2-2zM7 16.5h10V11h-2.5V8h-5v3H7z',
  sign: 'M11 2h2v2h5.5L21 6.5 18.5 9H13v2h5v5h-5v6h-2v-6H5.5L3 13.5 5.5 11H11V9H6V4h5z',
  unlocked: 'M7 10V7a5 5 0 0 1 9.8-1.4l-2.4.7A2.5 2.5 0 0 0 9.5 7v3H18a2 2 0 0 1 2 2v7a2 2 0 0 1-2 2H6a2 2 0 0 1-2-2v-7a2 2 0 0 1 2-2z',
  switches: 'M7 3.5h10a4 4 0 0 1 0 8H7a4 4 0 0 1 0-8zM17 5.3a2.2 2.2 0 1 0 0 4.4 2.2 2.2 0 0 0 0-4.4zM7 12.5h10a4 4 0 0 1 0 8H7a4 4 0 0 1 0-8zM7 14.3a2.2 2.2 0 1 0 0 4.4 2.2 2.2 0 0 0 0-4.4z',
  cube: 'M12 2.3l8 4.3-8 4.4-8-4.4zM3.2 8.2l8 4.4v9l-8-4.3zm17.6 0v9.1l-8 4.3v-9z',
  layers: 'M12 2.5l9 4.5-9 4.5L3 7zM5 10.7l7 3.5 7-3.5 2 1-9 4.5-9-4.5zM5 15.2l7 3.5 7-3.5 2 1-9 4.5-9-4.5z',
  picture: 'M5 4h14a2 2 0 0 1 2 2v12a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V6a2 2 0 0 1 2-2zM5.5 17h13l-4.5-6-3.5 4.5-2-2.5zM8 7.5a1.5 1.5 0 1 0 0 3 1.5 1.5 0 0 0 0-3z',
  store: 'M12 3c4.4 0 8 1.3 8 3s-3.6 3-8 3-8-1.3-8-3 3.6-3 8-3zM4 8.8c1.7 1.3 4.7 2 8 2s6.3-.7 8-2V18c0 1.7-3.6 3-8 3s-8-1.3-8-3z',
  nodes: 'M9 3h6v6h-2v2h6v4h2v6h-6v-6h2v-2H7v2h2v6H3v-6h2v-4h6V9H9z',
  chip: 'M9 2h2v3h2V2h2v3h2a2 2 0 0 1 2 2v2h3v2h-3v2h3v2h-3v2a2 2 0 0 1-2 2h-2v3h-2v-3h-2v3H9v-3H7a2 2 0 0 1-2-2v-2H2v-2h3v-2H2V9h3V7a2 2 0 0 1 2-2h2zM9 9v6h6V9z',
  directory: 'M4 5h5.5l2 2H20a2 2 0 0 1 2 2v9a2 2 0 0 1-2 2H4a2 2 0 0 1-2-2V7a2 2 0 0 1 2-2z',
  gear: 'M10.3 2h3.4l.5 2.4 1.7.7 2-1.3 2.4 2.4-1.3 2 .7 1.7 2.3.4v3.4l-2.3.5-.7 1.7 1.3 2-2.4 2.4-2-1.3-1.7.7-.5 2.3h-3.4l-.5-2.3-1.7-.7-2 1.3-2.4-2.4 1.3-2-.7-1.7L2 13.7v-3.4l2.3-.4.7-1.7-1.3-2 2.4-2.4 2 1.3 1.7-.7zM12 8a4 4 0 1 0 0 8 4 4 0 0 0 0-8z',
  dial: 'M12 3a9 9 0 1 0 0 18 9 9 0 0 0 0-18zm-1 4h2v4.6l3 1.8-1 1.7-4-2.4z',
  rack: 'M4.5 4h15A1.5 1.5 0 0 1 21 5.5v4a1.5 1.5 0 0 1-1.5 1.5h-15A1.5 1.5 0 0 1 3 9.5v-4A1.5 1.5 0 0 1 4.5 4zm2 2.3v2.4h2.4V6.3zM4.5 13h15a1.5 1.5 0 0 1 1.5 1.5v4a1.5 1.5 0 0 1-1.5 1.5h-15A1.5 1.5 0 0 1 3 18.5v-4A1.5 1.5 0 0 1 4.5 13zm2 2.3v2.4h2.4v-2.4z',
  page: 'M6 3h12a2 2 0 0 1 2 2v14a2 2 0 0 1-2 2H6a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2zM8 7v2h8V7zM8 11v2h8v-2zM8 15v2h5v-2z',
  wrench: 'M14.7 6.3a4 4 0 0 0-5.4 5.4L3 18l3 3 6.3-6.3a4 4 0 0 0 5.4-5.4l-2.5 2.5-2.4-.6-.6-2.4z',
  sliders: 'M4 6h7.2a3 3 0 0 1 5.6 0H20v2h-3.2a3 3 0 0 1-5.6 0H4zM4 16h3.2a3 3 0 0 1 5.6 0H20v2h-7.2a3 3 0 0 1-5.6 0H4z',
  contrast: 'M12 3a9 9 0 1 0 0 18 9 9 0 0 0 0-18zM12 5.5v13a6.5 6.5 0 0 0 0-13z',
  leave: 'M5 3h8a2 2 0 0 1 2 2v3.5h-2.5v-3h-7v13h7v-3H15V19a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2zM17 7.5l5 4.5-5 4.5v-3.2H8.5v-2.6H17z',
};

export function icon(name, cls) {
  const glyph = GLYPHS[name];
  const NS = 'http://www.w3.org/2000/svg';
  const svg = document.createElementNS(NS, 'svg');
  svg.setAttribute('viewBox', '0 0 24 24');
  svg.setAttribute('fill', glyph ? 'currentColor' : 'none');
  svg.setAttribute('stroke', glyph ? 'none' : 'currentColor');
  svg.setAttribute('stroke-width', '1.8');
  svg.setAttribute('stroke-linecap', 'round');
  svg.setAttribute('stroke-linejoin', 'round');
  svg.setAttribute('aria-hidden', 'true');
  if (cls) svg.setAttribute('class', cls);
  const path = document.createElementNS(NS, 'path');
  path.setAttribute('d', glyph || ICONS[name] || ICONS.info);
  if (glyph) path.setAttribute('fill-rule', 'evenodd');
  svg.appendChild(path);
  return svg;
}

// --- Formatting ---------------------------------------------------------------------
const nf1 = { format: (n) => new Intl.NumberFormat(locale(), { maximumFractionDigits: 1 }).format(n) };
const nf0 = { format: (n) => new Intl.NumberFormat(locale(), { maximumFractionDigits: 0 }).format(n) };

export const fmt = {
  bytes(n) {
    const u = ['B', 'KB', 'MB', 'GB', 'TB'];
    let i = 0;
    while (n >= 1024 && i < u.length - 1) { n /= 1024; i++; }
    return `${i ? nf1.format(n) : nf0.format(n)} ${u[i]}`;
  },
  // bytes/s → bits/s, as is usual for line speeds
  rate(bytesPerSec) {
    let n = bytesPerSec * 8;
    const u = ['bit/s', 'kbit/s', 'Mbit/s', 'Gbit/s'];
    let i = 0;
    while (n >= 1000 && i < u.length - 1) { n /= 1000; i++; }
    return `${n >= 100 || i === 0 ? nf0.format(n) : nf1.format(n)} ${u[i]}`;
  },
  duration(s) {
    const d = Math.floor(s / 86400), h = Math.floor(s % 86400 / 3600), m = Math.floor(s % 3600 / 60);
    if (d) return `${d} d ${h} h`;
    if (h) return `${h} h ${m} min`;
    return `${m} min`;
  },
  pct(n) { return `${nf0.format(n)} %`; },
  num(n, digits = 1) { return new Intl.NumberFormat(locale(), { maximumFractionDigits: digits }).format(n); },
  date(iso) {
    if (!iso) return '–';
    return new Intl.DateTimeFormat(locale(), { dateStyle: 'medium', timeStyle: 'short' }).format(new Date(iso));
  },
};

// --- Messages and dialogs ------------------------------------------------------------
let toastBox;
export function toast(msg, kind = 'ok') {
  if (!toastBox) { toastBox = h('div', { class: 'toasts', role: 'status', 'aria-live': 'polite' }); document.body.appendChild(toastBox); }
  const t = h('div', { class: `toast ${kind}` }, icon(kind === 'ok' ? 'check' : kind === 'crit' ? 'alert' : 'info'), h('div', null, msg));
  toastBox.appendChild(t);
  setTimeout(() => t.remove(), kind === 'crit' ? 8000 : 4000);
}

// Confirmation dialog. Returns true if confirmed.
export function confirmDialog({ title, text, confirm = 'Confirm', danger = false, details }) {
  return new Promise((resolve) => {
    const dlg = h('dialog', null,
      h('div', { class: 'dialog-body' }, h('h2', null, title), text && h('p', null, text), details),
      h('div', { class: 'dialog-foot' },
        h('button', { class: 'btn', value: 'cancel', onclick: () => dlg.close('cancel') }, 'Cancel'),
        h('button', { class: `btn ${danger ? 'danger solid' : 'primary'}`, onclick: () => dlg.close('ok') }, confirm)));
    dlg.addEventListener('close', () => { resolve(dlg.returnValue === 'ok'); dlg.remove(); });
    document.body.appendChild(dlg);
    dlg.showModal();
  });
}

// Form dialog: fields = [{name, label, value, hint, placeholder, type, options, required}]
// onSubmit(values) throws on errors; the message appears in the dialog.
export function formDialog({ title, text, fields, submit = 'Save', onSubmit, wide }) {
  return new Promise((resolve) => {
    const err = h('div', { class: 'form-error hidden' });
    const inputs = {};
    const body = fields.map((f) => {
      if (f.type === 'section') return h('h3', { class: 'sub form-section' }, f.label);
      if (f.type === 'element') return f.element;
      if (f.type === 'custom') return h('div', { class: 'field' }, h('label', null, f.label), f.element);
      let input;
      if (f.type === 'select') {
        input = h('select', { class: 'input', name: f.name }, f.options.map((o) => h('option', { value: o.value, selected: o.value === f.value }, o.label)));
      } else if (f.type === 'textarea') {
        input = h('textarea', { class: 'input', name: f.name, rows: f.rows || 3, placeholder: f.placeholder, spellcheck: 'false' }, f.value ?? '');
      } else if (f.type === 'checkbox') {
        input = h('input', { type: 'checkbox', name: f.name, checked: f.value });
      } else {
        input = h('input', { class: 'input', name: f.name, value: f.value ?? '', placeholder: f.placeholder, type: f.type || 'text', autocomplete: 'off', spellcheck: 'false', required: f.required });
      }
      inputs[f.name] = input;
      return h('div', { class: 'field' }, h('label', null, f.label), input, f.hint && h('div', { class: 'hint' }, f.hint));
    });
    const save = h('button', { class: 'btn primary', type: 'submit' }, submit);
    const form = h('form', { method: 'dialog' },
      h('div', { class: 'dialog-body' }, h('h2', null, title), text && h('p', null, text), h('div', { class: 'form-fields' }, err, body)),
      h('div', { class: 'dialog-foot' }, h('button', { class: 'btn', type: 'button', onclick: () => dlg.close() }, 'Cancel'), save));
    const dlg = h('dialog', { class: wide ? 'wide' : null }, form);
    form.addEventListener('submit', async (e) => {
      e.preventDefault();
      const values = {};
      for (const [k, el] of Object.entries(inputs)) values[k] = el.type === 'checkbox' ? el.checked : el.value.trim();
      save.disabled = true;
      err.classList.add('hidden');
      try {
        const res = await onSubmit(values);
        dlg.close();
        resolve(res ?? true);
      } catch (ex) {
        err.textContent = t(ex.message);
        err.classList.remove('hidden');
      } finally {
        save.disabled = false;
      }
    });
    dlg.addEventListener('close', () => { dlg.remove(); resolve(false); });
    document.body.appendChild(dlg);
    dlg.showModal();
    Object.values(inputs)[0]?.focus();
  });
}

// Log viewer: load() returns the text, "Reload" calls it again.
export function logDialog(title, load) {
  const pre = h('pre', { class: 'code log' }, 'Loading …');
  const refresh = async () => {
    pre.textContent = t('Loading …');
    try { pre.textContent = (await load()) || t('(no entries)'); } catch (e) { pre.textContent = t(e.message); }
    pre.scrollTop = pre.scrollHeight;
  };
  const dlg = h('dialog', { class: 'wide' },
    h('div', { class: 'dialog-body' }, h('h2', null, title), pre),
    h('div', { class: 'dialog-foot' },
      h('button', { class: 'btn', onclick: refresh }, icon('refresh'), 'Reload'),
      h('button', { class: 'btn primary', onclick: () => dlg.close() }, 'Close')));
  dlg.addEventListener('close', () => dlg.remove());
  document.body.appendChild(dlg);
  dlg.showModal();
  refresh();
}

export function badge(text, kind) { return h('span', { class: `badge ${kind || ''}` }, text); }

export function stateKind(state) {
  if (state === 'active' || state === 'running') return 'ok';
  if (state === 'failed' || state === 'exited' || state === 'dead') return 'crit';
  if (state === 'activating' || state === 'reloading' || state === 'restarting') return 'warn';
  return '';
}

export const STATE_LABEL = {
  active: 'running', inactive: 'stopped', failed: 'failed', activating: 'starting',
  deactivating: 'stopping', reloading: 'reloading', running: 'running', exited: 'stopped',
  created: 'created', paused: 'paused', restarting: 'restarting', dead: 'tot',
};
