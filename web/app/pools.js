/*
 * The Pools page: runners on machines of other providers. It lists the
 * pools (pool-sheet.js has their rows and their sheet, pool-dialog.js the
 * form to add or edit one) and what they are connected with
 * (connections.js). The Workers page shows the pools too, in their order of
 * use.
 */
import * as api from './api.js';
import { ctx } from './main.js';
import { connectionsHtml, connectionsClick } from './connections.js';
import { openPoolDialog } from './pool-dialog.js';
import { byOrder, openPool, poolRowHtml, poolSheetAction, ps, refreshPoolSheet, setPoolEnabled } from './pool-sheet.js';
import { offered } from './providers.js';
import { $, icon, head, empty } from './ui.js';

const DS = window.DS;

function poolsHtml(d) {
  if (!d.pools.length) {
    return empty({ glyph: 'cloud', title: 'No pool yet',
      text: 'A pool runs jobs on machines of another provider: to take the overflow when your workers are full, or to use up free minutes first.',
      action: offered().length ? '<button class="ds-btn ds-btn--tonal" type="button" data-act="add-pool" aria-haspopup="dialog">Add the first pool</button>' : '' });
  }
  return '<div class="ds-card__row"><h2 class="ds-card__title" id="pools-title">Pools</h2></div>' +
    '<p class="ds-muted">Each pool is used in its tier, where workers and pools take turns; the Workers page shows the whole order.</p>' +
    `<ul class="ds-list ds-list--interactive" id="pools-list" aria-labelledby="pools-title">${[...d.pools].sort(byOrder).map((p) => poolRowHtml(p, d, true)).join('')}</ul>`;
}

/* The parameters of the address the view last took its pool from; null before the first load and after leaving. */
let applied = null;

const view = {
  title: 'Pools',
  pools: true, // it shows pools and their sheet
  async load(params) {
    // Only when the address changed: a refresh of the data must not forget
    // the pool whose sheet a click opened.
    const key = params.toString();
    if (key !== applied) {
      applied = key;
      ps.poolId = Number(params.get('pool')) || 0;
    }
    const [p, a, w] = await Promise.all([api.get('/api/pools'), api.get('/api/runner-accounts'), api.get('/api/workers')]);
    return { ...p, runnerAccounts: a.accounts, workers: w.workers };
  },

  html(d) {
    return head('Pools', 'Runners on machines of other providers, for the jobs your workers have no room for.',
      offered().length ? `<button class="ds-btn ds-btn--filled" type="button" data-act="add-pool" aria-haspopup="dialog">${icon('plus', 16)}Add pool</button>` : '') +
      `<section class="ds-card" id="pools-card" aria-label="Pools">${poolsHtml(d)}</section>` +
      `<section class="ds-card" id="connections-card" aria-labelledby="connections-title">${connectionsHtml(d)}</section>`;
  },

  mount() {
    if (ps.poolId) openPool(ps.poolId, null);
  },

  update() {
    this.relist();
    if (ps.poolId) refreshPoolSheet();
  },

  relist() {
    DS.dom.morphHtml($('#pools-card'), poolsHtml(ctx.data));
    DS.dom.morphHtml($('#connections-card'), connectionsHtml(ctx.data));
  },

  leave() {
    applied = null;
  },

  sheetClosed() {
    const pool = ps.poolId;
    ps.poolId = 0;
    if (pool) this.relist();
  },

  on(type, event) {
    const t = event.target;
    if (type === 'change' && t.hasAttribute('data-pool-enable')) setPoolEnabled(t);
    if (type !== 'click' || connectionsClick(t)) return;
    const row = t.closest('[data-open-pool]');
    const add = t.closest('[data-act="add-pool"]');
    if (row) openPool(Number(row.getAttribute('data-open-pool')), row);
    else if (add) openPoolDialog(null, add);
  },

  sheet(type, event) {
    if (type === 'change' && event.target.hasAttribute('data-pool-enable')) setPoolEnabled(event.target);
    if (type === 'click') poolSheetAction(event.target);
  },
};

export default view;
