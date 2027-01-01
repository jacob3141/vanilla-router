// SPDX-License-Identifier: AGPL-3.0-or-later
// Servers with the package vanilla-server (PLAN.md 3.13): how they are doing, switch on and off, connect a new one.
import { t } from '../i18n.js';
import { h, clear, icon, toast, badge, fmt, confirmDialog, formDialog, every } from '../ui.js';
import { get, post } from '../api.js';
import { loadPanels, meter } from './serverload.js';
import { openServerConsole } from './terminal.js';
import { management } from './bmc.js';
import { installSection } from './install.js';
import { jobSection } from './jobs.js';
import { taskForm, modeLabel } from './tasks.js';

const REASON = {
  lock: 'A program is working', login: 'Somebody is signed in', files: 'Open files on the share', updates: 'Updates are being installed',
  job: 'A job is running', disks: 'The disks are being checked', hold: 'Stay on until', router: 'The router is working with this server', unknown: 'Could not be checked',
};
const STAY = {
  manual: 'It stays on because the router did not switch it on.',
  never: 'It stays on because it is never to switch itself off.',
  forbidden: 'It stays on because switching off is forbidden on the server itself.',
  'no-orders': 'It is still waiting for its settings.',
};

export default {
  title: 'Servers',
  subtitle: 'Other computers in your home network: switch them on when needed, off when idle',
  render(root) {
    const body = h('div');
    let data = null;
    const open = new Set(); // cards of switched off servers whose details are open
    const bmc = management(() => data?.servers || [], () => redraw(), (p) => install.start(p));
    const install = installSection(() => load(true));
    const jobs = jobSection();
    const panels = loadPanels();
    root.append(install.el, body, jobs.el);
    let shown = '';
    let loading = false;

    async function load(force) {
      if (loading && !force) return;
      loading = true;
      try {
        data = await get('/api/servers');
        redraw(force);
      } catch (e) {
        if (!data) clear(body).append(h('div', { class: 'banner crit' }, icon('alert'), e.message));
      } finally { loading = false; }
    }

    function redraw(force) {
      if (!data) return;
      const now = JSON.stringify([data, bmc.key()]);
      if (force || now !== shown) { shown = now; draw(); }
    }

    async function act(path, params) {
      try {
        const res = await post(`/api/servers/${path}`, params);
        if (res.message) toast(res.message);
        await load(true);
        return true;
      } catch (e) { toast(e.message, 'crit'); return false; }
    }

    function draw() {
      clear(body);
      const pairing = data.pairing.filter((p) => !install.its(p.mac));
      if (pairing.length) body.append(pairingCard(pairing));
      const empty = bmc.empty();
      if (!data.servers.length) {
        body.append(h('section', { class: 'card' },
          head('services', 'Connect a server'),
          h('p', { class: 'muted' }, 'A server with Ubuntu Server 26.04 gets a small additional program. Then this page shows how it is doing, you can switch it on and off from here, and it switches itself off when nobody and no program needs it any more.'),
          h('p', { class: 'muted' }, 'Does it have a remote management such as iLO or iDRAC? Then the router installs Ubuntu Server on it by itself while it is still empty. Without one, you only have to switch it on and choose the network as its boot device.'),
          buttons(false)));
      } else {
        body.append(buttons(true));
      }
      body.append(h('div', { class: 'servers' }, data.servers.map(card), empty.map(bmc.emptyCard)));
    }

    function buttons(end) {
      return h('div', { class: `row ${end ? 'end' : ''}` },
        h('button', { class: 'btn', onclick: () => bmc.add() }, icon('plus'), 'Add an empty server'),
        h('button', { class: 'btn', onclick: () => install.add() }, icon('download'), 'Install over the network'),
        h('button', { class: 'btn primary', onclick: setup }, icon('plus'), 'Connect a server'));
    }

    // --- Connecting ---
    function pairingCard(pairing) {
      return h('section', { class: 'card' }, head('plus', 'A server wants to connect'),
        h('div', { class: 'grid tight' }, pairing.map((p) => h('div', { class: 'pair-request' },
          h('div', { class: 'row' },
            h('div', { class: 'spacer' },
              h('div', { class: 'cell-main' }, p.hostname || 'Server'),
              h('div', { class: 'muted small mono' }, p.mac),
              h('div', { class: 'muted small' }, [p.model, p.os].filter(Boolean).join(' · '))),
            h('div', { class: 'pair-code' }, p.code)),
          h('p', { class: 'small' }, 'Is this the same code as on the screen of the server?'),
          h('div', { class: 'row end' },
            h('button', { class: 'btn', onclick: () => act('reject', { id: p.id }) }, 'No, reject'),
            h('button', { class: 'btn primary', onclick: () => connect(p) }, icon('check'), 'Yes, connect it'))))));
    }

    // The code is right. Now: what is this server for? A choice made while starting the boot medium is filled in.
    async function connect(p) {
      const pre = data.preset;
      let free = [];
      try { free = (await get('/api/bmc')).list.filter((b) => !b.server); } catch { /* then without */ }
      const old = data.servers.find((s) => s.id === p.replaces);
      const v = pre ? { shutdown: pre.shutdown, ...pre.tasks } : old ? { shutdown: old.shutdown, ...old.jobs, jobs: !!old.jobs, console: old.console } : {};
      const form = taskForm({ ...v, ...(p.backup && { backup_path: p.backup }) }, { holdsBackups: !!p.backup });
      return formDialog({
        title: 'What is this server for?', submit: 'Connect', wide: true,
        text: old ? `${t('This computer is already connected, it was probably installed anew. It takes the place of')} ${old.name}.` : 'Everything can be changed later.',
        fields: [
          { name: 'name', label: 'Name', value: pre?.name || old?.name || (p.hostname || 'Server').split('.')[0], required: true },
          { type: 'element', element: form.el },
          !old?.bmc && free.length > 0 && { name: 'bmc', label: 'Its remote management', type: 'select', value: free.some((b) => b.id === pre?.bmc) ? pre.bmc : '', options: [
            { value: '', label: 'None' }, ...free.map((b) => ({ value: b.id, label: b.name }))] },
        ].filter(Boolean),
        onSubmit: async (f) => {
          toast((await post('/api/servers/pair', { id: p.id, code: p.code, name: f.name, bmc: f.bmc || '', ...form.value() })).message);
          await load(true);
        },
      });
    }

    async function setup() {
      let script;
      try { script = (await get('/api/servers/script')).script; } catch (e) { toast(e.message, 'crit'); return; }
      const command = `sudo sh <<'VRSERVER'\n${script}VRSERVER\n`;
      // As value, not as text: text runs through the translation, which must not touch the command
      const area = h('textarea', { class: 'input mono', rows: 8, readonly: true, spellcheck: 'false', value: command });
      const dlg = h('dialog', { class: 'wide' },
        h('div', { class: 'dialog-body' },
          h('h2', null, 'Connect a server'),
          h('p', null, '1. Run this command on the server. It installs the package vanilla-server from the package source of this router. Updates then come by themselves.'),
          area,
          h('div', { class: 'row mt' }, h('button', { class: 'btn', type: 'button', onclick: async () => {
            try { await navigator.clipboard.writeText(command); } catch { area.select(); document.execCommand('copy'); }
            toast('Copied.');
          } }, 'Copy command')),
          h('p', { class: 'mt' }, '2. The server shows a code at the end. The same code then appears on this page. You confirm it here and choose what the server is for.')),
        h('div', { class: 'dialog-foot' }, h('button', { class: 'btn', onclick: () => dlg.close() }, 'Close')));
      dlg.addEventListener('close', () => dlg.remove());
      document.body.append(dlg);
      dlg.showModal();
    }

    // --- One server ---
    function card(s) {
      const r = s.report;
      const hh = r?.health;
      const b = bmc.of(s.id);
      // The remote management sees a server that runs without vanilla-server answering: it is starting, or it hangs
      const silent = !s.online && !s.waking && !s.going && bmc.isOn(b);
      const status = s.waking ? badge('being switched on', 'warn')
        : s.going ? badge('switching off', 'warn')
          : s.online ? badge('switched on', 'ok') : silent ? badge('on, but does not answer yet', 'warn') : badge('switched off or not reachable');
      const panel = s.online && hh && panels.of(s);
      return h('section', { class: 'card' },
        h('div', { class: 'card-head' }, h('h2', null, s.name), status),
        b && bmc.notes(b),
        s.wake_failed && banner('warn', 'The server did not answer. Is Wake-on-LAN turned on in its BIOS, and is it connected to power and network?'),
        r?.error && s.online && banner('crit', r.error),
        s.online && r && hh.wol === 'off' && !b && banner('warn', 'Wake-on-LAN is off on this server. The router could not switch it on again.'),
        s.online && !s.mac && !b && banner('warn', 'The router does not know the MAC address of this server and cannot switch it on. Please enter it under "Edit".'),
        s.setup && banner('warn', h('div', null, t('This server still has to be set up for its tasks. Please run on it:'), ' ', h('code', { class: 'mono' }, 'sudo vr-server setup'))),
        s.online && r && why(s, r),
        !s.online && s.seen && h('p', { class: 'muted' }, `Last seen: ${fmt.date(s.seen)}`),
        hh && (s.online
          ? h('div', { class: `server-body ${panel ? '' : 'one'}` }, panel, details(s, r, hh))
          : h('details', { class: 'server-details', open: open.has(s.id), ontoggle: (e) => { e.target.open ? open.add(s.id) : open.delete(s.id); } }, h('summary', null, 'Details'), details(s, r, hh))),
        h('div', { class: 'row mt' },
          s.online
            ? [h('button', { class: 'btn', onclick: () => off(s) }, icon('power'), 'Switch off'),
              s.hold
                ? h('button', { class: 'btn', onclick: () => act('hold', { id: s.id, minutes: 0 }) }, icon('clock'), 'No longer keep on')
                : h('button', { class: 'btn', onclick: () => hold(s) }, icon('clock'), 'Keep on …'),
              s.console && h('button', { class: 'btn', disabled: !r?.tasks?.console, title: r?.tasks?.console ? null : 'The console has to be allowed on the server first: sudo vr-server setup', onclick: () => openServerConsole(s) }, icon('terminal'), 'Console')]
            : silent
              ? h('button', { class: 'btn', onclick: () => bmc.off(b) }, icon('power'), 'Switch off')
              : h('button', { class: 'btn primary', disabled: s.waking || (!s.mac && !b), onclick: () => act('wake', { id: s.id }) }, icon('power'), 'Switch on'),
          h('div', { class: 'spacer' }),
          !b && h('button', { class: 'btn', onclick: () => bmc.add(s) }, icon('plus'), 'Remote management'),
          iconBtn('edit', 'Edit', () => edit(s)),
          iconBtn('trash', 'Remove', async () => {
            if (await confirmDialog({ title: 'Remove this server?', text: 'The router and the server forget each other. The server keeps running and no longer switches itself off. Saved jobs for it are deleted, nothing on the server is.', confirm: 'Remove', danger: true })) act('remove', { id: s.id });
          })),
        b && bmc.part(b));
    }

    // Why it is on, and when it goes off: the question the whole page is about
    function why(s, r) {
      const rs = r.reasons || [];
      if (rs.length) {
        return h('div', null, h('strong', null, 'Needed at the moment'),
          rs.map((x) => h('div', { class: 'row' }, h('span', { class: `dot ${x.kind === 'unknown' ? 'warn' : 'ok'}` }), reasonText(x))));
      }
      return h('p', null, t('Nothing needs this server at the moment.'), ' ',
        t(r.stay ? STAY[r.stay] || STAY.never : r.off_in < 60 ? 'It switches itself off now.' : `It switches itself off in ${Math.ceil(r.off_in / 60)} min.`));
    }

    function reasonText(x) {
      const d = x.kind === 'hold' ? fmt.date(x.detail) : x.detail;
      return h('span', null, t(REASON[x.kind] || 'Another reason'), d && h('span', { class: 'muted' }, x.kind === 'hold' ? ` ${d}` : `: ${d}`));
    }

    function details(s, r, x) {
      const vols = (x.volumes || []).filter((v) => v.total > 0 || v.state);
      return h('dl', { class: 'kv' },
        kv('Tasks', h('div', { class: 'row' }, s.backup && h('a', { href: '#/backup' }, badge('Backup', 'ok')), s.jobs && badge('Processing', 'ok'), s.jobs?.docker && badge('Containers'), s.console && badge('Console'), !s.backup && !s.jobs && !s.console && '–')),
        kv('Mode', modeLabel(s.shutdown)),
        vols.map((v) => kv(h('span', { class: 'mono' }, v.name), h('div', null,
          h('div', { class: 'row' }, v.total > 0 && `${fmt.bytes(v.free)} ${t('free of')} ${fmt.bytes(v.total)}`, v.state && badge(v.state, v.bad ? 'crit' : 'ok')),
          v.total > 0 && meter(1 - v.free / v.total)))),
        kv('Updates', h('div', { class: 'row' },
          x.updates < 0 ? 'unknown' : x.updates === 0 ? 'none waiting' : t(`${x.updates} waiting`), x.security > 0 && badge(`${x.security} for security`, 'warn'),
          x.restart && badge('restart needed', 'warn'))),
        s.online && kv('Running for', fmt.duration(x.uptime)),
        kv('System', x.os),
        kv('vanilla-server', h('span', { class: 'mono' }, r.version)));
    }

    async function off(s) {
      const rs = s.report?.reasons || [];
      const ok = await confirmDialog({
        title: rs.length ? 'Switch the server off anyway?' : 'Switch the server off?', confirm: 'Switch off', danger: true,
        text: rs.length ? 'It is needed at the moment. This work is interrupted:' : `${s.name} is shut down.`,
        details: rs.length > 0 && h('div', null, rs.map((x) => h('div', { class: 'row' }, h('span', { class: 'dot warn' }), reasonText(x)))),
      });
      if (ok) act('off', { id: s.id, force: rs.length > 0 });
    }

    function hold(s) {
      const now = Date.now();
      return formDialog({
        title: 'Keep the server on', submit: 'Keep on', text: 'Until then the server does not switch itself off.',
        fields: [{ name: 'minutes', label: 'For', type: 'select', value: '180', options: [
          { value: '60', label: '1 hour' }, { value: '180', label: '3 hours' }, { value: '720', label: '12 hours' },
          { value: '1440', label: '1 day' }, { value: '4320', label: '3 days' }, { value: '10080', label: '7 days' }] }],
        onSubmit: async (f) => {
          await post('/api/servers/hold', { id: s.id, minutes: +f.minutes });
          toast(`The server stays on until ${fmt.date(new Date(now + f.minutes * 60e3))}.`);
          await load(true);
        },
      });
    }

    function edit(s) {
      const form = taskForm({ shutdown: s.shutdown, backup_path: s.backup_path, jobs: !!s.jobs, ...s.jobs, console: s.console }, { holdsBackups: !!s.backup });
      return formDialog({
        title: 'Edit server', wide: true,
        fields: [
          { name: 'name', label: 'Name', value: s.name, required: true },
          { name: 'mac', label: 'MAC address', value: s.mac, hint: 'For switching it on over the network.' },
          { type: 'element', element: form.el },
          { name: 'grace', label: 'Minutes without work before it switches off', type: 'number', value: s.grace, required: true, hint: 'Somebody signed in, open files, running programs with a lock, jobs, updates and backups always keep it on.' },
        ],
        onSubmit: async (f) => {
          toast((await post('/api/servers/set', { ...f, ...form.value(), id: s.id, grace: +f.grace })).message);
          await load(true);
        },
      });
    }

    const refresh = async () => { await load(); await install.load(); await panels.load(); await jobs.load(); await bmc.load(); };
    refresh();
    return every(3000, refresh);
  },
};

function banner(kind, text) { return h('div', { class: `banner ${kind}` }, icon(kind === 'crit' ? 'alert' : 'info'), h('div', null, text)); }
function head(ic, title) { return h('div', { class: 'card-head' }, h('span', { class: 'icon-badge' }, icon(ic)), h('h2', null, title)); }
function kv(k, v) { return [h('dt', null, k), h('dd', null, v)]; }
function iconBtn(ic, title, onclick) { return h('button', { class: 'btn sm icon', title, onclick }, icon(ic)); }
