/*
 * Repositories: one card per GitHub account or organisation with its
 * health, a switch and a limit of parallel jobs, and its active
 * repositories in a table with a limit each. A repository takes jobs only
 * once it is activated here; the others stay out of sight until one is
 * chosen in the "Activate new repository" dialog.
 */
import * as api from './api.js';
import { ctx } from './main.js';
import { $, M, esc, icon, head, ago, chip, empty, switchHtml, busyButton, alertHtml, toast, toastError, setError } from './ui.js';

const DS = window.DS;

function limitText(n) {
  return n > 0 ? `at most ${n} job${n === 1 ? '' : 's'} at a time` : 'no limit';
}

function repoRow(p) {
  const now = [p.running ? `${p.running} running` : '', p.queued ? `${p.queued} waiting` : ''].filter(Boolean).join(', ') || '–';
  return `<tr data-ds-key="r${p.id}">` +
    `<td class="ds-col--text">${esc(p.fullName)}${p.private ? '' : ` ${chip('warning', 'Public', 'globe')}`}</td>` +
    `<td class="ds-nowrap">${now}</td>` +
    `<td class="ds-col--secondary ds-nowrap">${p.lastJobAt ? ago(p.lastJobAt) : 'never'}</td>` +
    `<td><div class="ds-field"><label class="ds-sr" for="limit-r${p.id}">Parallel jobs of ${esc(p.fullName)}, 0 for no limit</label>` +
      `<input class="ds-input cp-limit" id="limit-r${p.id}" type="number" min="0" max="1000" step="1" inputmode="numeric" value="${p.maxParallel}" data-limit-repo="${p.id}" data-name="${esc(p.fullName)}"></div></td>` +
    `<td class="ds-table__actions"><button class="ds-btn ds-btn--text ds-btn--adaptive ds-sm" type="button" data-deactivate="${p.id}" data-name="${esc(p.fullName)}" aria-label="Deactivate ${esc(p.fullName)}" data-tip="Deactivate">${icon('power', 16)}<span class="ds-btn__label">Deactivate</span></button></td></tr>`;
}

