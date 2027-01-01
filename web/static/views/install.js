// SPDX-License-Identifier: AGPL-3.0-or-later
// Installing a server over the network (PLAN.md 3.13.5): what the server reports, and the owner's choice of the disk.
import { t } from '../i18n.js';
import { h, clear, icon, toast, badge, fmt, confirmDialog, formDialog } from '../ui.js';
import { get, post } from '../api.js';
import { taskForm } from './tasks.js';

const GIB = 1024 ** 3;
const MIN_ROOT = 32;

export function installSection(changed) {
  const el = h('div', { class: 'install' });
  let job = null;
  let shown = '';
  // The owner's choice survives a redraw
  let pick = { id: '', first: '', second: '', limit: false, size: 100 };

  async function load(force) {
    let now;
    try { now = (await get('/api/netboot')).install; } catch { return; }
    const ended = job?.step !== now?.step;
    job = now;
    const key = JSON.stringify([job && { ...job, seen: stale() }]);
    if (force || key !== shown) { shown = key; draw(); }
    if (ended) changed();
  }

  // Since when nothing was heard from a server that should report
  const stale = () => !!job?.seen && !['done', 'wait'].includes(job.step) && Date.now() - new Date(job.seen) > 15 * 60e3;

  async function act(path, params) {
    try {
      const res = await post(`/api/netboot/${path}`, { id: job.id, ...params });
      if (res.message) toast(res.message);
      await load(true);
    } catch (e) { toast(e.message, 'crit'); }
  }

  const STEP = {
    download: () => `${t('The boot medium is being downloaded')}${job.percent ? ` (${job.percent} %)` : ''}`,
    prepare: () => t('The router is preparing the start over the network.'),
    wait: () => t('The server is starting over the network. This takes a few minutes.'),
    install: () => `${t('Step')} ${job.n} ${t('of')} ${job.total}: ${t(job.text)}`,
    pair: () => t('Ubuntu Server is installed. The server is being connected.'),
  };

  function draw() {
    clear(el);
    if (!job) return;
    const busy = !job.error && job.step !== 'done';
    el.append(h('section', { class: 'card' },
      h('div', { class: 'card-head' }, h('h2', null, job.name || job.hostname || t('New server')),
        job.error ? badge('failed', 'crit') : job.step === 'done' ? badge('installed', 'ok') : job.step === 'disks' && !job.chosen ? badge('waits for you', 'warn') : badge('is being installed', 'warn')),
      job.error ? failed() : job.step === 'done' ? done() : job.step === 'disks' ? (job.chosen ? h('p', null, 'The installation begins.') : disks()) : progress(),
      busy && !job.chosen && h('div', { class: 'row mt end' }, h('button', { class: 'btn', onclick: () => act('cancel') }, 'Cancel'),
        job.step === 'disks' && h('button', { class: 'btn danger', onclick: choose }, icon('download'), 'Erase and install …'))));
  }

  function progress() {
    return [
      h('p', null, STEP[job.step]?.()),
      job.step === 'download' && h('progress', { class: 'wide', max: 100, value: job.percent }),
      job.step === 'install' && h('progress', { class: 'wide', max: job.total || 1, value: Math.max(0, job.n - 1) }),
      job.note && banner('warn', job.note),
      stale() && banner('warn', 'Nothing has been heard from the server for a while. Please look at its screen.'),
      job.step === 'install' && h('p', { class: 'muted small' }, 'The packages come from the internet, this takes 5 to 20 minutes. Please do not switch the server off.'),
    ];
  }

  function failed() {
    const reported = !!job.seen; // it runs and can try again
    return [
      banner('crit', job.error),
      h('div', { class: 'row mt end' },
        h('button', { class: 'btn', onclick: () => act('cancel') }, 'Close'),
        reported && h('button', { class: 'btn primary', onclick: () => act('retry') }, icon('refresh'), 'Try again')),
    ];
  }

  function done() {
    return [
      h('p', null, job.paired ? 'Ubuntu Server is installed and the server is connected. It restarts now and appears below after a few minutes.'
        : 'Ubuntu Server is installed, but the server is not connected yet. Please sign in on it and run: sudo vr-server pair'),
      job.pair_error && banner('warn', job.pair_error),
      banner('warn', 'Please write this password down. It is shown only here, and only until you close this message.'),
      h('dl', { class: 'kv' },
        h('dt', null, 'Server'), h('dd', { class: 'mono' }, job.hostname),
        h('dt', null, 'User name'), h('dd', { class: 'mono' }, job.user),
        h('dt', null, 'Password'), h('dd', null, h('input', { class: 'input mono', readonly: true, value: job.password, onfocus: (e) => e.target.select() }))),
      h('div', { class: 'row mt end' }, h('button', { class: 'btn primary', onclick: async () => {
        if (await confirmDialog({ title: 'Have you written the password down?', text: 'The router does not keep it. Afterwards nobody can look it up any more.', confirm: 'Yes, close' })) act('cancel');
      } }, 'Close')),
    ];
  }

  // Two disks of the same model only differ in name and serial number
  const about = (d) => [d.name, d.serial && `${t('Serial number')} ${d.serial}`, d.content ? `${t('On it now')}: ${t(d.content)}` : t('empty')].filter(Boolean).join(' · ');

  function disks() {
    if (pick.id !== job.id || !job.disks.some((d) => d.name === pick.first)) pick = { id: job.id, first: '', second: '', limit: false, size: 100 };
    const box = h('div');
    const fill = () => {
      const radio = (group, key, value, label, hint) => h('label', { class: 'choice' },
        h('input', { type: 'radio', name: group, checked: pick[key] === value, onchange: () => { pick[key] = value; if (pick.first === pick.second) pick.second = ''; fill(); } }),
        h('div', null, h('div', { class: 'cell-main' }, label), hint && h('div', { class: 'muted small' }, hint)));
      const size = h('input', { class: 'input', type: 'number', min: MIN_ROOT, value: pick.size, oninput: (e) => { pick.size = +e.target.value; } });
      const others = job.disks.filter((d) => d.name !== pick.first);
      clear(box).append(...[
        h('h3', { class: 'sub form-section' }, 'Which disk is the system for?'),
        h('div', { class: 'choice-list' }, job.disks.map((d) => radio('vr-disk', 'first', d.name, d.label, about(d)))),
        pick.first && others.length > 0 && h('h3', { class: 'sub form-section' }, 'Should a second disk mirror it?'),
        pick.first && others.length > 0 && h('div', { class: 'choice-list' },
          radio('vr-mirror', 'second', '', 'No, only one disk'),
          others.map((d) => radio('vr-mirror', 'second', d.name, d.label, about(d)))),
        pick.second && h('p', { class: 'muted small' }, 'Mirrored (RAID 1): the server keeps running when one of the two breaks.'),
        pick.first && h('label', { class: 'choice' }, h('input', { type: 'checkbox', checked: pick.limit, onchange: (e) => { pick.limit = e.target.checked; fill(); } }),
          h('div', null, h('div', { class: 'cell-main' }, 'Leave space free'), h('div', { class: 'muted small' }, 'The system only takes part of the disk. The rest can be used for something else later, for example a storage pool.'))),
        pick.first && pick.limit && h('div', { class: 'choice-more' }, h('div', { class: 'field' }, h('label', null, 'Size of the system in GB'), size)),
      ].flat().filter(Boolean));
    };
    fill();
    return [h('p', { class: 'muted' }, 'The server has started. Nothing on it has been changed yet.'), box];
  }

  async function choose() {
    const chosen = [pick.first, pick.second].filter(Boolean).map((n) => job.disks.find((d) => d.name === n));
    if (!chosen.length) { toast('Please choose a disk.', 'crit'); return; }
    const least = Math.min(...chosen.map((d) => d.size));
    if (pick.limit && !(pick.size >= MIN_ROOT && (pick.size + 4) * GIB <= least)) { toast(`The system needs at least ${MIN_ROOT} GB and has to fit on the disk.`, 'crit'); return; }
    const ok = await confirmDialog({
      title: 'Erase everything on it?', confirm: 'Erase and install', danger: true,
      text: 'All data on this is deleted for good. This cannot be undone:',
      details: h('div', null, chosen.map((d) => h('div', { class: 'row' }, h('span', { class: 'dot crit' }), h('div', null, h('div', null, d.label), h('div', { class: 'muted small' }, about(d)))))),
    });
    if (ok) act('choose', { disks: chosen.map((d) => d.name), root_gib: pick.limit ? pick.size : 0 });
  }

  const start = async (params) => { toast((await post('/api/netboot/start', { server: '', bmc: '', mac: '', ...params })).message); await load(true); };

  // A server without remote management: somebody has to switch it on and choose the network
  function add() {
    const form = taskForm({ shutdown: 'woken' });
    return formDialog({
      title: 'Install a server over the network', submit: 'Start', wide: true,
      text: 'The router hands Ubuntu Server with vanilla-server to this one computer. Switch it on afterwards and choose the network in its boot menu (often F12 or F11). Which disk is erased is asked on this page, before that nothing is deleted.',
      fields: [
        { name: 'mac', label: 'MAC address', required: true, hint: 'Of the network port that is connected to the home network. Every other computer is left alone.' },
        { name: 'name', label: 'Name', value: '', hint: 'Empty: the server gives itself one.' },
        { type: 'element', element: form.el },
      ],
      onSubmit: (f) => start({ mac: f.mac, preset: { name: f.name, ...form.value() } }),
    });
  }

  // its: this request to connect comes from the server that is being installed, the router answers it by itself
  const its = (mac) => !!job && !job.error && job.macs.includes(mac.toLowerCase());

  return { el, load, add, start, its };
}

function banner(kind, msg) { return h('div', { class: `banner ${kind}` }, icon(kind === 'crit' ? 'alert' : 'info'), h('div', null, msg)); }
