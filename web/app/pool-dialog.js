/*
 * The dialog that adds or edits a pool. One form for every provider, built
 * from its description (providers.js): a new pool shows what is needed and
 * keeps the rest under More settings, filled with the defaults; editing
 * shows everything. sync() keeps the parts that depend on each other right,
 * and what the form shows is what is sent.
 */
import * as api from './api.js';
import { ctx } from './main.js';
import { openConnect } from './connections.js';
import { openPool, checkPool, ps } from './pool-sheet.js';
import { about, offered, glyph, connectionsOf, sees, planText, tokenFields, reloadPools } from './providers.js';
import { $, $$, M, esc, icon, plural, busyButton, alertHtml, toast, toastError, setError, showFieldErrors, clearErrors, field, selectField, radio, outLink } from './ui.js';

const DS = window.DS;
const MAX_TIER = 9;

/*
 * pool: the one being edited, null for a new one; a: the description of its
 * provider; v: the values the form starts with; combo: the picker of the
 * repository. budget and picked: the budget and the connection the person
 * chose, which come back when the plan or the repository allows them again.
 */
const dlg = { pool: null, a: null, v: null, combo: null, budget: '', picked: false };

/* The budgets with an amount: the field it is saved in and how it is asked for. */
const AMOUNTS = {
  minutes: { key: 'budgetMin', label: 'Runner minutes per month', suffix: 'minutes', missing: 'Enter the minutes per month, or choose No limit.' },
  dollars: { key: 'budgetUsd', label: 'US dollars per month', prefix: '$', missing: 'Enter the US dollars per month, or choose No limit.' },
  credits: { key: 'budgetCredits', label: 'Credits per month', suffix: 'credits', missing: 'Enter the credits per month, or choose No limit.' },
};

/** What a new pool of a kind starts with: the defaults of the server. */
function defaults(a) {
  // Who has a pool there already has the same plan again.
  const sibling = ctx.data.pools.find((p) => p.kind === a.kind && a.plans.some((x) => x.id === p.plan));
  return { name: '', repo: '', accountId: 0, connectionId: 0, plan: sibling ? sibling.plan : a.plans[0]?.id || '', config: {},
    tier: MAX_TIER, afterSec: 180, max: 5, standard: a.machine.standard, large: a.machine.large };
}

/* ── Where its runners start ──────────────────────────────────────── */

const repoKey = (r) => `${r.accountId}|${r.fullName}`;

/** The repositories to choose from: the private ones, and the one the pool has. */
function repos() {
  const { v, pool } = dlg;
  const list = (ctx.data.repos || []).filter((r) => r.private);
  const known = !v.repo || list.some((r) => r.fullName.toLowerCase() === v.repo.toLowerCase());
  return known ? list : [...list, { accountId: v.accountId, fullName: v.repo, ownerType: pool?.ownerType, hasUsageToken: pool?.hasUsageToken }];
}

/** The repository the picker names: the choice, else a name typed out in full. */
function pickedRepo() {
  if (!dlg.combo) return null;
  const typed = $('#pool-repo').value.trim().toLowerCase();
  return repos().find((r) => repoKey(r) === String(dlg.combo.get() ?? '')) || repos().find((r) => r.fullName.toLowerCase() === typed) || null;
}

/** Why a new pool that starts from a repository cannot be added yet; '' if it can. */
function noRepoHtml() {
  if (dlg.pool || !dlg.a.repo || repos().length) return '';
  const accounts = ctx.data.runnerAccounts || [];
  if (!accounts.length) {
    return '<p class="ds-dialog__text">These runners start from a private repository of a GitHub account that you connect for runners, and CI-Plane adds what they need to it. ' +
      'No account is connected yet: connect the one the repository should belong to.</p>';
  }
  return alertHtml('warning', 'No private repository yet',
    `CI-Plane sees no private repository of ${esc(accounts.map((x) => x.owner).join(', '))} yet. Choose one for its app on GitHub, for example a new one called ci-plane-relay, then add the pool.`,
    accounts.map((x) => `<a class="ds-btn ds-btn--text ds-sm" href="${esc(x.installUrl)}">${esc(x.owner)}: choose repositories${icon('external', 16)}</a>`).join(''));
}

