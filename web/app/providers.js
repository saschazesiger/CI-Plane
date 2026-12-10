/*
 * The providers of pools as the server describes them (About in
 * internal/provider/provider.go). Everything the interface says or asks
 * about a pool comes from here: it knows no provider by name, so a new one
 * needs no change in the interface.
 */
import * as api from './api.js';
import { ctx } from './main.js';
import { esc, icon, field, outLink, plural } from './ui.js';

const list = () => (ctx.data && ctx.data.providers) || [];

/** The description of a kind of pool; one CI-Plane does not run here any more still reads well. */
export function about(kind) {
  const a = list().find((x) => x.kind === kind) || { kind, label: 'Other provider', icon: 'plug' };
  return { ...a, machine: a.machine || { label: 'Machine' }, plans: a.plans || [], fields: a.fields || [], budgets: a.budgets || [], counter: a.counter || 'its provider' };
}

/** The kinds a new pool can have. */
export const offered = () => list().filter((a) => !a.retired).map((a) => about(a.kind));
export const glyph = (a, size = 20) => icon(window.DS.icons[a.icon] ? a.icon : 'cloud', size);

export const connectionsOf = (kind) => (ctx.data.connections || []).filter((c) => c.kind === kind);
export const ownerOf = (repo) => (repo || '').split('/')[0];
/** Whether the token of a connection sees the owner of a repository; its scopes are like gh/acme. */
export const sees = (c, repo) => !!repo && (c.scopes || []).some((s) => s.split('/').pop().toLowerCase() === ownerOf(repo).toLowerCase());

export const num = (v) => Math.round(v || 0).toLocaleString('en');
/** US dollars: $12, $0.54, $1,200.50. */
export const usd = (v) => {
  const cents = Math.round((v || 0) * 100);
  return `$${(cents / 100).toLocaleString('en', { minimumFractionDigits: cents % 100 ? 2 : 0, maximumFractionDigits: 2 })}`;
};

/** A plan in words: its minutes and its longest job. */
export function planText(plan) {
  const limit = plan.runLimitMin;
  return [plan.contract ? 'minutes by contract' : plan.includedMin ? `${num(plan.includedMin)} min a month` : '',
    limit ? `jobs up to ${limit % 60 ? plural(limit, 'minute') : plural(limit / 60, 'hour')}` : ''].filter(Boolean).join(', ');
}

/** The fields for the API token of a provider, and for the name CI-Plane shows for what it belongs to. */
export function tokenFields(a, id, keys, { name = '', stored = false } = {}) {
  const c = a.connection || { tokenLabel: 'API token', hint: '', placeholder: '' };
  return field(`${id}-token`, keys.token, c.tokenLabel, {
    attrs: `type="password" autocomplete="new-password" placeholder="${esc(stored ? 'Stored; enter a new one to replace it' : c.placeholder)}"`,
    hint: `${esc(c.hint)}${c.url ? ` ${outLink(c.url, 'Create a token')}` : ''}`,
  }) + field(`${id}-name`, keys.name, stored ? 'Name' : 'Name of the connection (optional)', { value: name, attrs: 'maxlength="60"',
    hint: `Shown in CI-Plane.${stored ? '' : ' Empty: the name the provider has for it.'}` });
}

/** Reads the pools, their providers and connections again after a change made here, and shows them. */
export async function reloadPools() {
  Object.assign(ctx.data, await api.get('/api/pools'));
  if (ctx.view && ctx.view.relist) ctx.view.relist();
}
