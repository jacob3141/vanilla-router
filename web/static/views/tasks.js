// SPDX-License-Identifier: AGPL-3.0-or-later
// What a server is for and when it is on (PLAN.md 3.13.7). The same form is used when a server is provisioned, connected
// and edited. The tasks can be combined freely, the mode is independent of them.
import { h } from '../ui.js';

export const MODES = [
  { value: 'woken', label: 'On demand', text: 'The router switches it on when there is work. Without work it goes off again. If you switch it on yourself, it stays on.' },
  { value: 'always', label: 'Off whenever idle', text: 'Like "On demand", but it also goes off if you switched it on yourself.' },
  { value: 'never', label: 'Always on', text: 'It never switches itself off, for example because other devices use it all the time.' },
];

export const modeLabel = (v) => MODES.find((m) => m.value === v)?.label || v;

// v: { shutdown, backup, backup_path, jobs, folder, docker, parallel, console }. holdsBackups: it already is a backup server.
export function taskForm(v, { holdsBackups = false } = {}) {
  const group = `mode${Math.random()}`;
  const modes = MODES.map((m) => [m.value, h('input', { type: 'radio', name: group, checked: m.value === (v.shutdown || 'woken') }), m]);
  const input = (value, type = 'text') => h('input', { class: 'input', type, value, autocomplete: 'off', spellcheck: 'false' });
  const backup = h('input', { type: 'checkbox', checked: v.backup || holdsBackups, disabled: holdsBackups, onchange: show });
  const backupPath = input(v.backup_path || '/srv/router-backup');
  const jobs = h('input', { type: 'checkbox', checked: v.jobs, onchange: show });
  const folder = input(v.folder || '/srv/jobs');
  const parallel = input(v.parallel || 1, 'number');
  parallel.min = 1;
  parallel.max = 16;
  const docker = h('input', { type: 'checkbox', checked: v.docker });
  const console = h('input', { type: 'checkbox', checked: v.console });
  backupPath.disabled = holdsBackups;

  const field = (label, el, hint) => h('div', { class: 'field' }, h('label', null, label), el, hint && h('div', { class: 'hint' }, hint));
  const choice = (el, label, text) => h('label', { class: 'choice' }, el, h('div', null, h('div', { class: 'cell-main' }, label), h('div', { class: 'muted small' }, text)));
  const backupMore = h('div', { class: 'choice-more' },
    field('Folder for the backups', backupPath, holdsBackups ? 'It already holds backups. Time and content are set on the page Backup.' : 'Every night at 02:00, everything. Time and content can be changed on the page Backup.'));
  const jobsMore = h('div', { class: 'choice-more' },
    field('Folder for the jobs', folder, 'The only data on the server that jobs can reach. It must not contain the backups.'),
    field('Jobs at the same time', parallel),
    choice(docker, 'Also run containers', 'Installs Docker on the server, from Ubuntu universe. Needed for images, for example for rendering.'));

  function show() {
    backupMore.classList.toggle('hidden', !backup.checked);
    jobsMore.classList.toggle('hidden', !jobs.checked);
  }
  show();

  const el = h('div', null,
    h('h3', { class: 'sub form-section' }, 'Tasks'),
    h('div', { class: 'choice-list' },
      h('div', null, choice(backup, 'Backup', 'The router keeps copies of its settings, file share and containers there.'), backupMore),
      h('div', null, choice(jobs, 'Processing', 'The server does work that the router hands to it: programs, builds, rendering.'), jobsMore),
      choice(console, 'Console', 'Work on the server from this page. It shows the login prompt of the server, signing in needs a user and password there.')),
    h('h3', { class: 'sub form-section' }, 'Mode'),
    h('div', { class: 'choice-list' }, modes.map(([, radio, m]) => choice(radio, m.label, m.text))));

  return {
    el,
    value: () => ({
      shutdown: modes.find(([, radio]) => radio.checked)[0],
      tasks: { backup: backup.checked, backup_path: backupPath.value.trim(), jobs: jobs.checked, folder: folder.value.trim(), docker: docker.checked, parallel: +parallel.value || 1, console: console.checked },
    }),
  };
}
