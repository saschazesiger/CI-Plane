/*
 * A pool as the Pools and the Workers page show it: its row, its side sheet,
 * and what can be done with it there. What it says comes from the
 * description of its provider (providers.js) and from the count the server
 * made of its usage.
 */
import * as api from './api.js';
import { ctx } from './main.js';
import { openPoolDialog } from './pool-dialog.js';
import { about, glyph, num, usd, ownerOf, planText } from './providers.js';
import {
  $, $$, M, esc, icon, ago, day, span, chip, meter, meterBlock, share, switchHtml, busyButton, alertHtml, outLink, toast, toastError,
} from './ui.js';

const DS = window.DS;

/* poolId: the pool in the sheet (or to open); checks: the last check of each pool, kept while the page is open. */
export const ps = { poolId: 0, checks: new Map() };

export const byOrder = (x, y) => x.tier - y.tier || x.position - y.position || x.id - y.id;

/** Renders the list of the page that shows the pools again, after a change made here. */
const relist = () => ctx.view && ctx.view.relist && ctx.view.relist();
const findPool = (id) => (ctx.data?.pools || []).find((p) => p.id === id);

/* ── What a pool has used ─────────────────────────────────────────── */

/** Numbers for the narrow meters of a row: 950, 9,500, 12.3K. */
const tight = (v) => (v >= 10000 ? v.toLocaleString('en', { notation: 'compact', maximumFractionDigits: 1 }) : num(v));

/** Something counted this month, with its limit if it has one; short is how the row writes its numbers. */
const measure = (label, name, used, limit, full = num, short = full) => {
  const text = (f) => (limit === null ? f(used) : `${f(used)} of ${f(limit)}`);
  // A budget of nothing is used up from the start.
  return { label, name, text: text(full), short: text(short), share: limit === null ? null : limit ? share(used, limit) : 1 };
};

/**
 * What is counted for a pool: lead is what its budget rests on, rest the
 * others. The same numbers make the meters of the row and the lines of the
 * sheet, whatever the provider and the budget.
 */
function measures(p) {
  const { count: c } = p;
  const kind = p.budgetKind || 'none';
  const limit = (k, v) => (kind === k && v > 0 ? v : null);
  const minutes = measure('Minutes', 'Runner minutes of this pool', c.minutes, limit('minutes', p.budgetMin), num, tight);
  const cost = (c.priced || kind === 'dollars') && measure('Cost', 'Cost', c.usd, limit('dollars', p.budgetUsd), usd);
  const credits = (c.credits > 0 || kind === 'credits') && measure('Credits', 'Credits', c.credits, limit('credits', p.budgetCredits), num, tight);
  const included = c.includedMin > 0 && measure('Included', 'Included minutes of the plan', c.included, c.includedMin, num, tight);
  const budgets = (p.usage.budgets || []).map((b) => ({ ...measure('Budget', `Budget of ${b.entity} for ${b.sku}`, b.consumedUsd, b.amountUsd, usd), stop: b.stop }));
  const tightest = budgets.filter((b) => b.stop).sort((x, y) => y.share - x.share)[0];
  const lead = (p.limitMin > 0 && included) ||
    { dollars: cost, credits, github: tightest, free: included, none: cost || credits }[kind] || minutes;
  const rest = [cost, included, credits, ...budgets, minutes].filter((m) => m && m !== lead);
  // In a narrow row the label has the room for it.
  const open = kind === 'none' ? ', no limit' : '';
  return { lead: { ...lead, text: lead.text + open, label: lead.label + open }, rest, cost: cost !== lead && cost, included: included !== lead && included };
}

/** A meter without the warning tones: a pool that is full is no problem. */
const plainMeter = (value, label, text) =>
  `<span class="ds-meter" role="meter" aria-label="${esc(label)}" aria-valuemin="0" aria-valuemax="100" aria-valuenow="${Math.round(value * 100)}" aria-valuetext="${esc(text)}" style="--ds-share: ${value.toFixed(3)}"></span>`;