function repoHtml() {
  const accounts = ctx.data.runnerAccounts || [];
  const links = accounts.map((x) => `<a href="${esc(x.installUrl)}">${esc(x.owner)}</a>`).join(' or ');
  return '<div class="ds-field"><label class="ds-field__label" for="pool-repo">Repository</label>' +
    '<div class="ds-combo" id="pool-repo-combo">' +
      '<input class="ds-input ds-combo__input" id="pool-repo" data-field="repo" role="combobox" aria-expanded="false" aria-controls="pool-repo-list" aria-autocomplete="list" autocomplete="off" spellcheck="false" aria-describedby="pool-repo-hint">' +
      `<button class="ds-combo__clear" type="button" aria-label="Clear the repository" hidden>${icon('close', 20)}</button>` +
      `<button class="ds-combo__toggle" type="button" tabindex="-1" aria-label="Show all repositories">${icon('chevronDown', 20)}</button>` +
      '<div class="ds-combo__popup" hidden><ul class="ds-combo__list" id="pool-repo-list" role="listbox" aria-label="Repositories"></ul><p class="ds-combo__status" role="status"></p></div>' +
    '</div>' +
    '<small class="ds-field__hint" id="pool-repo-hint">A private one of an account for runners: the runners start from it, and CI-Plane adds what they need.' +
      `${links ? ` Not in the list? Choose it for the app of ${links} on GitHub, or <button class="ds-link-btn" type="button" data-connect-account>connect another account</button>.` : ''}</small></div>`;
}

function mountRepos() {
  if (dlg.combo) dlg.combo.destroy();
  dlg.combo = null;
  if (!$('#pool-repo-combo')) return;
  const list = repos();
  const usedBy = (r) => ctx.data.pools.filter((p) => p.id !== dlg.pool?.id && p.repo && p.repo.toLowerCase() === r.fullName.toLowerCase()).map((p) => p.name).join(', ');
  const chosen = list.find((r) => r.fullName.toLowerCase() === (dlg.v.repo || '').toLowerCase()) || (!dlg.pool && list.length === 1 ? list[0] : null);
  dlg.combo = DS.combobox.create($('#pool-repo-combo'), {
    items: list.map((r) => ({ value: repoKey(r), label: r.fullName, meta: usedBy(r) ? `Used by ${usedBy(r)}` : r.ownerType === 'Organization' ? 'Organisation' : 'Personal account' })),
    value: chosen ? repoKey(chosen) : null,
  });
  dlg.combo.on('change', () => {
    if (pickedRepo()) setError($('#pool-repo'), '');
    sync();
  });
}

/** The connection of a pool and its plan: a choice of those there are, or the token of a new one. */
function connectionHtml() {
  const { a, v, pool } = dlg;
  const plans = a.plans.map((x) => [x.id, [x.label, planText(x)].filter(Boolean).join(': ')]);
  // A plan the provider has no more stays selected, so saving does not change it unseen.
  if (a.plans.length && !a.plans.some((x) => x.id === v.plan)) plans.unshift([v.plan, 'Choose your plan']);
  const plan = a.plans.length ? selectField('pool-plan', 'plan', 'Plan', plans, v.plan, { hint: 'The one you have there: it sets the included minutes and the longest job.' }) : '';
  if (!a.connection) return plan;
  const list = connectionsOf(a.kind);
  const fresh = `<div class="ds-stack" id="pool-new-connection">${tokenFields(a, 'pool-connection-new', { token: 'connectionToken', name: 'connectionName' })}</div>`;
  if (!list.length) return fresh + plan;
  const options = [...list.map((c) => [c.id, c.name || c.externalId]), ['new', 'Another one ...']];
  if (pool && !list.some((c) => c.id === v.connectionId)) options.unshift(['', 'Choose one']);
  const choice = selectField('pool-connection', 'connectionId', a.connection.label, options, v.connectionId || '', { hint: 'Whose account the runners use.' });
  return (plan ? `<div class="ds-form-grid ds-form-grid--2">${choice}${plan}</div>` : choice) + fresh;
}

