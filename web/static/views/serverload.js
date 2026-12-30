// SPDX-License-Identifier: AGPL-3.0-or-later
// The load of a server as bars (PLAN.md 3.13.9). A sample is [time, cpu ‰, memory ‰, received, sent, read, written].
import { t } from '../i18n.js';
import { h, clear, fmt } from '../ui.js';
import { get } from '../api.js';
import { chartElement, drawBars, clockFmt } from '../charts.js';
import { seg } from './dashboard.js';

const RANGES = [['60', '1 h'], ['360', '6 h'], ['1440', '24 h']];
const bytesPerSec = (v) => `${fmt.bytes(v)}/s`;
const percent = (v) => `${Math.round(v)} %`;
const METRICS = {
  use: { label: 'Load', a: ['Processor', 1], b: ['Memory', 2], fmt: percent, scale: 0.1, yMax: 100 },
  net: { label: 'Network', a: ['Received', 3], b: ['Sent', 4], fmt: fmt.rate, scale: 1, yMin: 1000 },
  disk: { label: 'Disks', a: ['Reads', 5], b: ['Writes', 6], fmt: bytesPerSec, scale: 1, yMin: 1000 },
};

export function meter(share) {
  const bar = h('span');
  bar.style.width = `${Math.round(Math.min(1, Math.max(0, share)) * 100)}%`;
  return h('div', { class: `meter ${share > 0.95 ? 'crit' : share > 0.85 ? 'warn' : ''}` }, bar);
}

// loadPanels keeps one panel per server, so that the choice of time and values survives when the page is drawn again.
export function loadPanels() {
  const panels = new Map();
  let history = {};
  let at = 0;

  function panel(id) {
    let metric = 'use';
    let range = '60';
    let live = [];
    const now = h('div', { class: 'load-now' });
    let detail = [];
    const graphs = [0, 1].map(() => {
      const label = h('span');
      const value = h('span', { class: 'num' });
      const chart = chartElement(120);
      return { label, value, chart, el: h('div', { class: 'graph' }, h('div', { class: 'graph-head' }, label, value), chart) };
    });
    const el = h('div', { class: 'load mt' }, now,
      h('div', { class: 'row load-head' }, seg(Object.entries(METRICS).map(([k, m]) => [k, m.label]), metric, (v) => { metric = v; draw(); }),
        h('div', { class: 'spacer' }), seg(RANGES, range, (v) => { range = v; draw(); })),
      graphs.map((g) => g.el));

    function draw() {
      if (!el.isConnected) return;
      const m = METRICS[metric];
      const t1 = Math.max(Math.floor(Date.now() / 1000), live.at(-1)?.[0] || 0);
      const t0 = t1 - range * 60;
      const known = history[id] || [];
      const last = known.at(-1)?.[0] || 0;
      const list = [...known, ...live.filter((s) => s[0] > last)].filter((s) => s[0] >= t0);
      const current = live.at(-1);
      [m.a, m.b].forEach(([label, i], k) => {
        const g = graphs[k];
        g.label.textContent = t(label);
        g.value.textContent = !current ? '' : metric === 'use' && detail[k] ? detail[k] : m.fmt(current[i] * m.scale);
        drawBars(g.chart, list.map((s) => [s[0], s[i] * m.scale]), { t0, t1, yMax: m.yMax, yMin: m.yMin, yFmt: m.fmt, tFmt: clockFmt });
      });
    }

    return {
      el,
      draw,
      update(s) {
        const x = s.report.health;
        const n = s.online && x.now;
        if (n && n[0] !== live.at(-1)?.[0]) live = [...live, n].slice(-720);
        if (!s.online) live = [];
        // A server with an older version only reports the average number of waiting programs
        const cpu = n ? n[1] / 1000 : Math.min(1, x.load / Math.max(1, x.cpus));
        const mem = x.mem_total > 0 ? 1 - x.mem_free / x.mem_total : 0;
        detail = [`${percent(cpu * 100)} · ${fmt.num(x.load)} / ${x.cpus} CPUs`, x.mem_total > 0 && `${percent(mem * 100)} · ${fmt.bytes(x.mem_total - x.mem_free)} / ${fmt.bytes(x.mem_total)}`];
        clear(now).append(...(!s.online ? [] : [
          bar('Processor', cpu, `${percent(cpu * 100)}`, `${fmt.num(x.load)} / ${x.cpus} CPUs`),
          x.mem_total > 0 && bar('Memory', mem, percent(100 * mem), `${fmt.bytes(x.mem_total - x.mem_free)} / ${fmt.bytes(x.mem_total)}`),
        ].filter(Boolean)));
      },
      get useful() { return live.length > 0 || (history[id] || []).length > 1; },
    };
  }

  return {
    // Every minute there is one more point
    async load() {
      if (Date.now() - at < 60e3) return;
      at = Date.now();
      try { history = await get('/api/servers/load'); } catch { at = 0; return; }
      for (const p of panels.values()) p.draw();
    },
    of(s) {
      if (!panels.has(s.id)) panels.set(s.id, panel(s.id));
      const p = panels.get(s.id);
      p.update(s);
      if (!p.useful && !s.online) return null;
      p.el.classList.toggle('no-history', !p.useful);
      requestAnimationFrame(p.draw); // the width is only known on the page
      return p.el;
    },
  };
}

function bar(label, share, value, detail) {
  return h('div', null,
    h('div', { class: 'row' }, h('span', { class: 'muted spacer' }, label), h('strong', null, value)), meter(share),
    h('div', { class: 'muted small mt-s' }, detail));
}
