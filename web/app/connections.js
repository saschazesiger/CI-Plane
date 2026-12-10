/*
 * Connections: what the pools use at their providers. Two kinds, in one
 * list: the API token of an organisation or a person at a provider, as the
 * provider's description asks for it, and the GitHub accounts for runners,
 * whose private repositories pools start from. Those are kept apart from the
 * repository integration: their app only starts and writes the relay files,
 * and CI-Plane runs no jobs of theirs.
 */
import * as api from './api.js';
import { ctx } from './main.js';
import { about, offered, glyph, tokenFields, reloadPools } from './providers.js';
import { $, M, esc, icon, chip, busyButton, alertHtml, toast, toastError, setError, showFieldErrors, clearErrors, field, radio } from './ui.js';

const DS = window.DS;
const accounts = () => (ctx.data && ctx.data.runnerAccounts) || [];
const refresh = () => ctx.refresh(new Set(['state']));


/* ── The list ─────────────────────────────────────────────────────── */

/** A row of either kind: actions are [icon, what it does, attributes or a link]. */
function rowHtml({ key, mark, name, tag, meta, state, actions }) {
  const action = ([name2, text, attrs]) => (attrs.startsWith('href')
    ? `<a class="ds-btn ds-btn--quiet ds-btn--icon" ${attrs} aria-label="${esc(`${text}: ${name}`)}" data-tip="${esc(text)}">${icon(name2, 18)}</a>`
    : `<button class="ds-btn ds-btn--quiet ds-btn--icon" type="button" ${attrs} aria-label="${esc(`${text}: ${name}`)}" data-tip="${esc(text)}">${icon(name2, 18)}</button>`);
  return `<li class="ds-list__item" data-ds-key="${key}"><span class="ds-list__media" aria-hidden="true">${mark}</span>` +
    `<span class="ds-list__text"><span class="ds-list__title">${esc(name)} <span class="ds-tag ds-tone-neutral">${esc(tag)}</span></span>` +
    `<span class="ds-list__meta">${esc(meta.filter(Boolean).join(' · '))}</span></span>` +
    `<span class="cp-col-status">${state}</span><span class="ds-list__actions">${actions.map(action).join('')}</span></li>`;
}

const usedBy = (pools) => ((pools || []).length ? `used by ${pools.join(', ')}` : 'no pool yet');

function connectionRow(c) {
  const a = about(c.kind);
  const name = c.name || c.externalId;
  return rowHtml({ key: `c${c.id}`, mark: glyph(a), name, tag: a.connection?.label || a.label,
    meta: [c.externalId === name ? '' : c.externalId, (c.scopes || []).join(', '), usedBy(c.pools)], state: chip('ok', 'Connected', 'check'),
    actions: [...(a.connection?.url ? [['external', 'Open its tokens at the provider', `href="${esc(a.connection.url)}" target="_blank" rel="noopener"`]] : []),
      ['pencil', 'Rename or replace the token', `data-connection-edit="${c.id}" aria-haspopup="dialog"`], ['trash', 'Remove', `data-connection-remove="${c.id}"`]] });
}

function accountRow(a) {
  const org = a.ownerType === 'Organization';
  const state = !a.installationId ? ['warning', 'Not installed', 'alert'] : a.health.lastError ? ['error', 'Problem', 'alertCircle']
    : a.repos.length ? ['ok', 'Ready', 'check'] : ['warning', 'No repository', 'alert'];
  return rowHtml({ key: `a${a.id}`, mark: icon(org ? 'building' : 'user', 20), name: a.owner, tag: org ? 'Organisation on GitHub' : 'Personal account on GitHub',
    meta: [a.repos.map((r) => r.fullName + (r.private ? '' : ' (public)')).join(', ') || 'no repository yet', usedBy(a.pools)], state: chip(...state),
    actions: [['external', a.installationId ? 'Choose repositories on GitHub' : 'Install on GitHub', `href="${esc(a.installUrl)}"`],
      ['refresh', 'Read the repositories again', `data-account-sync="${a.id}"`], ['trash', 'Remove', `data-account-remove="${a.id}"`]] });
}

function accountNote(a) {
  if (!a.installationId) {
    return alertHtml('warning', `The app of ${a.owner} is not installed yet`, 'Install it on the private repository the runners should start from; until then its pools start none.',
      `<a class="ds-btn ds-btn--text ds-sm" href="${esc(a.installUrl)}">Install on GitHub${icon('external', 16)}</a>`);
  }
  const error = a.health.lastError;
  return error ? alertHtml('warning', `GitHub reports a problem with the app of ${a.owner}`, esc(/[.!?]$/.test(error) ? error : `${error}.`)) : '';
}