/* ── The budget ───────────────────────────────────────────────────── */

/** The budget in force: the one chosen, else, as on the server, the first that goes with the plan and the owner of the repository and needs no token first. */
function currentBudget() {
  const { a } = dlg;
  const contract = !!a.plans.find((x) => x.id === $('#pool-plan')?.value)?.contract;
  const repo = pickedRepo();
  const user = repo?.ownerType === 'User';
  const unread = a.billingToken && user && !repo.hasUsageToken;
  const fitting = a.budgets.filter((b) => !(b.plan && contract) && !(b.org && user));
  return { fitting, kind: (fitting.find((b) => b.kind === dlg.budget) || fitting.find((b) => !unread || ['minutes', 'none'].includes(b.kind)) || fitting[0] || { kind: 'none' }).kind };
}

/** The fields of the provider's own; data-budget: they show with that budget only. */
const ownField = (f) => field(`pool-config-${f.key}`, `config.${f.key}`, f.label,
  { hint: esc(f.hint), value: (dlg.v.config || {})[f.key], prefix: f.prefix, attrs: `placeholder="${esc(f.placeholder)}"`, outer: f.budget ? `data-budget="${esc(f.budget)}"` : '' });

function budgetHtml() {
  const { a, v } = dlg;
  if (!a.budgets.length) return '';
  const amount = (b) => {
    const x = AMOUNTS[b.kind];
    return x ? field(`pool-${x.key}`, x.key, x.label, { ...x, hint: esc(b.amountHint || 'Per calendar month (UTC).'), value: v[x.key] || b.amount || '',
      attrs: 'type="number" min="1" step="1" inputmode="numeric"', outer: `data-budget="${b.kind}"` }) : '';
  };
  return '<fieldset class="ds-fieldset"><legend class="ds-fieldset__legend">Monthly budget</legend>' +
    '<div class="ds-radios" role="radiogroup" aria-label="What limits the pool each month" id="pool-budget-kind" data-field="budgetKind" tabindex="-1">' +
      a.budgets.map((b) => radio('pool-budget', b.kind, b.label, b.hint, false)).join('') + '</div>' +
    a.budgets.map(amount).join('') + a.fields.filter((f) => f.budget).map(ownField).join('') + (a.billingToken ? BILLING : '') + '</fieldset>';
}

/* How CI-Plane reads the billing of GitHub: with the app of an organisation, else with a token of a person. */
const BILLING = '<p class="ds-meta" id="pool-billing-org">CI-Plane reads the billing with the app of the account: on GitHub it needs the organisation permission <strong>Administration: Read-only</strong>. Apps CI-Plane creates now ask for it.</p>' +
  field('pool-token', 'usageToken', 'Token to read the billing', { attrs: 'type="password" autocomplete="new-password"', outer: 'id="pool-token-field"',
    hint: '<span id="pool-token-user">GitHub lets no app read the billing of a personal account. Create a fine-grained token of the account with the account permission <strong>Plan: Read-only</strong> and nothing else: ' +
        `${outLink('https://github.com/settings/personal-access-tokens/new', 'new token on GitHub')}. CI-Plane keeps it encrypted. With a budget of minutes it is optional, and shows GitHub's numbers.</span>` +
      '<span id="pool-token-enterprise">A classic token of an owner or billing manager of the enterprise, with the scope <strong>manage_billing:enterprise</strong> and nothing else: ' +
        `${outLink('https://github.com/settings/tokens/new?scopes=manage_billing:enterprise&description=CI-Plane%20budgets', 'new token on GitHub')}. ` +
        'If the organisation asks for single sign-on, authorise the token for it. CI-Plane keeps it encrypted and only reads the budgets with it.</span>' });