function accountCard(a) {
  const org = a.ownerType === 'Organization';
  const meta = [
    `App ${esc(a.slug)}`,
    a.health.lastWebhookAt ? `last webhook ${ago(a.health.lastWebhookAt)}` : 'no webhook since CI-Plane started',
    a.health.rateRemaining >= 0 ? `${a.health.rateRemaining.toLocaleString('en')} API requests left this hour` : '',
  ].filter(Boolean).join(' · ');
  let notes = '';
  if (!a.installationId) {
    notes += alertHtml('warning', 'The app is not installed yet', `No jobs of ${esc(a.owner)} arrive until the app is installed on the repositories that should use CI-Plane.`,
      `<a class="ds-btn ds-btn--text ds-sm" href="${esc(a.installUrl)}">Install on GitHub${icon('external', 16)}</a>`);
  }
  if (a.health.lastError) notes += alertHtml('warning', 'GitHub reports a problem', esc(a.health.lastError));
  if (!a.enabled) notes += alertHtml('', `${esc(a.owner)} is switched off`, 'Its jobs are ignored until you switch it on again.');
  const active = a.repos.filter((p) => p.enabled);
  let repos;
  if (active.length) {
    repos = '<div class="ds-table-wrap"><table class="ds-table"><caption class="ds-sr">Active repositories of ' + esc(a.owner) + '</caption><thead><tr>' +
      '<th scope="col">Repository</th><th scope="col">Now</th><th scope="col" class="ds-col--secondary">Last job</th><th scope="col">Parallel jobs</th>' +
      `<th scope="col"><span class="ds-sr">Actions</span></th></tr></thead><tbody>${active.map(repoRow).join('')}</tbody></table></div>`;
  } else if (a.repos.length) {
    repos = `<p class="ds-muted">No repository of ${esc(a.owner)} is active yet, so none of its jobs run here. Activate the repositories whose jobs CI-Plane should run.</p>`;
  } else {
    repos = `<p class="ds-muted">${a.installationId ? 'The app is installed, but on no repository yet. Choose repositories on GitHub.' : 'Repositories show up here once the app is installed.'}</p>`;
  }
  return `<section class="ds-card" data-ds-key="a${a.id}" aria-labelledby="acc-${a.id}">` +
    `<div class="ds-card__row"><h2 class="ds-card__title" id="acc-${a.id}">${icon(org ? 'building' : 'user', 20)}${esc(a.owner)} <span class="ds-tag ds-tone-neutral">${org ? 'Organisation' : 'Personal account'}</span></h2>` +
      switchHtml({ id: `acc-on-${a.id}`, attrs: `data-account="${a.id}"`, label: `Run the jobs of ${a.owner}`, checked: a.enabled, srLabel: true }) + '</div>' +
    `<p class="ds-meta">${meta}</p>${notes}` +
    `<div class="ds-inline-form"><div class="ds-field"><label class="ds-field__label" for="limit-a${a.id}">Parallel jobs of ${esc(a.owner)}</label>` +
      `<input class="ds-input cp-limit" id="limit-a${a.id}" type="number" min="0" max="1000" step="1" inputmode="numeric" value="${a.maxParallel}" data-limit-account="${a.id}" data-name="${esc(a.owner)}" aria-describedby="limit-a${a.id}-hint">` +
      `<small class="ds-field__hint" id="limit-a${a.id}-hint">Across all its repositories; 0 means no limit. Now ${a.running} running.</small></div></div>` +
    repos +
    '<nav class="ds-card__links" aria-label="Actions for ' + esc(a.owner) + '">' +
      `<button class="ds-btn ds-btn--text ds-card__link" type="button" data-activate="${a.id}" aria-haspopup="dialog">${icon('plus', 16)}Activate new repository</button>` +
      `<a class="ds-btn ds-btn--text ds-card__link" href="${esc(a.installUrl)}">Choose repositories on GitHub${icon('external', 16)}</a>` +
      busyButton('ds-btn ds-btn--text ds-card__link', 'Read again from GitHub', 'Reading', 'Read', `data-sync="${a.id}"`) +
      `<button class="ds-btn ds-btn--text ds-card__link" type="button" data-remove-account="${a.id}" data-name="${esc(a.owner)}">Remove ...</button>` +
    '</nav></section>';
}

function cardsHtml(d) {
  return d.accounts.map(accountCard).join('');
}

async function saveLimit(input, path, name) {
  const value = Number(input.value);
  if (!Number.isInteger(value) || value < 0 || value > 1000) {
    setError(input, 'A whole number from 0 to 1000; 0 means no limit.');
    input.focus();
    return;
  }
  try {
    await api.patch(path, { maxParallel: value });
    input.defaultValue = String(value);
    toast(`${name}: ${limitText(value)}.`);
  } catch (error) {
    setError(input, error.message);
  }
}

async function setActive(id, enabled) {
  await api.patch(`/api/repos/${id}`, { enabled });
  ctx.refresh(new Set(['state']));
}

/* ── Activate new repository ───────────────────────────────────────── */

let combo = null;

function publicWarning(name) {
  return alertHtml('warning', 'Public repositories should not use CI-Plane',
    `Anyone can open a pull request against ${esc(name)}, and its workflows would then run that person's code in privileged containers on your workers, ` +
    'with access to everything on them. Activate it only if nobody outside your team can run its workflows.');
}

