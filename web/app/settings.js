/*
 * Settings: the two sizes, images, capacity and timeouts in one form whose edited fields are marked and wait in the save bar; the
 * Cloudflare tunnel (the Z-Dash server's tunnel settings, mountTunnel); the password (its mountPassword); the version.
 */
import { mountTunnel } from '/z-dash/server/tunnel.js';
import { mountPassword } from '/z-dash/server/password.js';
import * as api from './api.js';
import { ctx } from './main.js';
import {
  $, $$, M, esc, icon, head, toast, toastError, showFieldErrors, clearErrors,
} from './ui.js';

const DS = window.DS;
const savebar = DS.overlay.savebar($('#savebar'), { focusTarget: () => $('#settings-form input') });
const CHANGED = '<span class="ds-field__changed ds-sr"> (changed)</span>';

/* Numbers of the settings: the unit shown and how many stored units one shown unit is. */
const NUMBERS = {
  capacity: [
    ['reservePct', 'Kept for the system', '%', 1, 'A share of every worker\'s CPUs and memory that is never counted as free for a job.'],
    ['jobCpus', 'CPUs a job sees', 'CPUs', 1, 'How many CPUs of a worker a job sees and may use, so that build tools and tests start as many processes on every worker; never fewer than its size asks for. 0 shows it all CPUs of the worker. On a pool, it has those of the machine.'],
    ['cpuSettleSec', 'A new runner holds its CPUs for', 'seconds', 1, 'After its job began. A runner that has just started causes no load yet, so the CPUs of its size stay taken until its job begins and are then let go evenly over this time; afterwards its real load counts, but at least half its size.'],
    ['reserveMemMb', 'Memory kept on top', 'GB', 1024, 'Memory every worker keeps for itself in addition to the share above.'],
    ['minDiskFreeMb', 'Least free disk', 'GB', 1000, 'Below this a worker takes no jobs until the janitor has freed space.'],
  ],
  timeouts: [
    ['startTimeoutSec', 'A runner must connect within', 'seconds', 1, 'Otherwise it is removed and the job gets a new one, if possible on another worker.'],
    ['idleTimeoutSec', 'An idle runner is removed after', 'minutes', 60, 'A runner whose job was cancelled or taken by another runner.'],
    ['spareGraceSec', 'A runner without a job is kept for', 'seconds', 1, 'Gives GitHub time to hand it a job of the same size before it goes.'],
    ['jobTimeoutSec', 'A job may run at most', 'hours', 3600, 'Then its runner is removed, like the limit of GitHub\'s own runners.'],
    ['noOvertakeSec', 'A waiting job is not overtaken after', 'minutes', 60, 'Smaller jobs may start before a large one that does not fit yet, but only this long.'],
    ['failureThreshold', 'A worker pauses after', 'failed starts', 1, 'In a row. CI-Plane tests it every 30 seconds and takes it back by itself.'],
    ['historyDays', 'Keep finished jobs and events for', 'days', 1, 'Older history is deleted.'],
  ],
};

const state = { saved: null };

function numberField([key, label, unit, scale, hint], s) {
  const value = s[key] / scale;
  const shown = Number.isInteger(value) ? String(value) : value.toFixed(2).replace(/0+$/, '');
  return `<div class="ds-field"><label class="ds-field__label" for="set-${key}">${label}${CHANGED}</label>` +
    `<div class="ds-input-group"><input class="ds-input" id="set-${key}" name="${key}" type="number" inputmode="decimal" step="any" min="0" data-field="${key}" data-scale="${scale}" value="${shown}" aria-describedby="set-${key}-hint">` +
    `<span class="ds-input-group__suffix" aria-hidden="true">${unit}</span></div>` +
    `<small class="ds-field__hint" id="set-${key}-hint">${hint}</small></div>`;
}