function syncBilling(kind, repo) {
  if (!$('#pool-token')) return;
  const enterprise = kind === 'github' && !!$('[data-field="config.enterprise"]')?.value.trim();
  $('#pool-billing-org').hidden = enterprise || repo?.ownerType !== 'Organization' || ['minutes', 'none'].includes(kind);
  $('#pool-token-field').hidden = !enterprise && repo?.ownerType !== 'User';
  $('#pool-token-user').hidden = enterprise;
  $('#pool-token-enterprise').hidden = !enterprise;
  $('#pool-token').placeholder = repo?.hasUsageToken ? 'Stored; enter a new one to replace it' : enterprise ? 'ghp_...' : 'github_pat_...';
}

/* ── The form ─────────────────────────────────────────────────────── */

function tierField(v) {
  const others = (list, n) => (list || []).filter((o) => o.tier === n).length;
  const tiers = Array.from({ length: MAX_TIER }, (_, i) => i + 1).map((n) => {
    const w = others(ctx.data.workers, n);
    const p = others(ctx.data.pools.filter((o) => o.id !== dlg.pool?.id), n);
    const who = [w ? plural(w, 'worker') : '', p ? plural(p, 'pool') : ''].filter(Boolean).join(', ');
    return [n, `Tier ${n}${n === 1 ? ', used first' : ''}${who ? ` (${who})` : ''}`];
  });
  return selectField('pool-tier', 'tier', 'Tier', tiers, v.tier, { hint: '1 is used first; the workers and pools of a tier take turns.' });
}

/** The settings every pool has, with those of its provider. */
function settingsHtml() {
  const { a, v } = dlg;
  const m = a.machine;
  const wait = v.afterSec > 0;
  const own = a.fields.filter((f) => !f.budget).map(ownField).join('');
  return tierField(v) +
    '<fieldset class="ds-fieldset"><legend class="ds-fieldset__legend">Use</legend><div class="ds-radios" role="radiogroup" aria-label="Use">' +
      radio('pool-use', 'now', 'As soon as no worker or pool of a lower tier has room', 'With a low tier, this pool is used first: for example to use up free minutes.', !wait) +
      radio('pool-use', 'wait', 'Only for jobs that have waited a while', 'For the hours when your workers are full: a job waits for them this long first.', wait) + '</div>' +
      field('pool-after', 'afterSec', 'Waited at least', { value: wait ? Math.round((v.afterSec / 60) * 10) / 10 : 3, suffix: 'minutes', outer: 'id="pool-wait"', attrs: 'type="number" min="0.5" max="1440" step="any" inputmode="decimal"' }) +
    '</fieldset>' +
    field('pool-max', 'max', 'Runners at the same time', { value: v.max, attrs: 'type="number" min="1" max="100" step="1" inputmode="numeric"', hint: 'Your plan with the provider may have a lower limit.' }) +
    '<div class="ds-form-grid ds-form-grid--2">' +
      field('pool-standard', 'standard', `${m.label} for standard jobs`, { value: v.standard, hint: esc(m.hint) + (a.docs ? ` ${outLink(a.docs, 'See the list')}` : '') }) +
      field('pool-large', 'large', `${m.label} for large jobs (optional)`, { value: v.large, hint: 'Empty: jobs with the label large never go to this pool.' }) +
    '</div>' + (own ? `<div class="ds-form-grid ds-form-grid--2">${own}</div>` : '') + budgetHtml();
}

function formHtml() {
  const { pool, a, v } = dlg;
  const top = pool ? '' : '<p class="ds-dialog__text">A pool takes the jobs your workers have no room for. Choose where its runners run; CI-Plane sets up the rest.</p>' +
    `<div class="ds-radios" role="radiogroup" aria-label="Where the runners run">${offered().map((x) => radio('pool-kind', x.kind, x.label, x.summary, x.kind === a.kind, glyph(x))).join('')}</div>`;
  const blocked = noRepoHtml();
  if (blocked) return top + blocked;
  const name = field('pool-name', 'name', pool ? 'Name' : 'Name (optional)', { value: v.name, attrs: 'maxlength="40"', hint: `Shown in CI-Plane, on jobs that ran here.${pool ? '' : ' Empty: CI-Plane names it after the provider.'}` });
  return top + (a.hint ? `<p class="ds-meta">${esc(a.hint)}</p>` : '') + connectionHtml() + (a.repo ? repoHtml() : '') + name +
    (pool ? settingsHtml() : `<details class="ds-collapsible ds-disclosure" id="pool-more"><summary>More settings${icon('chevronDown', 20, 'ds-chevron')}</summary>` +
      `<div class="ds-disclosure__body ds-stack">${settingsHtml()}</div></details>`);
}