function metersHtml(p) {
  const { lead, cost, included } = measures(p);
  const runners = `${p.active} of ${p.max}`;
  const block = (m, bar) => meterBlock(m.label, m.short, m.share === null ? '' : bar(m.share, `${m.name}, ${p.name}`, m.text));
  const blocks = [meterBlock('Runners', runners, plainMeter(share(p.active, p.max), `Runners of ${p.name} now`, runners)), block(lead, meter)];
  if (included) blocks.push(block(included, plainMeter));
  // A fourth takes a second line: not for a cost of nothing, which the sheet shows.
  if (cost && (!included || p.count.usd >= 0.005)) blocks.push(block(cost, plainMeter));
  // The columns of the rows stay in line.
  if (blocks.length < 3) blocks.push('<span class="cp-meter"></span>');
  return `<span class="cp-meters">${blocks.join('')}</span>`;
}

/** The lines of "This month" in the sheet. */
function usageLinesHtml(p, a) {
  const { lead, rest } = measures(p);
  const bar = (v, tone = '') => `<span class="ds-meter${tone}" aria-hidden="true" style="--ds-share: ${v.toFixed(3)}"></span>`;
  const line = (m) => {
    const alerts = m.stop === false; // a budget there that stops nothing
    const tone = alerts ? '' : m.share >= 1 ? ' ds-tone-error' : m.share >= 0.85 ? ' ds-tone-warning' : '';
    return `<li><span>${esc(m.name)}</span><strong>${esc(m.text)}${alerts ? ', only alerts' : m.share >= 1 ? ', used up' : ''}</strong>${m.share === null ? '' : bar(m.share, tone)}</li>`;
  };
  return `<li><span>Runners now</span><strong>${p.active} of ${p.max}</strong>${bar(share(p.active, p.max))}</li>` +
    [lead, ...rest].map(line).join('') +
    (p.budgetKind === 'github' && !(p.usage.budgets || []).length ? `<li><span>Budgets on ${esc(a.counter)}</span><strong>${p.usage.at ? 'None covers these minutes' : 'Not read yet'}</strong></li>` : '') +
    (p.count.billed >= 0.005 ? `<li><span>Billed to the whole account beyond the plan</span><strong>${usd(p.count.billed)}</strong></li>` : '');
}

/** What the numbers mean, where they come from, and what each machine took. */
function usageNotesHtml(p, a) {
  const u = p.usage;
  const read = u.at
    ? `Read from ${a.counter} ${ago(u.at)}.${u.periodEnd ? ` Its billing period ends on ${day(u.periodEnd)}.` : ''}`
    : 'CI-Plane counts the minutes of the runners it starts here itself.';
  const failed = u.error && !readingFails(p) ? ` ${u.at ? 'The latest reading failed' : `It cannot read the numbers of ${a.counter}`}: ${sentence(u.error)}` : '';
  const rows = (u.machines || []).map((m) => `<tr><td><code>${esc(m.sku)}</code></td><td class="ds-num">${num(m.minutes)}</td><td class="ds-num">${usd(m.grossUsd)}</td><td class="ds-num">${usd(m.netUsd)}</td></tr>`).join('');
  return (a.usage ? `<p class="ds-meta">${esc(a.usage)}</p>` : '') + `<p class="ds-meta">${esc(read + failed)}</p>` +
    (rows ? '<div class="ds-table-wrap"><table class="ds-table ds-density-tight"><caption class="ds-sr">Machines this month</caption><thead><tr>' +
      '<th scope="col">Machine</th><th scope="col" class="ds-num">Minutes</th><th scope="col" class="ds-num">List price</th><th scope="col" class="ds-num">Billed</th></tr></thead>' +
      `<tbody>${rows}</tbody></table></div>` : '');
}

/* ── Words ────────────────────────────────────────────────────────── */

