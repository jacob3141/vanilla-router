// SPDX-License-Identifier: AGPL-3.0-or-later
// Servers with the package vanilla-server (PLAN.md 3.13): how they are doing, switch on and off, connect a new one.
import { t } from '../i18n.js';
import { h, clear, icon, toast, badge, fmt, confirmDialog, formDialog, every } from '../ui.js';
import { get, post } from '../api.js';
import { managementSection } from './bmc.js';

const REASON = {
  lock: 'A program is working', login: 'Somebody is signed in', files: 'Open files on the share', updates: 'Updates are being installed',
  disks: 'The disks are being checked', hold: 'Stay on until', router: 'The router is working with this server', unknown: 'Could not be checked',
};
const STAY = {
  manual: 'It stays on because the router did not switch it on.',
  never: 'It stays on because it is never to switch itself off.',
  forbidden: 'It stays on because switching off is forbidden on the server itself.',
  'no-orders': 'It is still waiting for its settings.',
};
const SHUTDOWN = [
  { value: 'woken', label: 'Only if the router switched it on' },
  { value: 'always', label: 'Always when nothing needs it' },
  { value: 'never', label: 'Never by itself' },
];

export default {
  title: 'Servers',
  subtitle: 'Other computers in your home network: switch them on when needed, off when idle',
  render(root) {
    const body = h('div');
    let data = null;
    const management = managementSection(() => data?.servers || []);
    root.append(body, management.el);
    let shown = '';
    let loading = false;

    async function load(force) {
      if (loading && !force) return;
      loading = true;
      try {
        data = await get('/api/servers');
        const now = JSON.stringify(data);
        if (force || now !== shown) { shown = now; draw(); }
      } catch (e) {
        if (!data) clear(body).append(h('div', { class: 'banner crit' }, icon('alert'), e.message));
      } finally { loading = false; }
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
      if (data.pairing.length) body.append(pairingCard());
      if (!data.servers.length) {
        body.append(h('section', { class: 'card mt' },
          head('services', 'Connect a server'),
          h('p', { class: 'muted' }, 'A server with Ubuntu Server 26.04 gets a small additional program. Then this page shows how it is doing, you can switch it on and off from here, and it switches itself off when nobody and no program needs it any more.'),
          h('button', { class: 'btn primary', onclick: setup }, icon('plus'), 'Connect a server')));
        return;
      }
      body.append(
        h('div', { class: 'row end mt' }, h('button', { class: 'btn primary', onclick: setup }, icon('plus'), 'Connect a server')),
        h('div', { class: 'grid cols-2 mt' }, data.servers.map(card)));
    }

    // --- Connecting ---
    function pairingCard() {
      return h('section', { class: 'card' }, head('plus', 'A server wants to connect'),
        h('div', { class: 'grid tight' }, data.pairing.map((p) => h('div', { class: 'pair-request' },
          h('div', { class: 'row' },
            h('div', { class: 'spacer' },
              h('div', { class: 'cell-main' }, p.hostname || 'Server'),
              h('div', { class: 'muted small mono' }, p.mac),
              h('div', { class: 'muted small' }, [p.model, p.os].filter(Boolean).join(' · '))),
            h('div', { class: 'pair-code' }, p.code)),
          h('p', { class: 'small' }, 'Is this the same code as on the screen of the server?'),
          h('div', { class: 'row end' },
            h('button', { class: 'btn', onclick: () => act('reject', { id: p.id }) }, 'No, reject'),
            h('button', { class: 'btn primary', onclick: () => act('pair', { id: p.id, code: p.code }) }, icon('check'), 'Yes, connect it'))))));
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
          h('p', { class: 'mt' }, '2. The server shows a code at the end. The same code then appears on this page, and you confirm it here.')),
        h('div', { class: 'dialog-foot' }, h('button', { class: 'btn', onclick: () => dlg.close() }, 'Close')));
      dlg.addEventListener('close', () => dlg.remove());
      document.body.append(dlg);
      dlg.showModal();
    }

    // --- One server ---
    function card(s) {
      const r = s.report;
      const hh = r?.health;
      const status = s.waking ? badge('being switched on', 'warn')
        : s.going ? badge('switching off', 'warn')
          : s.online ? badge('switched on', 'ok') : badge('switched off or not reachable');
      return h('section', { class: 'card' },
        h('div', { class: 'card-head' }, h('span', { class: 'icon-badge' }, icon('services')), h('h2', null, s.name), status),
        s.wake_failed && banner('warn', 'The server did not answer. Is Wake-on-LAN turned on in its BIOS, and is it connected to power and network?'),
        r?.error && s.online && banner('crit', r.error),
        s.online && r && hh.wol === 'off' && !s.bmc && banner('warn', 'Wake-on-LAN is off on this server. The router could not switch it on again.'),
        s.online && !s.mac && !s.bmc && banner('warn', 'The router does not know the MAC address of this server and cannot switch it on. Please enter it under "Edit".'),
        s.online && r && why(s, r),
        !s.online && s.seen && h('p', { class: 'muted' }, `Last seen: ${fmt.date(s.seen)}`),
        hh && details(s, r, hh),
        h('div', { class: 'row mt' },
          s.online
            ? [h('button', { class: 'btn', onclick: () => off(s) }, icon('power'), 'Switch off'),
              s.hold
                ? h('button', { class: 'btn', onclick: () => act('hold', { id: s.id, minutes: 0 }) }, icon('clock'), 'No longer keep on')
                : h('button', { class: 'btn', onclick: () => hold(s) }, icon('clock'), 'Keep on …')]
            : h('button', { class: 'btn primary', disabled: s.waking || (!s.mac && !s.bmc), onclick: () => act('wake', { id: s.id }) }, icon('power'), 'Switch on'),
          h('div', { class: 'spacer' }),
          iconBtn('edit', 'Edit', () => edit(s)),
          iconBtn('trash', 'Remove', async () => {
            if (await confirmDialog({ title: 'Remove this server?', text: 'The router and the server forget each other. The server keeps running and no longer switches itself off. Nothing on it is deleted.', confirm: 'Remove', danger: true })) act('remove', { id: s.id });
          })));
    }

    // Why it is on, and when it goes off: the question the whole page is about
    function why(s, r) {
      const rs = r.reasons || [];
      if (rs.length) {
        return h('div', { class: 'mt' }, h('strong', null, 'Needed at the moment'),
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
      return h('dl', { class: 'kv mt' },
        s.online && kv('Load', `${fmt.num(x.load)} / ${x.cpus} CPUs`),
        s.online && x.mem_total > 0 && kv('Memory', `${fmt.bytes(x.mem_total - x.mem_free)} / ${fmt.bytes(x.mem_total)}`),
        vols.map((v) => kv(h('span', { class: 'mono' }, v.name), h('div', null,
          h('div', { class: 'row' }, v.total > 0 && `${fmt.bytes(v.free)} ${t('free of')} ${fmt.bytes(v.total)}`, v.state && badge(v.state, v.bad ? 'crit' : 'ok')),
          v.total > 0 && meter(1 - v.free / v.total)))),
        kv('Updates', h('div', { class: 'row' },
          x.updates < 0 ? 'unknown' : x.updates === 0 ? 'none waiting' : t(`${x.updates} waiting`), x.security > 0 && badge(`${x.security} for security`, 'warn'),
          x.restart && badge('restart needed', 'warn'))),
        s.online && kv('Running for', fmt.duration(x.uptime)),
        kv('System', x.os),
        kv('vanilla-server', h('span', { class: 'mono' }, r.version)),
        s.backup && kv('Backup server', h('a', { href: '#/backup' }, s.backup)));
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
      return formDialog({
        title: 'Edit server',
        fields: [
          { name: 'name', label: 'Name', value: s.name, required: true },
          { name: 'mac', label: 'MAC address', value: s.mac, hint: 'For switching it on over the network.' },
          { name: 'shutdown', label: 'Switch itself off', type: 'select', value: s.shutdown, options: SHUTDOWN, hint: 'Somebody signed in, open files, running programs with a lock, updates and backups always keep it on.' },
          { name: 'grace', label: 'Wait before that (minutes)', type: 'number', value: s.grace, required: true },
        ],
        onSubmit: async (f) => {
          toast((await post('/api/servers/set', { ...f, id: s.id, grace: +f.grace })).message);
          await load(true);
        },
      });
    }

    const refresh = async () => { await load(); await management.load(); };
    refresh();
    return every(3000, refresh);
  },
};

function banner(kind, text) { return h('div', { class: `banner ${kind}` }, icon(kind === 'crit' ? 'alert' : 'info'), h('div', null, text)); }
function head(ic, title) { return h('div', { class: 'card-head' }, h('span', { class: 'icon-badge' }, icon(ic)), h('h2', null, title)); }
function kv(k, v) { return [h('dt', null, k), h('dd', null, v)]; }
function iconBtn(ic, title, onclick) { return h('button', { class: 'btn sm icon', title, onclick }, icon(ic)); }
function meter(share) {
  const bar = h('span');
  bar.style.width = `${Math.round(share * 100)}%`;
  return h('div', { class: `meter ${share > 0.95 ? 'crit' : share > 0.85 ? 'warn' : ''}` }, bar);
}