/** The card with everything that is connected. */
export function connectionsHtml(d) {
  const rows = [...(d.connections || []).map(connectionRow), ...accounts().map(accountRow)];
  return '<div class="ds-card__row"><h2 class="ds-card__title" id="connections-title">Connections</h2>' +
      `<button class="ds-btn" type="button" data-act="connect" aria-haspopup="dialog">${icon('plus', 16)}Connect</button></div>` +
    '<p class="ds-muted">The accounts your pools use: API tokens of providers, and GitHub accounts whose private repositories the runners start from. CI-Plane keeps them encrypted and runs no jobs of these accounts.</p>' +
    accounts().map(accountNote).join('') +
    (rows.length ? `<ul class="ds-list" aria-labelledby="connections-title">${rows.join('')}</ul>`
      : '<p class="ds-muted">Nothing is connected yet. You can also do it when you add the first pool.</p>');
}

/* ── The dialog: connect something, or change a connection ────────── */

/* kind: the provider chosen, '' for a GitHub account; editing: the connection being changed; org: a GitHub organisation. */
const dlg = { kind: '', editing: null, org: false };
const KEYS = { token: 'token', name: 'name' };

function accountForm() {
  return '<div class="ds-radios ds-radios--tiles" role="radiogroup" aria-label="Whose account">' +
      radio('connect-owner', 'user', 'My personal account', 'The one you are signed in with on GitHub.', !dlg.org, icon('user', 20)) +
      radio('connect-owner', 'org', 'An organisation', 'You need to be an owner of it.', dlg.org, icon('building', 20)) + '</div>' +
    (dlg.org ? field('connect-org', 'org', 'Name of the organisation', { prefix: 'github.com/', hint: 'As in its address on GitHub, for example acme-labs.' }) : '') +
    '<h3 class="ds-card__subtitle">What happens on GitHub</h3><div class="ds-prose ds-prose--dense"><ol>' +
      '<li>GitHub shows the app CI-Plane prepared. Choose <strong>Create GitHub App</strong>.</li>' +
      '<li>GitHub asks where to install it. Choose only the private repository the runners should start from, for example ci-plane-relay, then <strong>Install</strong>.</li>' +
      '<li>GitHub sends you back here. Add a pool with that repository.</li></ol></div>' +
    `<p class="ds-meta">The app may start and read workflows (Actions: read and write)${dlg.org ? ', and read the organisation\'s billing for the budgets of pools (Administration: read-only)' : ''}, nothing else. It has no webhook and no access to runners.</p>`;
}

function render() {
  const { kind, editing } = dlg;
  const a = about(kind);
  const choice = editing ? '' : '<div class="ds-radios" role="radiogroup" aria-label="What to connect">' +
    radio('connect-kind', '', 'GitHub account', 'For pools whose runners start from a private repository.', !kind, icon('user', 20)) +
    offered().filter((x) => x.connection).map((x) => radio('connect-kind', x.kind, x.label, `${x.connection.label}, with an API token.`, x.kind === kind, glyph(x))).join('') + '</div>';
  const body = $('#connect-dialog-body');
  $('#connect-dialog-title').textContent = editing ? `Edit ${editing.name || editing.externalId}` : 'Connect an account';
  // Built afresh: a morph would keep a token typed before.
  body.replaceChildren();
  DS.dom.morphHtml(body, choice + (kind ? tokenFields(a, 'connect', KEYS, { name: editing?.name, stored: !!editing }) : accountForm()));
  DS.dom.morphHtml($('#connect-dialog-actions'), '<button class="ds-btn ds-btn--text" type="button" data-ds-close>Cancel</button>' +
    (kind ? busyButton('ds-btn ds-btn--filled', editing ? 'Save' : 'Connect', 'Checking', editing ? 'Saved' : 'Connected', 'type="submit"')
      : busyButton('ds-btn ds-btn--filled', 'Continue on GitHub', 'Preparing', 'Opening', 'type="submit"')));
}

/** Opens the dialog: for a GitHub account (kind is ''), for a provider, or to change a connection. */
export function openConnect({ kind = '', opener = null, editing = null } = {}) {
  Object.assign(dlg, { kind, editing, org: false });
  render();
  DS.overlay.open($('#connect-dialog'), { opener });
}