const hm = (ms) => new Date(ms).toLocaleTimeString('en-GB', { hour: '2-digit', minute: '2-digit' });
const sentence = (text) => (/[.!?]$/.test(text) ? text : `${text}.`);
/** Whether a budget that rests on the provider's numbers goes on with old ones. */
const readingFails = (p) => !!p.usage.error && p.usage.at > 0 && !['none', 'minutes'].includes(p.budgetKind);
const noTunnel = (p, d) => about(p.kind).tunnel && !d.publicUrl;

function useText(p, short = false) {
  if (!p.afterSec) return short ? 'at once' : 'As soon as no worker or pool of a lower tier has room';
  const wait = `${Math.round((p.afterSec / 60) * 10) / 10} min`;
  return short ? `for jobs waiting ${wait}` : `Only for jobs that have waited ${wait}`;
}

/** The monthly budget of a pool in words. */
function budgetText(p, a) {
  const amount = { minutes: `${num(p.budgetMin)} runner minutes`, dollars: usd(p.budgetUsd), credits: `${num(p.budgetCredits)} credits` }[p.budgetKind];
  return amount || (a.budgets.find((b) => b.kind === p.budgetKind) || { label: 'No limit' }).label;
}

/** When a used-up budget lets the pool take jobs again. */
function againText(p) {
  const now = new Date();
  // Minutes count by calendar month, the rest by the provider's period.
  const next = p.budgetKind !== 'minutes' && p.usage.periodEnd ? new Date(p.usage.periodEnd) : new Date(now.getFullYear(), now.getMonth() + 1, 1);
  return `It takes jobs again on ${next.toLocaleDateString('en-GB', { day: 'numeric', month: 'long' })}${p.budgetKind === 'free' ? '' : ', or when its budget is raised'}.`;
}

function poolChip(p, d) {
  if (!p.enabled) return chip('', 'Switched off', 'ban');
  if (noTunnel(p, d)) return chip('error', 'No tunnel', 'wifiOff');
  if (p.paused) return chip('warning', `Paused until ${hm(p.pausedUntil)}`, 'clock');
  if (p.budgetWaits) return chip('warning', `Waits for ${about(p.kind).counter}`, 'alert');
  if (p.budgetStop) return chip('warning', 'Budget used up', 'wallet');
  return chip('ok', 'On', 'check');
}

/* ── The row ──────────────────────────────────────────────────────── */

export function poolRowHtml(p, d, withTier = false) {
  const a = about(p.kind);
  const current = ps.poolId === p.id && $('#sheet').open ? ' aria-current="true"' : '';
  const meta = [withTier ? `Tier ${p.tier}` : '', p.through === a.label ? '' : p.through, p.connection === p.through ? '' : p.connection, useText(p, true),
    `${p.standard || '–'}${p.large ? ` / large: ${p.large}` : ', no large jobs'}`].filter(Boolean).join(' · ');
  return `<li class="ds-list__item" data-ds-key="p${p.id}" data-pool="${p.id}"${current}>` +
    `<span class="ds-list__media" aria-hidden="true">${glyph(a)}</span>` +
    `<span class="ds-list__text"><span class="ds-list__title"><button class="ds-list__action" type="button" data-open-pool="${p.id}" id="pool-${p.id}">${esc(p.name)}</button> <span class="ds-tag ds-tone-neutral">${esc(a.label)}</span></span>` +
    `<span class="ds-list__meta">${esc(meta)}</span></span>` +
    metersHtml(p) + `<span class="cp-col-status">${poolChip(p, d)}</span>` +
    `<span class="ds-list__actions">${switchHtml({ id: `pool-enable-${p.id}`, attrs: `data-pool-enable="${p.id}"`, label: `${p.name} takes jobs`, checked: p.enabled, srLabel: true })}</span></li>`;
}

/* ── The sheet ────────────────────────────────────────────────────── */