function textField(key, label, hint, s) {
  return `<div class="ds-field"><label class="ds-field__label" for="set-${key}">${label}${CHANGED}</label>` +
    `<input class="ds-input" id="set-${key}" name="${key}" autocomplete="off" spellcheck="false" data-field="${key}" value="${esc(s[key])}" aria-describedby="set-${key}-hint">` +
    `<small class="ds-field__hint" id="set-${key}-hint">${hint}</small></div>`;
}

/* The two sizes, in this order; only what a job of each needs can change. */
const SIZES = [
  ['Standard job', 'Every job without the label large.'],
  ['Large job', 'A job with the label <code>large</code> in runs-on.'],
];

function sizeField(i, key, label, value, unit, scale) {
  const id = `size-${i}-${key}`;
  return `<div class="ds-field"><label class="ds-field__label" for="${id}">${label}${CHANGED}</label>` +
    `<div class="ds-input-group"><input class="ds-input" id="${id}" type="number" step="0.5" min="0.5" inputmode="decimal" data-field="sizes.${i}.${key}" data-size="${i}" data-size-key="${key}" data-scale="${scale}" value="${value / scale}">` +
    `<span class="ds-input-group__suffix" aria-hidden="true">${unit}</span></div></div>`;
}

function sizesHtml(s) {
  return s.sizes.map((z, i) => {
    const [title, text] = SIZES[i] || [esc(z.name), ''];
    const also = z.aliases && z.aliases.length ? ` Also: ${z.aliases.map((a) => `<code>${esc(a)}</code>`).join(', ')}.` : '';
    return `<fieldset class="ds-fieldset ds-fieldset--outlined"><legend class="ds-fieldset__legend">${title}</legend><p class="ds-fieldset__hint">${text}${also}</p>` +
      `<div class="ds-form-grid ds-form-grid--2">${sizeField(i, 'cpus', 'CPUs that must be free', z.cpus, 'CPUs', 1)}${sizeField(i, 'memMb', 'Memory set aside', z.memMb, 'GB', 1024)}</div></fieldset>`;
  }).join('');
}

function formHtml(s) {
  return '<form class="ds-stack ds-stack--page" id="settings-form" novalidate>' +
    '<section class="ds-card" aria-labelledby="sizes-title"><h2 class="ds-card__title" id="sizes-title">Sizes</h2>' +
      `<p class="ds-muted">There are two sizes. A job is standard unless its runs-on has the label <code>large</code>, like <code>runs-on: [self-hosted, ${esc(s.baseLabel)}, large]</code>. ` +
        'On a worker, the size says how many CPUs must be free for the job to start and how much memory must be there; what then stays set aside follows what jobs really need. Neither is a limit: a job may use more CPUs (up to <em>CPUs a job sees</em>) and more memory while the other jobs leave it room. On a pool, it picks the machine.</p>' +
      `<div class="ds-grid-2">${sizesHtml(s)}</div>` +
    '</section>' +
    '<section class="ds-card" aria-labelledby="runner-title"><h2 class="ds-card__title" id="runner-title">Runner</h2>' +
      textField('runnerImage', 'Runner image', 'GitHub\'s official runner with the browser libraries, Node, Go and the job cache. Build an image of your own on it, so that it has them too.', s) +
      `<details class="ds-collapsible ds-disclosure"><summary>Advanced${icon('chevronDown', 20, 'ds-chevron')}</summary><div class="ds-disclosure__body ds-stack">` +
        textField('dindImage', 'Docker image', 'The Docker daemon each job gets for itself.', s) +
        textField('mirrorImage', 'Registry mirror image', 'Keeps images of Docker Hub on every worker. How much it may hold is part of the cache of each worker (Workers, Edit).', s) +
        textField('baseLabel', 'Label of CI-Plane', 'The label in runs-on that sends a job to CI-Plane. Every workflow uses it: change it only together with them.', s) +
      '</div></details>' +
    '</section>' +
    '<div class="ds-grid-2">' +
      `<section class="ds-card" aria-labelledby="cap-title"><h2 class="ds-card__title" id="cap-title">Capacity and disk</h2>${NUMBERS.capacity.map((f) => numberField(f, s)).join('')}</section>` +
      `<section class="ds-card" aria-labelledby="time-title"><h2 class="ds-card__title" id="time-title">Timeouts and limits</h2>${NUMBERS.timeouts.map((f) => numberField(f, s)).join('')}</section>` +
    '</div>' +
    '</form>';
}