/** The dialog that activates one of the repositories of an account that are not active yet. */
function openActivate(account, opener) {
  const dialog = $('#activate-dialog');
  const form = $('#activate-form');
  const body = $('#activate-body');
  const submit = $('#activate-submit');
  const label = $('#activate-submit-label');
  const choices = account.repos.filter((p) => !p.enabled);
  if (combo) {
    combo.destroy();
    combo = null;
  }
  $('#activate-title').textContent = `Activate a repository of ${account.owner}`;
  label.textContent = 'Activate';
  if (!choices.length) {
    submit.hidden = true;
    DS.dom.morphHtml(body, `<p class="ds-dialog__text">${account.repos.length
      ? `Every repository the app of ${esc(account.owner)} sees is active already.`
      : `The app of ${esc(account.owner)} sees no repository yet.`} To add one, choose it for the app on GitHub, then come back here.</p>` +
      `<p><a class="ds-btn ds-btn--tonal" href="${esc(account.installUrl)}">Choose repositories on GitHub${icon('external', 16)}</a></p>`);
    form.onsubmit = (event) => event.preventDefault();
    DS.overlay.open(dialog, { opener });
    return;
  }
  submit.hidden = false;
  DS.dom.morphHtml(body,
    `<p class="ds-dialog__text">Its jobs run on your workers from now on. Repositories the app of ${esc(account.owner)} does not see are not listed: choose them for the app on GitHub first.</p>` +
    '<div class="ds-field"><label class="ds-field__label" for="activate-repo">Repository</label>' +
      '<div class="ds-combo" id="activate-combo">' +
        '<input class="ds-input ds-combo__input" id="activate-repo" role="combobox" aria-expanded="false" aria-controls="activate-list" aria-autocomplete="list" autocomplete="off" spellcheck="false" aria-describedby="activate-repo-hint">' +
        `<button class="ds-combo__clear" type="button" aria-label="Clear the repository" hidden>${icon('close', 20)}</button>` +
        `<button class="ds-combo__toggle" type="button" tabindex="-1" aria-label="Show all repositories">${icon('chevronDown', 20)}</button>` +
        '<div class="ds-combo__popup" hidden><ul class="ds-combo__list" id="activate-list" role="listbox" aria-label="Repositories"></ul>' +
        '<p class="ds-combo__status" role="status"></p></div>' +
      '</div>' +
      `<small class="ds-field__hint" id="activate-repo-hint">Type a part of its name. ${choices.length} ${choices.length === 1 ? 'repository is' : 'repositories are'} not active.</small></div>` +
    '<div id="activate-warning"></div>');
  const input = $('#activate-repo');
  const byId = new Map(choices.map((p) => [String(p.id), p]));
  combo = DS.combobox.create($('#activate-combo'), {
    items: choices.map((p) => ({ value: String(p.id), label: p.fullName, meta: p.private ? 'Private' : 'Public' })),
  });
  // What the field names: the choice, else a name typed out in full.
  const chosen = () => byId.get(String(combo.get() ?? '')) ||
    choices.find((p) => p.fullName.toLowerCase() === input.value.trim().toLowerCase());
  const showChoice = () => {
    const p = chosen();
    setError(input, '');
    DS.dom.morphHtml($('#activate-warning'), p && !p.private ? publicWarning(p.fullName) : '');
    label.textContent = p && !p.private ? 'Activate anyway' : 'Activate';
  };
  combo.on('change', showChoice);
  input.addEventListener('input', showChoice);
  form.onsubmit = async (event) => {
    event.preventDefault();
    const p = chosen();
    if (!p) {
      setError(input, input.value.trim()
        ? `${account.owner} has no repository of that name that is not active yet. Choose one from the list.`
        : 'Choose the repository to activate.');
      input.focus();
      return;
    }
    try {
      await M.busy(event.submitter || submit, () => api.patch(`/api/repos/${p.id}`, { enabled: true }));
    } catch (error) {
      setError(input, error.message);
      input.focus();
      return;
    }
    DS.overlay.close(dialog);
    toast(`${p.fullName} is active: its jobs run on CI-Plane now.`);
    ctx.refresh(new Set(['state']));
  };
  DS.overlay.open(dialog, { opener });
}