/** The file the repository of a pool needs. */
function fileHtml(file, open) {
  if (!file) return '';
  return `<details class="ds-collapsible ds-disclosure" id="pool-file"${open ? ' open' : ''}><summary>The file in its repository${icon('chevronDown', 20, 'ds-chevron')}</summary><div class="ds-disclosure__body ds-stack">` +
    `<p class="ds-muted">${esc(file.hint)}</p>` +
    `<figure class="ds-code"><div class="ds-code__head ds-sm"><span class="ds-code__title">${esc(file.path)}</span><span class="ds-code__actions">` +
      '<button class="ds-btn ds-btn--quiet ds-btn--icon" type="button" aria-label="Copy the file" data-tip="Copy" data-copy="pool-file-content">' +
      `<span class="ds-icon-swap" data-swap="a"><span class="ds-icon-swap__a">${icon('copy', 20)}</span><span class="ds-icon-swap__b">${icon('check', 20)}</span></span></button></span></div>` +
      `<pre class="ds-code-block" id="pool-file-content" tabindex="0" aria-label="${esc(file.path)}"><code>${esc(file.content)}</code></pre></figure>` +
    '</div></details>';
}

/** What the last check of a pool found: ready, or what is missing and the way to add it. */
function checkHtml(p) {
  const c = ps.checks.get(p.id);
  if (!c) return '';
  if (!c.problems.length) return alertHtml('success', 'Ready', `${esc(p.name)} has everything it needs to start runners.`);
  return alertHtml('warning', `${p.name} is not ready`, c.problems.map((x) => esc(sentence(x))).join('</p><p>'),
    (c.addUrl ? `<a class="ds-btn ds-btn--text ds-sm" href="${esc(c.addUrl)}" target="_blank" rel="noopener">Add what is missing${icon('external', 16)}</a>` : '') +
    busyButton('ds-btn ds-btn--text ds-sm', 'Check again', 'Checking', 'Checked', 'data-act="pool-check"'));
}

/** Why a pool takes no jobs now, or may stop soon. */
function notesHtml(p, a, d) {
  let html = '';
  if (noTunnel(p, d)) {
    html += alertHtml('error', 'Cloudflare tunnel not connected', 'The machines of this pool could not reach CI-Plane, so it takes no jobs until the tunnel is up.',
      `<a class="ds-btn ds-btn--text ds-sm" href="#/settings?section=cloudflare">Open the settings${icon('arrowRight', 16)}</a>`);
  }
  if (p.paused) {
    html += alertHtml('warning', `Pauses until ${hm(p.pausedUntil)}`,
      `${esc(sentence(p.pauseReason || 'A runner did not start'))} CI-Plane tries it again by itself then; if that fails too, it pauses for ${span(p.nextPauseSec * 1000)}.`,
      busyButton('ds-btn ds-btn--text ds-sm', 'Try again now', 'Starting', 'Started', 'data-act="pool-resume"'));
  }
  if (p.budgetWaits) {
    html += alertHtml('warning', `Waits for its usage from ${a.counter}`, `${esc(sentence(p.budgetStop))} It takes jobs again once CI-Plane can read it.`,
      busyButton('ds-btn ds-btn--text ds-sm', 'Check', 'Checking', 'Checked', 'data-act="pool-check"'));
  } else if (p.budgetStop) {
    html += alertHtml('warning', 'The budget of this month is used up', `${esc(sentence(p.budgetStop))} ${esc(againText(p))}`);
  }
  if (readingFails(p) && !p.budgetWaits) {
    html += alertHtml('warning', `CI-Plane cannot read the numbers of ${a.counter}`,
      `${esc(sentence(p.usage.error))} It goes on with the last reading, from ${esc(ago(p.usage.at))}, for up to three hours.`);
  }
  return html;
}

