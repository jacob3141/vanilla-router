// SPDX-License-Identifier: AGPL-3.0-or-later
// Jobs for servers with the task "Processing" (PLAN.md 3.13.3). Part of the page Servers.
import { t } from '../i18n.js';
import { h, clear, icon, toast, badge, fmt, confirmDialog, logDialog } from '../ui.js';
import { get, post } from '../api.js';

const STATE = { waiting: ['waiting', ''], running: ['running', 'warn'], done: ['finished', 'ok'], failed: ['failed', 'crit'], cancelled: ['cancelled', ''] };
const DAYS = [[1, 'Mon'], [2, 'Tue'], [3, 'Wed'], [4, 'Thu'], [5, 'Fri'], [6, 'Sat'], [0, 'Sun']];

export function jobSection() {
  const el = h('div');
  let data = null;
  let shown = '';
  let all = false;

  async function load(force) {
    try { data = await get('/api/jobs'); } catch { return; }
    const now = JSON.stringify(data);
    if (force || now !== shown) { shown = now; draw(); }
  }

  async function act(path, params) {
    try {
      const res = await post(`/api/jobs/${path}`, params);
      if (res.message) toast(res.message);
      await load(true);
    } catch (e) { toast(e.message, 'crit'); }
  }

  function draw() {
    clear(el);
    if (!data.servers.length && !data.runs.length) return;
    const runs = all ? data.runs : data.runs.slice(0, 8);
    el.append(h('section', { class: 'card mt' },
      h('div', { class: 'card-head' }, h('span', { class: 'icon-badge' }, icon('list')), h('h2', null, 'Jobs'),
        data.servers.length > 0 && h('button', { class: 'btn', onclick: () => edit({}) }, icon('plus'), 'New job')),
      data.saved.length > 0 && [h('h3', { class: 'sub' }, 'Saved'), h('div', { class: 'grid tight' }, data.saved.map(savedRow))],
      h('h3', { class: 'sub form-section' }, 'Queue and history'),
      runs.length ? h('div', { class: 'grid tight' }, runs.map(runRow))
        : h('p', { class: 'muted' }, 'Nothing yet. The router hands a job to its server, switches the server on if necessary, and shows the output here.'),
      data.runs.length > runs.length && h('button', { class: 'btn ghost mt', onclick: () => { all = true; draw(); } }, `Show all ${data.runs.length}`)));
  }

  const serverName = (id) => data.servers.find((s) => s.id === id)?.name || '–';

  function savedRow(j) {
    return h('div', { class: 'row job' },
      h('div', { class: 'spacer' }, h('div', { class: 'cell-main' }, j.name),
        h('div', { class: 'muted small' }, serverName(j.server), ' · ', j.next ? `${t('Next run')}: ${fmt.date(j.next)}` : t('without a schedule'))),
      h('button', { class: 'btn sm', onclick: () => act('start', { id: j.id }) }, icon('play'), 'Start now'),
      iconBtn('edit', 'Edit', () => edit(j)),
      iconBtn('trash', 'Delete', async () => {
        if (await confirmDialog({ title: 'Delete this job?', text: 'What it already did stays in the history.', confirm: 'Delete', danger: true })) act('delete', { id: j.id });
      }));
  }

  function runRow(r) {
    const [label, kind] = STATE[r.state] || [r.state, ''];
    const active = r.state === 'waiting' || r.state === 'running';
    const srv = data.servers.find((s) => s.id === r.job.server);
    const time = r.state === 'running' ? `${t('since')} ${fmt.date(r.started)}` : fmt.date(r.ended || r.created);
    const why = r.state === 'waiting' && srv
      ? (srv.waking ? 'The server is being switched on.' : srv.setup ? 'The server still has to be set up for its tasks.' : '')
      : r.error || (r.state === 'failed' ? `Exit code ${r.exit}` : '');
    return h('div', { class: 'row job' },
      h('div', { class: 'spacer' }, h('div', { class: 'cell-main' }, r.job.name),
        h('div', { class: 'muted small' }, r.server_name || '–', ' · ', time, r.scheduled && [' · ', t('on schedule')]),
        why && h('div', { class: 'small' }, why)),
      badge(r.cancel && active ? 'being cancelled' : label, kind),
      r.state !== 'waiting' && h('button', { class: 'btn sm', onclick: () => logDialog(`${t('Output')}: ${r.job.name}`, async () => (await post('/api/jobs/log', { id: r.id })).data.log) }, icon('file'), 'Output'),
      active
        ? h('button', { class: 'btn sm', disabled: r.cancel, onclick: () => act('cancel', { id: r.id }) }, 'Cancel')
        : [iconBtn('refresh', 'Run again', () => act('start', { id: r.id })), iconBtn('trash', 'Remove from the history', () => act('remove', { id: r.id }))]);
  }

  // --- New and edit ---
  function edit(j) {
    const field = (label, input, hint) => h('div', { class: 'field' }, h('label', null, label), input, hint && h('div', { class: 'hint' }, hint));
    const input = (value, type = 'text') => h('input', { class: 'input', type, value: value ?? '', autocomplete: 'off', spellcheck: 'false' });
    const select = (value, options) => h('select', { class: 'input', onchange: show }, options.map(([v, label]) => h('option', { value: v, selected: v === value }, label)));
    const name = input(j.name);
    const server = select(j.server, data.servers.map((s) => [s.id, s.name]));
    const kind = select(j.kind || 'program', [['program', 'Program'], ['container', 'Container']]);
    const image = input(j.image);
    image.placeholder = 'debian:stable';
    const command = h('textarea', { class: 'input mono', rows: 6, spellcheck: 'false', value: j.command || '' });
    const cpus = input(j.cpus || 0, 'number');
    const memory = input(j.memory || 0, 'number');
    const hours = input((j.timeout || 0) / 60, 'number');
    hours.step = 'any';
    for (const x of [cpus, memory, hours]) x.min = 0;
    const when = select(j.id ? (j.schedule ? 'schedule' : 'save') : 'once', [!j.id && ['once', 'Once, now'], ['save', 'Save, start by hand'], ['schedule', 'Save, on a schedule']].filter(Boolean));
    const time = input(j.time || '02:00', 'time');
    const days = DAYS.map(([d, label]) => [d, h('input', { type: 'checkbox', checked: !j.days?.length || j.days.includes(d) }), label]);
    const imageField = field('Image', image, 'From Docker Hub, or with its registry in front.');
    const commandLabel = h('label', null);
    const commandHint = h('div', { class: 'hint' });
    const schedule = h('div', null, field('Time', time, `${t('Time zone')}: ${data.timezone}`),
      h('div', { class: 'row' }, days.map(([, box, label]) => h('label', { class: 'row' }, box, label))));
    const err = h('div', { class: 'form-error hidden' });
    const save = h('button', { class: 'btn primary', type: 'submit' });

    function show() {
      const s = data.servers.find((x) => x.id === server.value);
      kind.querySelector('[value=container]').disabled = !s?.docker;
      if (!s?.docker) kind.value = 'program';
      const c = kind.value === 'container';
      imageField.classList.toggle('hidden', !c);
      commandLabel.textContent = t(c ? 'Arguments (optional)' : 'Commands');
      commandHint.textContent = `${t('Folder')}: ${c ? '/work' : s?.folder}. ${t('Please enter no passwords here, the text is stored readably.')}`;
      schedule.classList.toggle('hidden', when.value !== 'schedule');
      save.textContent = t(when.value === 'once' ? 'Start now' : 'Save');
    }

    const form = h('form', { method: 'dialog' },
      h('div', { class: 'dialog-body' }, h('h2', null, j.id ? 'Edit job' : 'New job'), err,
        h('div', { class: 'form-fields' },
          field('Name', name), field('Server', server), field('Type', kind), imageField,
          h('div', { class: 'field' }, commandLabel, command, commandHint),
          h('div', { class: 'grid cols-3' }, field('Processors at most', cpus, '0 = no limit'), field('Memory at most (MB)', memory, '0 = no limit'), field('Stop after (hours)', hours, '0 = no limit')),
          field('When', when), schedule)),
      h('div', { class: 'dialog-foot' }, h('button', { class: 'btn', type: 'button', onclick: () => dlg.close() }, 'Cancel'), save));
    const dlg = h('dialog', { class: 'wide' }, form);
    form.addEventListener('submit', async (e) => {
      e.preventDefault();
      save.disabled = true;
      err.classList.add('hidden');
      const picked = days.filter(([, box]) => box.checked).map(([d]) => d);
      try {
        if (when.value === 'schedule' && !picked.length) throw new Error('Please choose at least one day.');
        const job = {
          name: name.value.trim(), server: server.value, kind: kind.value, image: kind.value === 'container' ? image.value.trim() : '', command: command.value,
          cpus: +cpus.value, memory: +memory.value, timeout: Math.ceil(hours.value * 60),
          schedule: when.value === 'schedule', time: when.value === 'schedule' ? time.value : '', days: when.value === 'schedule' && picked.length < 7 ? picked : [],
        };
        const res = await post(when.value === 'once' ? '/api/jobs/run' : '/api/jobs/save', when.value === 'once' ? job : { ...job, id: j.id || '' });
        toast(res.message);
        dlg.close();
        await load(true);
      } catch (ex) {
        err.textContent = t(ex.message);
        err.classList.remove('hidden');
      } finally { save.disabled = false; }
    });
    dlg.addEventListener('close', () => dlg.remove());
    document.body.append(dlg);
    show();
    dlg.showModal();
    name.focus();
  }

  return { el, load };
}

function iconBtn(ic, title, onclick) { return h('button', { class: 'btn sm icon', title, onclick }, icon(ic)); }