/* The tunnel and the password are the shell's; these hold them while the view shows. */
let tunnel = null;
let password = null;

function unmount() {
  if (tunnel) tunnel.destroy();
  if (password) password.destroy();
  tunnel = null;
  password = null;
}

function passwordHtml() {
  if (ctx.session.open) return '<h2 class="ds-card__title">Password</h2><p class="ds-muted">The demo has no password: everybody who opens it is signed in.</p>';
  return '<h2 class="ds-card__title" id="pw-title">Password</h2><div id="cp-password"></div>';
}

/* ── The form ─────────────────────────────────────────────────────── */

function takeSaved(settings) {
  state.saved = settings;
}

/* The fields of the form that are saved: the named ones and the sizes. */
const FIELDS = '[name][data-field], [data-size]';

/* A field's value as typed, and as saved: text and number fields, check boxes, selects. */
const SELECT = (input) => input.tagName === 'SELECT';
const typed = (input) => (input.type === 'checkbox' ? input.checked : input.value);
function initial(input) {
  if (input.type === 'checkbox') return input.defaultChecked;
  if (SELECT(input)) return ([...input.options].find((o) => o.defaultSelected) || input.options[0] || { value: '' }).value;
  return input.defaultValue;
}

/** Makes what a field shows its saved value, so Discard returns to it. */
function settle(input) {
  if (input.type === 'checkbox') input.defaultChecked = input.checked;
  else if (SELECT(input)) for (const o of input.options) o.defaultSelected = o.selected;
  else input.defaultValue = input.value;
}

/** Puts a field back to its saved value. */
function restore(input) {
  if (input.type === 'checkbox') input.checked = input.defaultChecked;
  else if (SELECT(input)) input.value = initial(input);
  else input.value = input.defaultValue;
}

/** Renders the form anew from saved settings. */
function renderForm(settings) {
  DS.dom.morphHtml($('#settings-slot'), formHtml(settings));
}

/** The settings as the form shows them now. */
function collect() {
  const s = { ...state.saved };
  for (const input of $$('#settings-form [name][data-field]')) {
    const scale = Number(input.getAttribute('data-scale') || 0);
    if (input.type === 'checkbox') s[input.name] = input.checked;
    else s[input.name] = scale ? Math.round(Number(input.value) * scale) : input.value.trim();
  }
  // Without aliases: the server keeps the labels of earlier versions as they are.
  s.sizes = state.saved.sizes.map(({ name, cpus, memMb }) => ({ name, cpus, memMb }));
  for (const input of $$('#settings-form [data-size]')) {
    const z = s.sizes[Number(input.getAttribute('data-size'))];
    const scale = Number(input.getAttribute('data-scale'));
    if (z) z[input.getAttribute('data-size-key')] = scale === 1 ? Number(input.value) : Math.round(Number(input.value) * scale);
  }
  return s;
}

/** Marks edited fields and shows the save bar while anything differs from what is saved. */
function syncChanges() {
  const form = $('#settings-form');
  if (!form) return;
  let changed = 0;
  for (const input of $$(FIELDS, form)) {
    const differs = typed(input) !== initial(input);
    input.closest('.ds-field').classList.toggle('ds-field--changed', differs);
    if (differs) changed += 1;
  }
  if (!changed) {
    savebar.hide();
    return;
  }
  savebar.update(() => { $('#savebar-text').textContent = changed === 1 ? '1 unsaved change' : `${changed} unsaved changes`; });
  savebar.show();
}