function factsHtml(p, a, d) {
  const none = (text) => `<span class="ds-muted">${text}</span>`;
  const code = (text) => `<code>${esc(text)}</code>`;
  const plan = a.plans.find((x) => x.id === p.plan);
  const owner = p.repo && ((d.repos || []).find((r) => r.accountId === p.accountId && r.fullName.toLowerCase() === p.repo.toLowerCase()) || {}).owner;
  const facts = [
    ['Provider', esc(a.label)],
    a.connection && [a.connection.label, p.connection ? esc(p.connection) : none('None: choose one under Edit')],
    p.repo && ['Repository', outLink(`https://github.com/${p.repo}`, p.repo)],
    p.repo && ['Account for runners', owner ? esc(owner) : `None sees this repository: connect ${esc(ownerOf(p.repo))} under Pools, and the pool moves to it by itself`],
    a.plans.length ? ['Plan', plan ? `${esc(plan.label)} <span class="ds-meta">(${esc(planText(plan))})</span>` : none('Unknown: choose it under Edit')]
      : p.usage.plan && ['Plan', esc(p.usage.plan)],
    ...a.fields.filter((f) => (p.config || {})[f.key] && (!f.budget || f.budget === p.budgetKind)).map((f) => [f.label.replace(/ \(optional\)$/, ''), code(p.config[f.key])]),
    ['Tier', `${p.tier} <span class="ds-meta">(takes turns with the others of tier ${p.tier})</span>`],
    ['Use', esc(useText(p))],
    ['Runners at the same time', String(p.max)],
    [`${a.machine.label} for standard jobs`, code(p.standard)],
    [`${a.machine.label} for large jobs`, p.large ? code(p.large) : none('None: large jobs never go here')],
    p.runLimitMin && ['Longest job', span(p.runLimitMin * 60000)],
    ['Monthly budget', esc(budgetText(p, a))],
    ['Added', day(p.createdAt)],
  ].filter(Boolean);
  return `<dl class="ds-facts ds-facts--rows">${facts.map(([k, v]) => `<div><dt>${esc(k)}</dt><dd>${v}</dd></div>`).join('')}</dl>`;
}

function sheetHtml(p, d, fileOpen) {
  const a = about(p.kind);
  // The key: another pool gets a sheet of its own, not the switch of the last one as it was left.
  return `<div class="ds-stack" data-ds-key="pool-${p.id}">` +
    `<div class="cp-row">${poolChip(p, d)}</div>` +
    notesHtml(p, a, d) + `<div class="ds-stack" id="pool-check" aria-live="polite">${checkHtml(p)}</div>` +
    switchHtml({ id: 'sheet-pool-enable', attrs: `data-pool-enable="${p.id}"`, label: 'Takes jobs', checked: p.enabled, hint: 'Off: no new runners start here; running jobs finish.' }) +
    '<div class="cp-row">' +
      `<button class="ds-btn" type="button" data-act="pool-edit" aria-haspopup="dialog">${icon('pencil', 16)}Edit</button>` +
      busyButton('ds-btn', 'Check', 'Checking', 'Checked', 'data-act="pool-check"', 'shieldCheck') +
      '<button class="ds-btn ds-btn--text" type="button" data-act="pool-remove">Remove ...</button>' +
    '</div>' +
    `<p class="ds-meta">Check asks ${esc(a.counter)} whether this pool has everything it needs to start runners.</p>` +
    '<h3 class="ds-card__subtitle">This month</h3>' +
    `<ul class="ds-kv-list ds-kv-list--bars">${usageLinesHtml(p, a)}</ul>` + usageNotesHtml(p, a) +
    factsHtml(p, a, d) + fileHtml(a.file, fileOpen) + '</div>';
}

const subtitle = (p) => `${about(p.kind).label} · tier ${p.tier}`;

export function openPool(id, opener) {
  const p = findPool(id);
  if (!p) {
    toast('This pool does not exist any more.', { kind: 'info' });
    return;
  }
  ps.poolId = id;
  ctx.openSheet({ title: p.name, subtitle: subtitle(p), html: sheetHtml(p, ctx.data, !!ps.checks.get(id)?.problems.length), opener });
  relist();
}