function render() {
  const { pool } = dlg;
  const body = $('#pool-dialog-body');
  $('#pool-dialog-title').textContent = pool ? `Edit ${pool.name}` : 'Add a pool';
  // Built afresh: a morph would keep what was typed before, a token too.
  body.replaceChildren();
  DS.dom.morphHtml(body, formHtml());
  DS.dom.morphHtml($('#pool-dialog-actions'), '<button class="ds-btn ds-btn--text" type="button" data-ds-close>Cancel</button>' + (noRepoHtml()
    ? `<button class="ds-btn ds-btn--filled" type="button" data-connect-account>${icon('plus', 16)}Connect a GitHub account</button>`
    : pool ? busyButton('ds-btn ds-btn--filled', 'Save', 'Saving', 'Saved', 'type="submit"') : busyButton('ds-btn ds-btn--filled', 'Add pool', 'Setting up', 'Added', 'type="submit"')));
  mountRepos();
  sync();
}

/** Shows what belongs to the choices made now, after every change. */
function sync() {
  if (!$('#pool-name')) return;
  const { a, pool } = dlg;
  const repo = pickedRepo();
  const choice = $('#pool-connection');
  if (choice) {
    // Until one is chosen: the one that sees the owner of the repository.
    const list = connectionsOf(a.kind);
    if (!pool && !dlg.picked) choice.value = (list.find((c) => sees(c, repo?.fullName)) || list[0]).id;
    $('#pool-new-connection').hidden = choice.value !== 'new';
  }
  $('#pool-wait').hidden = $('input[name="pool-use"]:checked').value !== 'wait';
  const { fitting, kind } = currentBudget();
  for (const input of $$('input[name="pool-budget"]')) {
    input.disabled = !fitting.some((b) => b.kind === input.value);
    input.checked = input.value === kind;
    input.closest('.ds-radio').classList.toggle('ds-radio--disabled', input.disabled);
  }
  for (const el of $$('#pool-form [data-budget]')) el.hidden = el.getAttribute('data-budget') !== kind;
  syncBilling(kind, repo);
}

/** What the form shows now, as the API takes it: every visible field under its key. */
function read() {
  const body = {};
  for (const input of $$('#pool-form [data-field]')) {
    if (input.closest('[hidden]')) continue;
    const key = input.getAttribute('data-field');
    const value = input.type === 'number' || key === 'tier' || key === 'connectionId' ? Number(input.value) || 0 : (input.value || '').trim();
    if (key.startsWith('config.')) (body.config ||= {})[key.slice(7)] = value;
    else body[key] = value;
  }
  const { pool, a } = dlg;
  const repo = pickedRepo();
  if (repo) Object.assign(body, { repo: repo.fullName, accountId: repo.accountId });
  if ($('#pool-connection')?.value === 'new') delete body.connectionId;
  for (const key of ['connectionToken', 'connectionName', 'usageToken']) if (!body[key]) delete body[key];
  if (!pool) Object.assign(body, { kind: a.kind });
  return Object.assign(body, { afterSec: Math.round((body.afterSec || 0) * 60), budgetKind: currentBudget().kind });
}

/* ── Opening, changing and saving ─────────────────────────────────── */

export function openPoolDialog(pool, opener) {
  const a = pool ? about(pool.kind) : offered()[0];
  Object.assign(dlg, { pool, a, v: pool || defaults(a), budget: pool ? pool.budgetKind || 'none' : '', picked: false });
  render();
  DS.overlay.open($('#pool-dialog'), { opener });
}

