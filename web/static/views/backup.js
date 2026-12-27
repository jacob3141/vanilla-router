// SPDX-License-Identifier: AGPL-3.0-or-later
// Backup servers (F-ADD-03): add a server, set it up, back up, restore.
import { t } from '../i18n.js';
import { h, clear, icon, toast, badge, fmt, confirmDialog, formDialog, every } from '../ui.js';
import { get, post } from '../api.js';

// Monday first, the values are those of config.json (0 = Sunday)
const DAYS = [[1, 'Mon'], [2, 'Tue'], [3, 'Wed'], [4, 'Thu'], [5, 'Fri'], [6, 'Sat'], [0, 'Sun']];
const KIND = { run: 'Backup', list: 'Reading the backups', restore: 'Restore' };
const DEFAULTS = {
  name: '', host: '', port: 22, user: 'vr-backup', path: '/srv/router-backup', mac: '', wake: true, shutdown: 'woken',
  settings: true, files: true, containers: true, schedule: true, time: '02:00', days: [], keep_daily: 7, keep_weekly: 4, keep_monthly: 6,
};

export default {
  title: 'Backup',
  subtitle: 'Settings, file share and containers on other computers',
  render(root) {
    const jobBox = h('div');
    const body = h('div');
    root.append(jobBox, body);
    let data = null;
    let shown = '';
    let running = null;

    // A forced load has to see the change just made, so it does not settle for one that is already under way
    async function load(force) {
      if (running && !force) return;
      while (running) await running;
      running = fetchState(force);
      await running;
    }

    async function fetchState(force) {
      try {
        data = await get('/api/backup');
        renderJob();
        // Redrawing would close menus and lose the focus, so only when something changed
        const now = JSON.stringify([data.servers, data.busy]);
        if (force || now !== shown) { shown = now; renderBody(); }
      } catch (e) {
        if (!data) clear(body).append(h('div', { class: 'banner crit' }, icon('alert'), e.message));
      } finally { running = null; }
    }

    async function act(path, params, reload = true) {
      try {
        const res = await post(`/api/backup/${path}`, params);
        if (res.message) toast(res.message);
        if (reload) await load(true);
        return res.data ?? true;
      } catch (e) { toast(e.message, 'crit'); return null; }
    }

    // --- Running and last job ---
    function renderJob() {
      clear(jobBox);
      const j = data.job;
      if (!j) return;
      const name = data.servers.find((s) => s.id === j.server)?.name || '';
      if (data.busy && !j.ended) {
        const bar = h('span');
        bar.style.width = `${j.percent >= 0 ? j.percent : 0}%`;
        jobBox.append(h('section', { class: 'card hero' },
          h('div', { class: 'card-head' }, h('span', { class: 'icon-badge' }, icon('refresh')),
            h('h2', null, t(KIND[j.kind] || j.kind), name && `: ${name}`),
            j.kind !== 'restore' && h('button', { class: 'btn sm', onclick: () => act('cancel') }, 'Cancel')),
          h('div', null, j.phase, j.percent >= 0 && ` · ${fmt.pct(j.percent)}`),
          h('div', { class: 'muted small' }, [j.bytes > 0 && fmt.bytes(j.bytes), j.speed].filter(Boolean).join(' · ')),
          h('div', { class: 'meter' }, bar),
          j.kind === 'restore' && h('p', { class: 'muted small' }, 'Please do not switch the router off. If the settings are restored, this page is interrupted for a moment, and you sign in with the password from the backup.')));
        return;
      }
      if (!j.ended) return;
      const recent = Date.now() - new Date(j.ended) < 3600e3;
      if (j.error || (recent && j.kind === 'restore')) {
        jobBox.append(h('div', { class: `banner ${j.error ? 'crit' : ''}` }, icon(j.error ? 'alert' : 'check'), h('div', null,
          h('strong', null, t(j.error ? 'Failed' : 'Finished'), ': ', t(KIND[j.kind] || j.kind), name && ` (${name}, ${fmt.date(j.ended)})`),
          j.error && h('div', null, j.error),
          (j.warnings || []).map((w) => h('div', { class: 'small' }, w)))));
      }
    }

    // --- Page ---
    function renderBody() {
      clear(body);
      if (data.dry_run) body.append(h('div', { class: 'banner warn' }, icon('info'), 'Test instance: backups are only simulated.'));
      if (!data.servers.length) {
        body.append(h('div', { class: 'grid cols-2' },
          h('section', { class: 'card' },
            head('drive', 'Back up this router'),
            h('p', { class: 'muted' }, 'Any Linux computer in your home network can be a backup server. The router copies its settings, the file share and the containers there, on schedule and in versions. It switches the server on for that and off again.'),
            h('button', { class: 'btn primary', onclick: () => edit() }, icon('plus'), 'Add backup server')),
          h('section', { class: 'card' },
            head('refresh', 'Restore a router'),
            h('p', { class: 'muted' }, 'Did this router replace a broken one? Read the recovery file of the old router, then choose one of its backups.'),
            importButton('btn'))));
        return;
      }
      body.append(
        h('div', { class: 'row end' }, h('button', { class: 'btn primary', onclick: () => edit() }, icon('plus'), 'Add backup server')),
        h('div', { class: 'grid cols-2 mt' }, data.servers.map(serverCard)),
        h('section', { class: 'card mt' },
          head('lock', 'Recovery file'),
          h('p', { class: 'muted small' }, 'If this router breaks, the new one needs this file: it holds the backup servers and the keys to them, encrypted with a password of your choice. Keep it somewhere other than on this router, and save it again after you add a server or create a new key.'),
          h('div', { class: 'row' },
            h('button', { class: 'btn', onclick: exportRecovery }, icon('download'), 'Save recovery file'),
            importButton('btn ghost'))));
    }

    function serverCard(s) {
      const st = s.state;
      const ready = !!s.host_key;
      const mine = st.versions.filter((v) => v.router_id === data.router_id);
      const status = !ready ? badge('not set up yet', 'warn')
        : st.error ? badge('failed', 'crit')
          : st.last_ok ? badge('backed up', 'ok') : badge('no backup yet');
      const online = h('span', { class: 'muted small' });
      if (ready) {
        post('/api/backup/server/online', { id: s.id }).then((r) => {
          online.append(h('span', { class: `dot ${r.data.online ? 'ok' : ''}` }), ' ', t(r.data.online ? 'switched on' : 'switched off or not reachable'));
        }).catch(() => {});
      }
      const what = [s.settings && 'Settings', s.files && 'File share', s.containers && 'Containers'].filter(Boolean).map((x) => t(x)).join(', ');
      return h('section', { class: 'card' },
        h('div', { class: 'card-head' }, h('span', { class: 'icon-badge' }, icon('drive')), h('h2', null, s.name), status),
        !ready && h('div', { class: 'banner warn' }, icon('info'), h('div', null, 'The server does not know this router yet.')),
        st.error && h('div', { class: 'banner crit' }, icon('alert'), h('div', null, st.error)),
        (st.warnings || []).length > 0 && h('div', { class: 'banner warn' }, icon('info'), h('div', null, st.warnings.map((w) => h('div', { class: 'small' }, w)))),
        h('dl', { class: 'kv' },
          kv('Address', h('div', { class: 'row' }, h('span', { class: 'mono' }, s.host), online)),
          s.managed && kv('Switching off', h('span', null, 'The server decides itself. ', h('a', { href: '#/servers' }, 'Servers'))),
          kv('Contents', what),
          kv('Last backup', st.last_ok ? fmt.date(st.last_ok) : '–'),
          kv('Next backup', s.next ? fmt.date(s.next) : s.schedule ? '–' : 'only by hand'),
          kv('Versions', mine.length ? `${mine.length} · ${fmt.bytes(mine[0].size)}` : '–'),
          st.total > 0 && kv('Free space', `${fmt.bytes(st.free)} / ${fmt.bytes(st.total)}`)),
        h('div', { class: 'row mt' },
          ready
            ? [h('button', { class: 'btn primary', disabled: data.busy, onclick: () => act('run', { id: s.id }) }, icon('play'), 'Back up now'),
              h('button', { class: 'btn', onclick: () => restore(s) }, icon('refresh'), 'Restore …')]
            : h('button', { class: 'btn primary', onclick: () => setup(s.id) }, icon('arrowRight'), 'Set up'),
          h('div', { class: 'spacer' }),
          ready && s.mac && iconBtn('power', 'Switch on (Wake-on-LAN)', () => act('server/wake', { id: s.id }, false)),
          ready && iconBtn('stop', 'Shut down', async () => {
            if (await confirmDialog({ title: 'Shut the server down?', text: `${s.name} is shut down. Other work on it ends.`, confirm: 'Shut down', danger: true })) act('server/poweroff', { id: s.id });
          }),
          ready && iconBtn('lock', 'Access and key', () => setup(s.id)),
          iconBtn('edit', 'Edit', () => edit(s)),
          iconBtn('trash', 'Remove', async () => {
            if (await confirmDialog({ title: 'Remove this backup server?', text: 'The router forgets the server and deletes its key. The backups on the server stay.', confirm: 'Remove', danger: true })) act('server/delete', { id: s.id });
          })));
    }

    // --- Add and edit ---
    async function edit(s) {
      const v = { ...DEFAULTS, ...(s || {}) };
      let devices = [];
      try { devices = (await get('/api/devices')).devices || []; } catch { /* only a convenience */ }
      devices = devices.filter((d) => d.ip && d.mac);
      const days = DAYS.map(([n, label]) => ({ n, el: h('input', { type: 'checkbox', checked: !v.days?.length || v.days.includes(n) }), label }));
      const pick = h('select', { class: 'input' }, h('option', { value: '' }, 'Enter by hand'),
        devices.map((d) => h('option', { value: d.mac }, `${d.reservation?.name || d.alias || d.hostname || d.ip} (${d.ip})`)));
      pick.addEventListener('change', () => {
        const d = devices.find((x) => x.mac === pick.value);
        const f = pick.closest('form');
        if (!d || !f) return;
        f.elements.host.value = d.ip;
        f.elements.mac.value = d.mac;
        if (!f.elements.name.value) f.elements.name.value = d.reservation?.name || d.alias || d.hostname || d.ip;
      });
      const id = await formDialog({
        title: s ? 'Edit backup server' : 'Add backup server',
        fields: [
          !s && devices.length && { type: 'custom', label: 'Device', element: pick },
          { name: 'name', label: 'Name', value: v.name, required: true },
          { name: 'host', label: 'Address', value: v.host, required: true, hint: 'IP address or name. The server should have a fixed address.' },
          { name: 'mac', label: 'MAC address', value: v.mac, hint: 'For switching it on over the network.' },
          { type: 'section', label: 'What to back up' },
          { name: 'settings', label: 'Settings', type: 'checkbox', value: v.settings },
          { name: 'files', label: 'File share', type: 'checkbox', value: v.files },
          { name: 'containers', label: 'Containers', type: 'checkbox', value: v.containers },
          { type: 'section', label: 'Schedule' },
          { name: 'schedule', label: 'Back up on schedule', type: 'checkbox', value: v.schedule },
          { name: 'time', label: 'Time', type: 'time', value: v.time, required: true, hint: t(`Time zone of the router: ${data.timezone}`) },
          { type: 'custom', label: '', element: h('div', { class: 'row' }, days.map((d) => h('label', { class: 'row' }, d.el, d.label))) },
          { type: 'section', label: 'Switching on and off' },
          { name: 'wake', label: 'Switch the server on for a job', type: 'checkbox', value: v.wake },
          { name: 'shutdown', label: 'After a job', type: 'select', value: v.shutdown, options: [
            { value: 'woken', label: 'Shut down if the router switched it on' },
            { value: 'always', label: 'Always shut down' },
            { value: 'never', label: 'Leave it on' }] },
          { type: 'section', label: 'Versions to keep' },
          { name: 'keep_daily', label: 'Days', type: 'number', value: v.keep_daily, hint: 'One version per day. The three newest versions always stay.' },
          { name: 'keep_weekly', label: 'Weeks', type: 'number', value: v.keep_weekly },
          { name: 'keep_monthly', label: 'Months', type: 'number', value: v.keep_monthly },
          { type: 'section', label: 'Access' },
          { name: 'user', label: 'User on the server', value: v.user, required: true, hint: 'The setup command creates it.' },
          { name: 'path', label: 'Folder on the server', value: v.path, required: true },
          { name: 'port', label: 'SSH port', type: 'number', value: v.port },
        ].filter(Boolean),
        onSubmit: async (f) => {
          const sel = days.filter((d) => d.el.checked).map((d) => d.n);
          if (f.schedule && !sel.length) throw new Error('Please choose at least one day.');
          const res = await post('/api/backup/server', {
            ...f, id: s?.id || '', port: +f.port, days: sel.length === 7 ? [] : sel,
            keep_daily: +f.keep_daily, keep_weekly: +f.keep_weekly, keep_monthly: +f.keep_monthly,
          });
          return res.data.id;
        },
      });
      if (!id) return;
      await load(true);
      if (!s) setup(id);
    }

    // --- Access: command for the server, fingerprint, test ---
    async function setup(id) {
      const s = data.servers.find((x) => x.id === id);
      const res = await act('server/script', { id }, false);
      if (!s || !res) return;
      const command = `sudo sh <<'VRSETUP'\n${res.script}VRSETUP\n`;
      // As value, not as text: text runs through the translation, which must not touch the command
      const area = h('textarea', { class: 'input mono', rows: 8, readonly: true, spellcheck: 'false', value: command });
      const result = h('div');
      const copy = async () => {
        try { await navigator.clipboard.writeText(command); } catch { area.select(); document.execCommand('copy'); }
        toast('Copied.');
      };
      const fail = (e) => clear(result).append(h('div', { class: 'banner crit' }, icon('alert'), h('div', null, e.message)));

      async function check() {
        clear(result).append(h('p', { class: 'muted' }, 'Checking …'));
        try {
          const c = (await post('/api/backup/server/check', { id })).data;
          const line = (ok, good, bad) => h('div', { class: 'row' }, h('span', { class: `dot ${ok ? 'ok' : 'crit'}` }), ok ? good : bad);
          clear(result).append(
            line(true, `Signed in at ${c.address}`),
            line(c.rsync, 'rsync is installed', 'rsync is missing. Please run the setup command.'),
            line(c.folder, `The folder is ready, ${fmt.bytes(c.free)} free`, 'The folder is missing or cannot be written to. Please run the setup command.'),
            line(c.power, 'The router may shut the server down', 'The router may not shut the server down. Please run the setup command.'));
          load(true);
        } catch (e) { fail(e); }
      }

      async function scan() {
        clear(result).append(h('p', { class: 'muted' }, 'Connecting …'));
        try {
          const k = (await post('/api/backup/server/scan', { id })).data;
          const cur = data.servers.find((x) => x.id === id);
          if (cur?.host_key === k.host_key) { check(); return; }
          clear(result).append(h('div', null,
            cur?.host_key && h('div', { class: 'banner crit' }, icon('alert'), h('div', null, 'The server has another key than before. That is normal after a reinstallation. Otherwise another computer may be posing as the server.')),
            h('p', null, 'Does the setup command show the same fingerprint at its end?'),
            h('pre', { class: 'code' }, k.fingerprint),
            h('div', { class: 'row mt' }, h('button', { class: 'btn primary', type: 'button', onclick: async () => {
              if (await act('server/trust', { id, host_key: k.host_key })) check();
            } }, icon('check'), 'Yes, it is the same'))));
        } catch (e) { fail(e); }
      }

      const dlg = h('dialog', { class: 'wide' },
        h('div', { class: 'dialog-body' },
          h('h2', null, t('Access to the backup server'), `: ${s.name}`),
          h('p', null, '1. Run this command on the server once. It creates a user only for the backups, enters the router\'s key and turns on Wake-on-LAN.'),
          area,
          h('div', { class: 'row mt' },
            h('button', { class: 'btn', type: 'button', onclick: copy }, 'Copy command'),
            h('button', { class: 'btn ghost', type: 'button', onclick: async () => {
              if (!await confirmDialog({ title: 'Create a new key?', text: 'The old key stops working. You then run the setup command on the server again.', confirm: 'Create new key' })) return;
              if (await act('server/newkey', { id })) { dlg.close(); setup(id); }
            } }, icon('lock'), 'New key')),
          h('details', { class: 'mt' }, h('summary', null, 'Only show the key'), h('pre', { class: 'code' }, res.public_key)),
          h('p', { class: 'mt' }, '2. Then connect.'),
          h('button', { class: 'btn primary', type: 'button', onclick: scan }, icon('arrowRight'), 'Connect and check'),
          h('div', { class: 'mt' }, result)),
        h('div', { class: 'dialog-foot' }, h('button', { class: 'btn', onclick: () => dlg.close() }, 'Close')));
      dlg.addEventListener('close', () => dlg.remove());
      document.body.append(dlg);
      dlg.showModal();
    }

    // --- Restore ---
    async function restore(s) {
      const vs = s.state.versions;
      if (!vs.length) {
        if (await confirmDialog({ title: 'Read the backups from the server?', text: 'The router does not know yet what is on this server. It switches the server on if necessary, which can take several minutes. Afterwards choose "Restore" again.', confirm: 'Read' })) act('refresh', { id: s.id });
        return;
      }
      const several = new Set(vs.map((v) => v.router_id)).size > 1;
      const sel = h('select', { class: 'input' }, vs.map((v, i) => h('option', { value: i }, `${fmt.date(v.created)} · ${fmt.bytes(v.size)}${several ? ` · ${v.router_name}` : ''}`)));
      const parts = {};
      const box = h('div', { class: 'grid tight' });
      const note = h('div');
      function draw() {
        const v = vs[+sel.value];
        const row = (key, has, label, text) => {
          parts[key] = h('input', { type: 'checkbox', checked: has, disabled: !has, onchange: drawNote });
          return h('label', { class: 'choice' }, parts[key], h('div', null, h('div', { class: 'cell-main' }, label), h('div', { class: 'muted small' }, has ? text : 'not in this backup')));
        };
        clear(box).append(
          row('settings', v.settings, 'Settings', 'Network, firewall, devices, access points, Smart Home and the password of this web interface.'),
          row('files', v.files, 'File share', 'Files from the backup replace those with the same name. Newer files with other names stay.'),
          row('containers', !!v.containers, 'Containers', (v.containers || []).join(', ') || '–'));
        drawNote();
      }
      function drawNote() {
        const v = vs[+sel.value];
        const addr = v.lan.split('/')[0];
        clear(note);
        if (parts.settings.checked && v.lan !== data.lan) note.append(h('div', { class: 'banner warn' }, icon('alert'), h('div', null, `Afterwards the router is reachable at https://${addr}. Your computer gets a new address, unplug its cable for a moment if necessary.`)));
        if ((v.warnings || []).length) note.append(h('div', { class: 'banner warn' }, icon('info'), h('div', null, v.warnings.map((w) => h('div', { class: 'small' }, w)))));
      }
      sel.addEventListener('change', draw);
      draw();
      const ok = await confirmDialog({
        title: 'Restore a backup', confirm: 'Restore', danger: true,
        details: h('div', { class: 'form-fields' },
          h('div', { class: 'field' }, h('label', null, 'Backup'), sel),
          box, note,
          h('p', { class: 'muted small' }, 'Containers from the backup are stopped and replaced together with their data. The router keeps its present state for two weeks as a snapshot.'),
          h('button', { class: 'btn ghost sm', type: 'button', onclick: (e) => { e.target.closest('dialog').close('cancel'); act('refresh', { id: s.id }); } }, icon('refresh'), 'Read the list from the server again')),
      });
      if (!ok) return;
      const v = vs[+sel.value];
      const req = { server: s.id, router: v.router_id, version: v.id };
      for (const k of ['settings', 'files', 'containers']) req[k] = parts[k].checked;
      act('restore', req);
    }

    // --- Recovery file ---
    function exportRecovery() {
      return formDialog({
        title: 'Save recovery file', submit: 'Save file',
        text: 'Without this password the file is useless. It cannot be recovered.',
        fields: [
          { name: 'password', label: 'Password', type: 'password', required: true, hint: 'At least 12 characters.' },
          { name: 'again', label: 'Repeat password', type: 'password', required: true },
        ],
        onSubmit: async (f) => {
          if (f.password !== f.again) throw new Error('The two passwords are not the same.');
          const file = (await post('/api/backup/recovery/export', { password: f.password })).data;
          const url = URL.createObjectURL(new Blob([JSON.stringify(file, null, 1)], { type: 'application/json' }));
          const a = h('a', { href: url, download: `recovery-${file.router}-${file.created.slice(0, 10)}.json` });
          document.body.append(a);
          a.click();
          a.remove();
          setTimeout(() => URL.revokeObjectURL(url), 10000);
          toast('Recovery file saved. Please keep it in a safe place.');
        },
      });
    }

    function importButton(cls) {
      const input = h('input', { type: 'file', accept: '.json,application/json', class: 'hidden', onchange: async (e) => {
        const f = e.target.files[0];
        e.target.value = '';
        if (!f) return;
        let file;
        try { file = JSON.parse(await f.text()); } catch { file = null; }
        if (!file || file.format !== 'vanilla-router-recovery') { toast('This is not a recovery file of vanilla-router.', 'crit'); return; }
        const done = await formDialog({
          title: 'Read recovery file', submit: 'Read', text: `${file.router} · ${fmt.date(file.created)}`,
          fields: [{ name: 'password', label: 'Password of the recovery file', type: 'password', required: true }],
          onSubmit: async (v) => (await post('/api/backup/recovery/import', { file, password: v.password })).data,
        });
        if (!done) return;
        toast('Recovery file read. Now choose "Restore" on one of the servers.');
        await load(true);
      } });
      return h('span', null, input, h('button', { class: cls, onclick: () => input.click() }, icon('arrowRight', 'rot-up'), 'Read recovery file …'));
    }

    load();
    return every(2000, load);
  },
};

function head(ic, title) { return h('div', { class: 'card-head' }, h('span', { class: 'icon-badge' }, icon(ic)), h('h2', null, title)); }
function kv(k, v) { return [h('dt', null, k), h('dd', null, v)]; }
function iconBtn(ic, title, onclick) { return h('button', { class: 'btn sm icon', title, onclick }, icon(ic)); }