export function refreshPoolSheet() {
  if (!ps.poolId || !$('#sheet').open || !ctx.sheetOwner || !ctx.sheetOwner.pools) return;
  const p = findPool(ps.poolId);
  if (!p) {
    ctx.closeSheet();
    return;
  }
  $('#sheet-title').textContent = p.name;
  $('#sheet-subtitle').textContent = subtitle(p);
  DS.dom.morphHtml(ctx.sheetBody, sheetHtml(p, ctx.data, !!$('#pool-file')?.open));
}

/* ── Actions ──────────────────────────────────────────────────────── */

/** Asks whether a pool would work, and shows what came out in its sheet. */
export async function checkPool(id, button = null) {
  let r;
  try {
    const ask = () => api.post(`/api/pools/${id}/check`);
    r = await (button ? M.busy(button, ask) : ask());
  } catch (error) {
    toastError(error, 'pool-check');
    return;
  }
  const problems = r.problems || [];
  ps.checks.set(id, { problems, addUrl: r.addUrl });
  refreshPoolSheet();
  // Not ready: the file is what is missing most of the time.
  if (problems.length && $('#pool-file')) $('#pool-file').open = true;
  const name = findPool(id)?.name || 'The pool';
  DS.overlay.announce(problems.length ? `${name} is not ready. ${problems.join(' ')}` : `${name} is ready.`);
}

async function resumePool(id, button) {
  try {
    await M.busy(button, () => api.post(`/api/pools/${id}/resume`));
    toast('Tried again: the pause is over.');
  } catch (error) {
    toastError(error, 'pool-resume');
  }
  ctx.refresh(new Set(['state']));
}

/** The switch of a pool, in its row or its sheet: both show the change at once. */
export async function setPoolEnabled(input) {
  const id = Number(input.getAttribute('data-pool-enable'));
  const show = (on) => $$(`[data-pool-enable="${id}"]`).forEach((other) => { other.checked = on; });
  const on = input.checked;
  show(on);
  try {
    await api.patch(`/api/pools/${id}`, { enabled: on });
  } catch (error) {
    show(!on);
    toastError(error, 'pool-enable');
  }
}

async function removePool(p, opener) {
  const a = about(p.kind);
  let failed = null;
  const ok = await DS.overlay.confirm({
    title: `Remove ${p.name}?`,
    text: `CI-Plane stops starting runners on ${p.name} and forgets it.` +
      (p.connection ? ` ${p.connection} stays connected.` : '') +
      (a.file && p.repo ? ` The file ${a.file.path} stays in ${p.repo} until you delete it there.` : ''),
    confirmLabel: `Remove ${p.name}`,
    destructive: true,
    opener,
    // The server says why it refuses (runners on it right now): show its words.
    onConfirm: () => api.del(`/api/pools/${p.id}`).catch((error) => { failed = error; }),
  });
  if (!ok) return;
  if (failed) {
    toastError(failed, 'pool-remove');
    return;
  }
  ps.poolId = 0;
  ps.checks.delete(p.id);
  ctx.data.pools = ctx.data.pools.filter((o) => o.id !== p.id);
  ctx.closeSheet();
  relist();
  toast(`${p.name} was removed.`);
  ctx.refresh(new Set(['state']));
}

/** A click in the sheet of a pool. */
export function poolSheetAction(target) {
  const button = target.closest('[data-act]');
  const p = findPool(ps.poolId);
  if (!button || !p) return;
  const act = { 'pool-edit': () => openPoolDialog(p, button), 'pool-check': () => checkPool(p.id, button),
    'pool-resume': () => resumePool(p.id, button), 'pool-remove': () => removePool(p, button) }[button.getAttribute('data-act')];
  if (act) act();
}