async function saveToken(button) {
  const { kind, editing } = dlg;
  const input = $('#connect-token');
  const body = { token: input.value.trim(), name: $('#connect-name').value.trim() };
  if (!body.token && !editing) {
    setError(input, `Enter the ${about(kind).connection.tokenLabel}.`);
    input.focus();
    return;
  }
  if (!body.token) delete body.token;
  const known = (ctx.data.connections || []).map((c) => c.id);
  const { connection: c } = await M.busy(button, () => (editing ? api.patch(`/api/connections/${editing.id}`, body) : api.post('/api/connections', { kind, ...body })));
  DS.overlay.close($('#connect-dialog'));
  const name = c.name || c.externalId;
  toast(editing ? `${name} saved.` : known.includes(c.id) ? `The token of ${name} was replaced.` : `${name} is connected.`);
  await reloadPools();
}

/** Creates the app of a GitHub account: GitHub's manifest flow, a form posted to github.com. */
async function connectAccount(button) {
  const org = dlg.org ? $('#connect-org').value.trim() : '';
  if (dlg.org && !org) {
    setError($('#connect-org'), 'Enter the name of the organisation.');
    $('#connect-org').focus();
    return;
  }
  const manifest = await M.busy(button, () => api.post('/api/runner-accounts/manifest', { org }), { done: false });
  try {
    sessionStorage.setItem('cp-github-from', 'pools');
  } catch (error) {
    // Without storage the return lands on Repositories.
  }
  const post = document.createElement('form');
  post.method = 'post';
  post.action = /[?&]state=/.test(manifest.action) ? manifest.action : `${manifest.action}${manifest.action.includes('?') ? '&' : '?'}state=${encodeURIComponent(manifest.state)}`;
  const input = document.createElement('input');
  input.type = 'hidden';
  input.name = 'manifest';
  input.value = manifest.manifest;
  post.append(input);
  post.hidden = true;
  document.body.append(post);
  post.submit();
}

const form = $('#connect-form');
form.addEventListener('submit', async (event) => {
  event.preventDefault();
  clearErrors(form);
  const button = event.submitter || $('[type="submit"]', form);
  try {
    await (dlg.kind ? saveToken(button) : connectAccount(button));
  } catch (error) {
    if (!showFieldErrors(form, error.fields)) toastError(error, 'connect');
    DS.overlay.announce(error.message, { assertive: true });
  }
});
form.addEventListener('change', (event) => {
  const { name, value } = event.target;
  if (name === 'connect-kind') dlg.kind = value;
  else if (name === 'connect-owner') dlg.org = value === 'org';
  else return;
  render();
  $(`input[name="${name}"][value="${value}"]`).focus();
});

/* ── Actions of the rows ──────────────────────────────────────────── */

/** Asks, removes, and says what the server answered; it refuses while pools use it, in its own words. */
async function remove(name, path, text, opener) {
  let failed = null;
  let answer = {};
  const ok = await DS.overlay.confirm({ title: `Remove ${name}?`, text, confirmLabel: `Remove ${name}`, destructive: true, opener,
    onConfirm: async () => {
      try {
        answer = await api.del(path) || {};
      } catch (error) {
        if (error.status !== 404) failed = error;
      }
    } });
  if (!ok) return;
  if (failed) toastError(failed, 'connection-remove');
  else {
    toast(`${name} was removed.${answer.settingsUrl ? ' Delete its GitHub App on GitHub too.' : ''}`,
      answer.settingsUrl ? { action: { label: 'Open on GitHub', onClick: () => window.open(answer.settingsUrl, '_blank', 'noopener') } } : {});
  }
  refresh();
}

async function syncAccount(a, button) {
  try {
    await M.busy(button, () => api.post(`/api/runner-accounts/${a.id}/sync`));
    toast(`The repositories of ${a.owner} were read again.`);
  } catch (error) {
    toastError(error, 'account-sync');
  }
  refresh();
}

/** A click on the card; true if it was for an action of it. */
export function connectionsClick(target) {
  const hit = (attr, list, act) => {
    const button = target.closest(`[${attr}]`);
    const item = button && list.find((x) => x.id === Number(button.getAttribute(attr)));
    if (item) act(item, button);
    return !!button;
  };
  const open = target.closest('[data-act="connect"]');
  if (open) openConnect({ opener: open });
  const tokens = ctx.data.connections || [];
  return !!open ||
    hit('data-connection-edit', tokens, (c, button) => openConnect({ kind: c.kind, opener: button, editing: c })) ||
    hit('data-connection-remove', tokens, (c, button) => remove(c.name || c.externalId, `/api/connections/${c.id}`,
      'CI-Plane forgets its API token. The token stays valid at the provider until you delete it there.', button)) ||
    hit('data-account-sync', accounts(), syncAccount) ||
    hit('data-account-remove', accounts(), (a, button) => remove(a.owner, `/api/runner-accounts/${a.id}`,
      `CI-Plane forgets the app ${a.slug} and its key. GitHub has no way to delete an app from outside, so CI-Plane then links to its settings, where you delete it.`, button));
}