export default {
  title: 'Repositories',
  load() {
    return api.get('/api/accounts');
  },

  html(d) {
    const action = `<a class="ds-btn ds-btn--filled" href="#/repositories/add">${icon('plus', 16)}Add repository or organisation</a>`;
    const lead = 'The GitHub accounts and organisations whose jobs CI-Plane runs. Only the repositories you activate take jobs; the jobs of all others are ignored.';
    if (!d.accounts.length) {
      return head('Repositories', lead, action) + `<section class="ds-card">${empty({ glyph: 'folder', title: 'No GitHub account connected yet',
        text: 'Connect your personal account or an organisation: CI-Plane creates a GitHub App there in two clicks.',
        action: '<a class="ds-btn ds-btn--tonal" href="#/repositories/add">Connect GitHub</a>' })}</section>`;
    }
    return head('Repositories', lead, action) +
      alertHtml('', 'Only connect repositories you trust', 'Jobs run in privileged containers on your workers. Never use CI-Plane for public repositories that accept pull requests from forks.') +
      `<div class="ds-stack ds-stack--page" id="accounts">${cardsHtml(d)}</div>`;
  },

  update(d) {
    const stack = $('#accounts');
    if (!stack || !d.accounts.length) {
      DS.dom.morphHtml($('#page'), this.html(d));
      return;
    }
    M.flip(stack, (morph) => DS.dom.morphHtml(stack, cardsHtml(d), morph), { live: true });
  },

  async on(type, event) {
    const t = event.target;
    if (type === 'change') {
      if (t.hasAttribute('data-account')) {
        try {
          await api.patch(`/api/accounts/${t.getAttribute('data-account')}`, { enabled: t.checked });
        } catch (error) {
          t.checked = !t.checked;
          toastError(error, 'switch');
        }
      } else if (t.hasAttribute('data-limit-repo')) {
        saveLimit(t, `/api/repos/${t.getAttribute('data-limit-repo')}`, t.getAttribute('data-name'));
      } else if (t.hasAttribute('data-limit-account')) {
        saveLimit(t, `/api/accounts/${t.getAttribute('data-limit-account')}`, t.getAttribute('data-name'));
      }
      return;
    }
    if (type === 'keydown' && event.key === 'Enter' && t.matches('.cp-limit')) {
      event.preventDefault();
      t.blur();
      return;
    }
    if (type !== 'click') return;
    let el;
    if ((el = t.closest('[data-sync]'))) {
      try {
        await M.busy(el, () => api.post(`/api/accounts/${el.getAttribute('data-sync')}/sync`));
        toast('The repositories were read again from GitHub.');
      } catch (error) {
        toastError(error, 'sync');
      }
    } else if ((el = t.closest('[data-activate]'))) {
      const account = ctx.data.accounts.find((a) => String(a.id) === el.getAttribute('data-activate'));
      if (account) openActivate(account, el);
    } else if ((el = t.closest('[data-deactivate]'))) {
      const id = el.getAttribute('data-deactivate');
      const name = el.getAttribute('data-name');
      try {
        await setActive(id, false);
      } catch (error) {
        toastError(error, 'deactivate');
        return;
      }
      toast(`${name} is deactivated: its jobs are ignored.`, {
        action: { label: 'Undo', onClick: () => setActive(id, true).catch((error) => toastError(error, 'deactivate')) },
      });
    } else if ((el = t.closest('[data-remove-account]'))) {
      const name = el.getAttribute('data-name');
      let result = null;
      const ok = await DS.overlay.confirm({
        title: `Remove ${name}?`,
        text: `CI-Plane forgets the GitHub App of ${name} and its repositories; their jobs no longer run here. The app itself stays on GitHub until you delete it there.`,
        confirmLabel: `Remove ${name}`, destructive: true, opener: el,
        onConfirm: async () => { result = await api.del(`/api/accounts/${el.getAttribute('data-remove-account')}`); },
        errorText: `${name} could not be removed. Try again.`,
      });
      if (ok) {
        toast(`${name} was removed. Delete its GitHub App on GitHub too.`, {
          action: { label: 'Open on GitHub', onClick: () => window.open(result.settingsUrl, '_blank', 'noopener') },
        });
      }
    }
  },
};