/** Another provider for a new pool: its own defaults, with the settings every pool has. */
function changeKind(kind) {
  const before = $('#pool-name') ? read() : {};
  const open = !!$('#pool-more')?.open;
  const name = $('#pool-name')?.value || '';
  const a = about(kind);
  const v = { ...defaults(a), name };
  for (const key of ['tier', 'afterSec', 'max', ...(before.accountId ? ['repo', 'accountId'] : [])]) if (key in before) v[key] = before[key];
  Object.assign(dlg, { a, v, budget: '', picked: false });
  render();
  if ($('#pool-more')) $('#pool-more').open = open;
  $(`input[name="pool-kind"][value="${kind}"]`).focus();
}

/** What is missing before the server has to be asked: the field and what to say. */
function missing() {
  const { a, pool } = dlg;
  const token = $('#pool-connection-new-token');
  if (token && !token.closest('[hidden]') && !token.value.trim()) return [token, `Enter the ${a.connection.tokenLabel}.`];
  if ($('#pool-connection')?.value === '') return [$('#pool-connection'), 'Choose one, or enter the token of another one.'];
  // A pool set up without a repository may stay so.
  const repo = $('#pool-repo');
  if (repo && !pickedRepo() && (repo.value.trim() || !pool || pool.repo)) {
    return [repo, repo.value.trim() ? 'No private repository of an account for runners has this name. Choose one from the list.' : 'Choose the repository the runners start from.'];
  }
  const x = AMOUNTS[currentBudget().kind];
  const amount = x && $(`#pool-${x.key}`);
  return amount && !(Number(amount.value) > 0) ? [amount, x.missing] : null;
}

/** Shows errors on their fields, opening what hides them; false if a field is not there. */
function showErrors(fields) {
  const choice = $('#pool-connection');
  if (fields.connectionToken && choice) {
    choice.value = 'new';
    dlg.picked = true;
    sync();
  }
  const more = $('#pool-more');
  if (more && $$('[data-field]', more).some((el) => fields[el.getAttribute('data-field')])) more.open = true;
  const first = showFieldErrors($('#pool-form'), { ...fields, repo: fields.repo || fields.accountId });
  return !!first && !first.closest('[hidden]');
}

async function submit(event) {
  event.preventDefault();
  const form = $('#pool-form');
  clearErrors(form);
  const gap = missing();
  if (gap) {
    showErrors({ [gap[0].getAttribute('data-field')]: gap[1] });
    return;
  }
  const { pool } = dlg;
  let saved;
  try {
    saved = (await M.busy(event.submitter || $('[type="submit"]', form), () => (pool ? api.patch(`/api/pools/${pool.id}`, read()) : api.post('/api/pools', read())))).pool;
  } catch (error) {
    if (!showErrors(error.fields || {})) toastError(error, 'pool');
    DS.overlay.announce(error.message, { assertive: true });
    return;
  }
  DS.overlay.close($('#pool-dialog'));
  toast(pool ? `${saved.name} saved.` : `${saved.name} was added. Checking whether it is ready ...`);
  ps.checks.delete(saved.id);
  await reloadPools().catch((error) => toastError(error, 'pool'));
  openPool(saved.id, null);
  checkPool(saved.id, $('#sheet-body [data-act="pool-check"]'));
}

const form = $('#pool-form');
form.addEventListener('submit', submit);
// A choice is noted before sync() runs: a select and a radio send input first.
form.addEventListener('input', ({ target: t }) => {
  if (t.name === 'pool-kind') return;
  if (t.name === 'pool-budget') dlg.budget = t.value;
  if (t.id === 'pool-connection') dlg.picked = true;
  sync();
});
form.addEventListener('change', ({ target: t }) => {
  if (t.name === 'pool-kind') changeKind(t.value);
  if (t.id === 'pool-connection' && t.value === 'new') $('#pool-connection-new-token').focus();
});
form.addEventListener('click', async (event) => {
  if (!event.target.closest('[data-connect-account]')) return;
  await DS.overlay.close($('#pool-dialog'));
  openConnect();
});
