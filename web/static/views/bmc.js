// SPDX-License-Identifier: AGPL-3.0-or-later
// Remote management of servers: iLO, iDRAC and others (PLAN.md 3.13.6). It always belongs to a server and is part of
// its card on the page Servers.
import { t } from '../i18n.js';
import { h, icon, toast, badge, confirmDialog, formDialog } from '../ui.js';
import { get, post } from '../api.js';
import { taskForm } from './tasks.js';

const STEP = {
  download: 'The boot medium is being downloaded', insert: 'The boot medium is being inserted', start: 'The server is being started',
  done: 'The server starts from the boot medium. Continue on its screen, for example in the remote console.',
};

// management keeps the remote managements and draws the part of a server's card that is about its own one.
// changed is called when the page has to be drawn again.
// install starts an installation over the network.
export function management(servers, changed, install) {
  const states = {}; // last status per ID: asking a controller takes seconds
  const asked = {};
  let list = [];

  async function load(force) {
    try { list = (await get('/api/bmc')).list; } catch { return; }
    for (const b of list) {
      if (force || !asked[b.id] || Date.now() - asked[b.id] > 20e3) status(b);
    }
    changed();
  }

  async function status(b) {
    asked[b.id] = Date.now();
    try { states[b.id] = (await post('/api/bmc/status', { id: b.id })).data; } catch (e) { states[b.id] = { error: e.message }; }
    changed();
  }

  async function act(path, params) {
    try {
      const res = await post(`/api/bmc/${path}`, params);
      if (res.message) toast(res.message);
      await load(true);
    } catch (e) { toast(e.message, 'crit'); }
  }

  const isOn = (b) => !!(b && states[b.id] && !states[b.id].error && states[b.id].on);
  const answers = (b) => !!(b && states[b.id] && !states[b.id].error);

  // notes are the messages that belong to the top of the card
  function notes(b) {
    const s = states[b.id];
    const job = b.job;
    return [
      job && (job.error
        ? note('crit', h('div', null, h('strong', null, 'The boot medium could not be started.'), h('div', null, job.error)))
        : note('info', `${t(STEP[job.step])}${job.step === 'download' && job.percent ? ` (${job.percent} %)` : ''}`)),
      s?.health && s.health !== 'OK' && note('warn', `${t('The hardware reports')}: ${s.health}`),
    ];
  }

  function part(b) {
    const s = states[b.id];
    const busy = b.job && !b.job.error && b.job.step !== 'done';
    return h('div', { class: 'server-bmc' },
      h('div', { class: 'spacer' },
        h('div', { class: 'row' }, h('strong', null, 'Remote management'), !s ? badge('checking …') : s.error ? badge('not reachable', 'crit') : badge('reachable', 'ok')),
        h('div', { class: 'muted small' }, [[s?.vendor, s?.model].filter(Boolean).join(' '), `${b.name} · ${b.address}`, b.protocol === 'ipmi' ? 'IPMI' : 'Redfish'].filter(Boolean).join(' · ')),
        s?.error && h('div', { class: 'small text-crit' }, s.error)),
      s?.image && !busy && h('button', { class: 'btn sm', onclick: () => act('eject', { id: b.id }) }, 'Remove boot medium'),
      isOn(b) && h('button', { class: 'btn sm', onclick: () => restart(b) }, icon('refresh'), 'Restart'),
      answers(b) && b.server && h('button', { class: 'btn sm', disabled: busy, onclick: () => setup(b) }, icon('download'), 'Install anew …'),
      h('button', { class: 'btn sm icon', title: 'Edit remote management', onclick: () => edit(b) }, icon('edit')),
      h('button', { class: 'btn sm icon', title: 'Remove remote management', onclick: async () => {
        if (await confirmDialog({ title: 'Remove this remote management?', text: 'The router forgets address and password. Nothing changes on the server.', confirm: 'Remove', danger: true })) act('remove', { id: b.id });
      } }, icon('trash')));
  }

  // A server without vanilla-server: there is only its remote management
  function emptyCard(b) {
    const s = states[b.id];
    const busy = b.job && !b.job.error && b.job.step !== 'done';
    return h('section', { class: 'card' },
      h('div', { class: 'card-head' }, h('h2', null, b.name), !s ? badge('checking …') : s.error ? badge('not reachable', 'crit') : s.on ? badge('switched on', 'ok') : badge('switched off')),
      notes(b),
      h('p', { class: 'muted' }, 'This server is not connected yet. The router can install Ubuntu Server and vanilla-server on it. If it already has them, connect it and choose this remote management.'),
      answers(b) && h('div', { class: 'row' },
        h('button', { class: 'btn primary', disabled: busy, onclick: () => setup(b) }, icon('download'), 'Provision with vanilla-server'),
        s.on ? h('button', { class: 'btn', onclick: () => off(b) }, icon('power'), 'Switch off')
          : h('button', { class: 'btn', onclick: () => act('power', { id: b.id, action: 'on' }) }, icon('power'), 'Switch on')),
      part(b));
  }

  function off(b) {
    return formDialog({
      title: 'Switch the server off?', submit: 'Switch off',
      fields: [{ name: 'action', label: 'How', type: 'select', value: 'shutdown', options: [
        { value: 'shutdown', label: 'Shut down (the operating system finishes its work)' },
        { value: 'off', label: 'Cut the power at once (unsaved data is lost)' }] }],
      onSubmit: async (f) => { toast((await post('/api/bmc/power', { id: b.id, action: f.action })).message); await load(true); },
    });
  }

  async function restart(b) {
    if (await confirmDialog({ title: 'Restart the server at once?', text: 'The operating system is not asked, unsaved data is lost.', confirm: 'Restart', danger: true })) act('power', { id: b.id, action: 'restart' });
  }

  async function setup(b) {
    const s = states[b.id];
    const own = servers().find((x) => x.id === b.server);
    const form = taskForm(own ? { shutdown: own.shutdown, backup: !!own.backup, backup_path: own.backup_path, ...own.jobs, jobs: !!own.jobs, console: own.console } : { shutdown: 'woken' });
    return formDialog({
      title: 'Provision with vanilla-server', submit: s.on ? 'Restart and start' : 'Switch on and start',
      wide: true,
      text: s.on
        ? 'The server is switched on. It is restarted at once, running work is lost. Which disk is erased is asked afterwards, before that nothing is deleted.'
        : 'The server is switched on and starts the installation. Which disk is erased is asked afterwards, before that nothing is deleted.',
      fields: [
        own && { type: 'element', element: note('warn', `${own.name}: ${t('this server is already connected. A new installation is only needed if its system is to be replaced.')}`) },
        { name: 'name', label: 'Name', value: own?.name || '', hint: 'Empty: the server gives itself one.' },
        s.media && { name: 'from', label: 'Start from', type: 'select', value: 'network', options: [
          { value: 'network', label: 'Network (everything else on this page)' }, { value: 'drive', label: 'Virtual drive of the remote management (everything else on its screen)' }] },
        { type: 'element', element: form.el },
      ].filter(Boolean),
      onSubmit: async (f) => {
        const preset = { name: f.name, ...form.value() };
        if (f.from !== 'drive') { await install({ bmc: b.id, preset }); return; }
        toast((await post('/api/bmc/setup', { id: b.id, preset })).message);
        await load(true);
      },
    });
  }

  // --- Add and edit ---
  // server: the connected server it belongs to. Without one it is an empty server.
  async function add(server) {
    toast('Looking for remote managements in the home network …');
    let found = [];
    try { found = (await post('/api/bmc/find', {})).data.found; } catch (e) { toast(e.message, 'crit'); }
    // Its name in the network usually starts like the one of the server
    const near = server && found.find((f) => f.name && f.name.toLowerCase().startsWith(server.name.toLowerCase()));
    let address = '';
    if (found.length) {
      const res = await formDialog({
        title: 'Add remote management', submit: 'Next', text: 'These answered in the home network:',
        fields: [{ name: 'address', label: 'Remote management', type: 'select', value: (near || found[0]).address, options: [
          ...found.map((f) => ({ value: f.address, label: [f.name, f.vendor, f.address].filter(Boolean).join(' · ') })),
          { value: '-', label: 'Another address …' }] }],
        onSubmit: (f) => f,
      });
      if (!res) return;
      if (res.address !== '-') address = res.address;
    }
    if (!address) {
      const res = await formDialog({
        title: 'Add remote management', submit: 'Next', text: found.length ? null : 'None was found by itself. Please enter its address.',
        fields: [{ name: 'address', label: 'IP address', required: true }],
        onSubmit: async (f) => { await post('/api/bmc/probe', { address: f.address }); return f; },
      });
      if (!res) return;
      address = res.address;
    }
    const f = found.find((x) => x.address === address);
    let p = f;
    try { p = p || (await post('/api/bmc/probe', { address })).data; } catch (e) { toast(e.message, 'crit'); return; }
    form({ ...p, name: f?.name || '', user: '', server: server?.id || '' }, true);
  }

  // The certificate stays the confirmed one unless the owner looks for it again
  function edit(b) { return form(b, false); }

  function form(b, isNew) {
    const fixed = isNew && servers().find((x) => x.id === b.server);
    const own = fixed ? [] : servers().filter((x) => x.id === b.server || !list.some((m) => m.server === x.id));
    return formDialog({
      title: fixed ? `${t('Remote management of')} ${fixed.name}` : isNew ? 'Add remote management' : 'Edit remote management',
      text: b.protocol === 'ipmi' ? 'This device only speaks the old IPMI. It can switch on and off, but not start the boot medium. Its login is weak, so please use a password that is used nowhere else.' : null,
      fields: [
        { name: 'name', label: 'Name', value: b.name, hint: 'Empty: the model of the server.' },
        { name: 'user', label: 'User name', value: b.user, required: true, hint: 'A user of the remote management, not of the operating system. Best is one of its own for the router.' },
        { name: 'password', label: 'Password', type: 'password', required: isNew, hint: isNew ? null : 'Empty: the password stays the same.' },
        own.length > 0 && { name: 'server', label: 'Belongs to', type: 'select', value: b.server || '', options: [
          { value: '', label: 'A server that is not connected yet' }, ...own.map((x) => ({ value: x.id, label: x.name }))], hint: 'Then the router also switches this server on through the remote management.' },
        !isNew && { name: 'recheck', label: 'Accept a new certificate', type: 'checkbox', value: false, hint: 'Only after a change on the remote management itself. The password is needed again.' },
      ].filter(Boolean),
      onSubmit: async (f) => {
        let cert = b.cert_sha256;
        if (f.recheck) cert = (await post('/api/bmc/probe', { address: b.address })).data.cert_sha256;
        toast((await post('/api/bmc/save', { id: b.id || '', name: f.name, address: b.address, protocol: b.protocol, cert_sha256: cert || '', user: f.user, password: f.password, server: fixed ? fixed.id : f.server || '' })).message);
        await load(true);
      },
    });
  }

  return { load, act, add, off, notes, part, emptyCard, isOn, of: (id) => list.find((b) => b.server === id), empty: () => list.filter((b) => !b.server || !servers().some((x) => x.id === b.server)), key: () => [list, states] };
}

function note(kind, text) { return h('div', { class: `banner ${kind}` }, icon(kind === 'crit' ? 'alert' : 'info'), h('div', null, text)); }
