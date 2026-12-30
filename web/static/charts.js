// SPDX-License-Identifier: AGPL-3.0-or-later
import { t as tr, locale } from './i18n.js';
// Simple SVG charts with lines or bars. Time axis in Unix seconds, the width adapts to the element.

const NS = 'http://www.w3.org/2000/svg';

function el(tag, attrs = {}, text) {
  const e = document.createElementNS(NS, tag);
  for (const [k, v] of Object.entries(attrs)) e.setAttribute(k, v);
  if (text != null) e.textContent = text;
  return e;
}

export function chartElement(height = 190) {
  const svg = el('svg', { class: 'chart', viewBox: `0 0 600 ${height}` });
  svg.dataset.h = height;
  return svg;
}

export function niceMax(v, min = 1) {
  if (!(v > 0)) return min;
  const exp = Math.pow(10, Math.floor(Math.log10(v)));
  for (const m of [1, 2, 2.5, 5, 10]) if (m * exp >= v) return Math.max(min, m * exp);
  return Math.max(min, 10 * exp);
}

// frame draws the scale: three lines, their values in a column on the right, times below.
function frame(svg, yMax, opts, ticks) {
  while (svg.firstChild) svg.removeChild(svg.firstChild);
  const H = +svg.dataset.h || 190;
  const W = Math.max(240, Math.round(svg.clientWidth || 600));
  svg.setAttribute('viewBox', `0 0 ${W} ${H}`);
  const padT = 8, padB = 22;
  const { t0, t1 } = opts;
  const labels = [yMax, yMax / 2, 0].map((v) => (opts.yFmt ? opts.yFmt(v) : String(v)));
  const right = W - Math.max(...labels.map((l) => l.length)) * 6.2 - 12;
  const x = (t) => (right * (t - t0)) / Math.max(1, t1 - t0);
  const y = (v) => padT + (H - padT - padB) * (1 - Math.min(v, yMax) / yMax);
  labels.forEach((l, i) => {
    const yy = Math.round(y(yMax * (1 - i / 2))) + 0.5;
    svg.append(el('line', { x1: 0, x2: right, y1: yy, y2: yy, class: 'grid-line' }), el('text', { x: W, y: yy + 3.5, 'text-anchor': 'end' }, l));
  });
  for (const [at, anchor] of ticks) svg.append(el('text', { x: x(at), y: H - 4, 'text-anchor': anchor }, tr(opts.tFmt(at))));
  return { x, y, right, padT, H, bottom: H - padB };
}

/**
 * Bars for one series: points [[t, v], …], averaged per bar. opts: { t0, t1, yMax, yMin, yFmt(v), tFmt(t) }
 * Periods without values stay empty.
 */
export function drawBars(svg, points, opts) {
  const { t0, t1 } = opts;
  // At least two values per bar, otherwise uneven intervals would leave gaps
  const step0 = points.length > 1 ? (points.at(-1)[0] - points[0][0]) / (points.length - 1) : 60;
  const n = Math.max(24, Math.floor(Math.min(60, (svg.clientWidth || 600) / 12, (t1 - t0) / (2 * step0))));
  const sums = Array.from({ length: n }, () => [0, 0]);
  for (const [t, v] of points) {
    const i = Math.min(n - 1, Math.floor((n * (t - t0)) / (t1 - t0)));
    if (v == null || i < 0) continue;
    sums[i][0] += v;
    sums[i][1]++;
  }
  const values = sums.map(([sum, count]) => (count ? sum / count : null));
  const yMax = opts.yMax ?? niceMax(Math.max(0, ...values) * 1.1, opts.yMin ?? 1);
  const f = frame(svg, yMax, opts, [0, 1, 2, 3].map((k) => [t0 + ((t1 - t0) * k) / 4, 'start']));
  const step = f.right / n;
  const w = Math.max(2, Math.min(8, step * 0.58));
  values.forEach((v, i) => {
    if (v == null) return;
    const h = Math.max(2, f.bottom - f.y(v));
    svg.append(el('rect', { x: (i * step + (step - w) / 2).toFixed(1), y: (f.bottom - h).toFixed(1), width: w.toFixed(1), height: h.toFixed(1), rx: Math.min(w, h) / 2, class: 'bar' }));
  });
}

/**
 * series: [{ points: [[t, v], …], cls: 'rx-line', area: 'rx-area' }]
 * opts: { t0, t1, yMax, yFmt(v), tFmt(t), gaps: [[t0,t1],…] (marked, e.g. outages), gapSec }
 * Missing values (null) interrupt the line.
 */
export function drawLines(svg, series, opts) {
  const { t0, t1 } = opts;
  const all = series.flatMap((s) => s.points.map((p) => p[1]).filter((v) => v != null));
  const yMax = opts.yMax ?? niceMax(Math.max(0, ...all) * 1.1, opts.yMin ?? 1);
  const { x, y, padT, bottom } = frame(svg, yMax, opts, [[t0, 'start'], [t1, 'end']]);
  for (const [a, b] of opts.gaps || []) {
    svg.appendChild(el('rect', { x: x(a), y: padT, width: Math.max(2, x(b) - x(a)), height: bottom - padT, class: 'gap' }));
  }
  const gapSec = opts.gapSec || Infinity;
  for (const s of series) {
    // Split the line into pieces: at null or time gaps larger than gapSec
    const segs = [];
    let cur = [];
    let lastT = null;
    for (const [t, v] of s.points) {
      if (v == null || (lastT != null && t - lastT > gapSec)) {
        if (cur.length) segs.push(cur);
        cur = [];
      }
      if (v != null) cur.push([t, v]);
      lastT = t;
    }
    if (cur.length) segs.push(cur);
    for (const seg of segs) {
      const d = seg.map(([t, v], i) => `${i ? 'L' : 'M'}${x(t).toFixed(1)},${y(v).toFixed(1)}`).join('');
      if (s.area && seg.length > 1) {
        svg.appendChild(el('path', { d: `${d}L${x(seg[seg.length - 1][0]).toFixed(1)},${y(0)}L${x(seg[0][0]).toFixed(1)},${y(0)}Z`, class: s.area }));
      }
      svg.appendChild(el('path', { d: seg.length > 1 ? d : `${d}l0.1,0`, class: s.cls }));
    }
  }
}

export function clockFmt(t) {
  return new Intl.DateTimeFormat(locale(), { hour: '2-digit', minute: '2-digit' }).format(new Date(t * 1000));
}