async function save(event) {
  event.preventDefault();
  if (!savebar.shown) return;
  const form = $('#settings-form');
  clearErrors(form);
  const next = collect();
  let r;
  try {
    r = await M.busy($('#savebar-save'), () => api.put('/api/settings', next));
  } catch (error) {
    const first = showFieldErrors(form, error.fields);
    if (error.fields && error.fields.sizes) toast(error.fields.sizes, { kind: 'error', key: 'settings' });
    else if (!first) toastError(error, 'settings');
    DS.overlay.announce(error.message, { assertive: true });
    return;
  }
  takeSaved(r.settings);
  renderForm(r.settings);
  // The saved values are the fields' new defaults, so Discard returns to them.
  for (const input of $$(FIELDS, $('#settings-form'))) settle(input);
  syncChanges();
  DS.overlay.closeToasts(null, { key: 'settings' });
  toast('Settings saved. They apply from the next job on.');
}

$('#savebar-discard').addEventListener('click', () => {
  if (!state.saved) return;
  takeSaved(state.saved);
  renderForm(state.saved);
  for (const input of $$(FIELDS, $('#settings-form'))) restore(input);
  clearErrors($('#settings-form'));
  syncChanges();
});

/* ── The view ─────────────────────────────────────────────────────── */

export default {
  title: 'Settings',
  async load() {
    return api.get('/api/settings');
  },

  html(d) {
    takeSaved(d.settings);
    return head('Settings', 'Changes to sizes, images and limits wait in the bar at the bottom until you save them; they apply from the next job on.') +
      `<div id="settings-slot">${formHtml(d.settings)}</div>` +
      '<section class="ds-card" id="tunnel-card" aria-labelledby="tunnel-title"><h2 class="ds-card__title" id="tunnel-title">Cloudflare tunnel</h2>' +
        '<p class="ds-muted">GitHub reaches CI-Plane through the tunnel to hand it jobs, and Cloudflare Access lets only the people you name open this page from outside. Without it, CI-Plane is reachable on your network only.</p>' +
        '<div id="cp-tunnel"></div></section>' +
      '<div class="ds-grid-2">' +
        `<section class="ds-card" id="password-card">${passwordHtml()}</section>` +
      '<section class="ds-card"><h2 class="ds-card__title">About</h2>' +
        `<ul class="ds-kv-list"><li><span>Version</span><strong>${esc(d.version)}</strong></li>` +
        `<li><span>Signed in</span><strong>${esc(ctx.session.open ? 'Demo' : ctx.session.via === 'tunnel' ? `${ctx.session.email}, through Cloudflare Access` : 'Admin, with the password')}</strong></li></ul>` +
        '<nav class="ds-card__links" aria-label="About CI-Plane">' +
          `<a class="ds-btn ds-btn--text ds-card__link" href="https://github.com/saschazesiger/CI-Plane#readme" target="_blank" rel="noopener">Documentation${icon('external', 16)}</a>` +
          `<a class="ds-btn ds-btn--text ds-card__link" href="https://github.com/saschazesiger/CI-Plane/issues" target="_blank" rel="noopener">Report a problem${icon('external', 16)}</a>` +
          `<a class="ds-btn ds-btn--text ds-card__link" href="#/setup">Setup assistant${icon('arrowRight', 16)}</a></nav>` +
      '</section></div>';
  },

  mount() {
    // The tunnel follows its own state (and the "cloudflare" notices); the view only places it.
    unmount();
    tunnel = mountTunnel($('#cp-tunnel'), { name: ctx.session.name, level: 3 });
    if ($('#cp-password')) password = mountPassword($('#cp-password'), ctx.session);
    const section = ctx.params.get('section');
    if (section === 'cloudflare') $('#tunnel-card').scrollIntoView({ block: 'start' });
  },

  leave() {
    savebar.hide();
    unmount();
  },

  on(type, event) {
    const t = event.target;
    if (type === 'submit') {
      if (t.id === 'settings-form') save(event);
      return;
    }
    if (type === 'input' || type === 'change') {
      if (t.closest('#settings-form')) syncChanges();
      return;
    }
  },
};
