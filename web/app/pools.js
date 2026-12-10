/*
 * Pools: runners on machines of other providers (GitHub-hosted runners,
 * Blacksmith, CircleCI, Depot, others), started through the relay workflow in
 * a private repository, through a pipeline of a CircleCI project, or in a
 * sandbox of Depot. A new pool names only its kind and its repository, or its
 * organisation on Depot; the server sets up the rest. The page lists the
 * pools, the accounts for runners (GitHub accounts whose app only starts that
 * workflow and writes it), the CircleCI accounts and the organisations on
 * Depot. They are kept apart from the repository integration: CI-Plane runs no jobs of theirs and registers
 * no runners there. The sheet and the dialog of a pool are shared with the
 * Workers page, which shows the pools in its order of use.
 */
import * as api from './api.js';
import { ctx } from './main.js';
import {
  $, $$, M, esc, icon, head, ago, day, span, plural, chip, meter, meterBlock, share, empty,
  switchHtml, busyButton, alertHtml, toast, toastError, setError, showFieldErrors, clearErrors,
} from './ui.js';

const DS = window.DS;
const MAX_TIER = 9;

/* poolId: the pool in the sheet (or to open); checks: the last check of each pool, kept while the page is open. */
export const ps = { poolId: 0, checks: new Map() };

/** Renders the list of the page that shows the pools again, after a change made here. */
const relist = () => ctx.view && ctx.view.relist && ctx.view.relist();

/** Who starts the runs of a pool: the app of an account, or the token of CircleCI or Depot. */
function appText(p, d) {
  if (isDepot(p)) return p.depotAccount ? 'The API token of its organisation on Depot' : 'No API token of Depot: connect the organisation under Pools, Accounts for runners';
  if (isCircle(p)) {
    if (p.circleAccount) return 'The API token of its CircleCI account';
    if (!p.hasCircleToken) return 'No API token of CircleCI: connect a CircleCI account under Pools, Accounts for runners';
    return 'The API token of CircleCI stored for this pool';
  }
  const r = (d.repos || []).find((x) => x.accountId === p.accountId && x.fullName.toLowerCase() === p.repo.toLowerCase());
  if (r) return `The app of ${r.owner}, an account for runners`;
  const owner = (p.repo || '').split('/')[0];
  return `No account for runners sees this repository: connect ${owner} under Accounts for runners, and the pool moves to it by itself`;
}

const RELAY_FILE = '.github/workflows/ci-plane-relay.yml';
const CIRCLE_FILE = '.circleci/config.yml';

/** Whether a pool (or a kind) runs its runners on CircleCI. */
const isCircle = (p) => (typeof p === 'string' ? p : p.kind) === 'circleci';
/** Whether a pool (or a kind) runs its runners in sandboxes of Depot: they start from no repository, and nothing has to reach CI-Plane. */
const isDepot = (p) => (typeof p === 'string' ? p : p.kind) === 'depot';
/** Where a pool starts its runners: its relay repository, its CircleCI project, or its organisation on Depot. */
const through = (p) => (isCircle(p) ? (p.circleci && p.circleci.project) || '' : isDepot(p) ? p.depotAccount || '' : p.repo);

/* ── CircleCI accounts: whose token a pool on CircleCI uses ─────────── */

const circleAccounts = () => (ctx.data && ctx.data.circleciAccounts) || [];
/** The organisation of a project's slug on CircleCI: gh/acme of gh/acme/relay; '' without one. */
const slugOrg = (project) => {
  const parts = (project || '').split('/');
  return parts.length === 3 && parts[0] && parts[1] ? `${parts[0]}/${parts[1]}` : '';
};
/** The account the server picks when none is chosen, as CircleAccountFor does: the first that sees the organisation, else the first. */
function autoCircleAccount(org) {
  const list = circleAccounts();
  const want = (org || '').toLowerCase();
  return (want && list.find((a) => (a.orgs || []).some((o) => o.toLowerCase() === want))) || list[0] || null;
}
/** The organisations an account sees, in words. */
const orgsText = (a) => ((a.orgs || []).length ? a.orgs.join(', ') : 'Organisations not read yet: enter the token again to read them');

/* The plans of CircleCI by the longest job they allow, in minutes. */
const CIRCLE_PLANS = { 60: 'Free', 180: 'Performance', 300: 'Scale' };
/** The longest job of a plan in words: 1 hour, 5 hours, 90 minutes. */
const jobLimit = (min) => (min % 60 ? plural(min, 'minute') : plural(min / 60, 'hour'));
const planName = (min) => CIRCLE_PLANS[min] || 'Another plan';

/* ── Depot ─────────────────────────────────────────────────────────── */

const depotAccounts = () => (ctx.data && ctx.data.depotAccounts) || [];
/* The plans of Depot, with the sandbox minutes a month that come with them. */
const DEPOT_PLANS = { developer: ['Developer', 2000], startup: ['Startup', 20000], business: ['Business', 0] };
const depotPlanName = (plan) => (DEPOT_PLANS[plan] || ['Another plan', 0])[0];
const depotPlan = (p) => (p.depot && p.depot.plan) || '';

/* The providers of pools: a short name for the row and a glyph. */
const KINDS = {
  github: ['GitHub-hosted', 'cloud'],
  blacksmith: ['Blacksmith', 'wrench'],
  circleci: ['CircleCI', 'circleDot'],
  depot: ['Depot', 'box'],
  custom: ['Other provider', 'plug'],
};
export const kindName = (kind) => (KINDS[kind] || KINDS.custom)[0];
export const kindGlyph = (kind) => (KINDS[kind] || KINDS.custom)[1];


/* ── Pools: what a row and the sheet say ──────────────────────────── */

const hm = (ms) => new Date(ms).toLocaleTimeString('en-GB', { hour: '2-digit', minute: '2-digit' });
const minutes = (sec) => `${Math.round((sec / 60) * 10) / 10} min`;
const sentence = (text) => (/[.!?]$/.test(text) ? text : `${text}.`);
const budgetKind = (p) => p.budgetKind || 'minutes';
const ownerOf = (repo) => (repo || '').split('/')[0];
/** US dollars: $12, $0.54, $1,200.50. */
const usd = (v) => {
  const cents = Math.round((v || 0) * 100);
  return `$${(cents / 100).toLocaleString('en', { minimumFractionDigits: cents % 100 ? 2 : 0, maximumFractionDigits: 2 })}`;
};
const usage = (p) => p.usage || { machines: [], budgets: [] };
const num = (v) => (v || 0).toLocaleString('en');
/** Whose numbers a pool's budget rests on. */
const counter = (p) => (isCircle(p) ? 'CircleCI' : isDepot(p) ? 'Depot' : 'GitHub');
/** Credits a minute, like 20 or 2.5. */
const rate = (v) => (Math.round((v || 0) * 10) / 10).toLocaleString('en');
/** Whose included minutes a pool uses: those of its enterprise, or of the owner of its repository. */
const planOwner = (p) => (p.enterprise ? `the enterprise ${p.enterprise}` : ownerOf(p.repo));
/** The budget on GitHub that stops usage and is closest to being used up. */
function tightest(p) {
  const fill = (b) => (b.amountUsd ? b.consumedUsd / b.amountUsd : b.consumedUsd > 0 ? 1 : 0);
  return (usage(p).budgets || []).filter((b) => b.stop).sort((x, y) => fill(y) - fill(x))[0] || null;
}

/** The first day of next month, when a used-up budget starts again. */
function nextMonth() {
  const now = new Date();
  return new Date(now.getFullYear(), now.getMonth() + 1, 1).toLocaleDateString('en-GB', { day: 'numeric', month: 'long' });
}

/** When a used-up budget starts again: next month, or with Depot's next billing period. */
const budgetAgain = (p) => (isDepot(p) && usage(p).periodEnd && budgetKind(p) !== 'minutes'
  ? new Date(usage(p).periodEnd).toLocaleDateString('en-GB', { day: 'numeric', month: 'long' })
  : nextMonth());

function useText(p, short = false) {
  if (!p.afterSec) return short ? 'at once' : 'As soon as no worker or pool of a lower tier has room';
  return short ? `for jobs waiting ${minutes(p.afterSec)}` : `Only for jobs that have waited ${minutes(p.afterSec)}`;
}

/** Where the runners of a pool start, for its row and the remove dialog. */
const throughText = (p) => through(p) || (isCircle(p) ? 'no CircleCI project' : isDepot(p) ? 'no organisation on Depot' : 'no repository');

function machinesText(p) {
  return `${p.standard || '–'}${p.large ? ` / large: ${p.large}` : ', no large jobs'}`;
}

export function poolChip(p, d) {
  if (!p.enabled) return chip('', 'Switched off', 'ban');
  if (!d.publicUrl && !isDepot(p)) return chip('error', 'Tunnel not connected', 'wifiOff');
  if (p.paused) return chip('warning', `Paused until ${hm(p.pausedUntil)}`, 'clock');
  if (p.budgetWaits) return chip('warning', `Waits for ${counter(p)}`, 'alert');
  if (p.budgetStop) return chip('warning', 'Budget used up', 'wallet');
  return chip('ok', 'On', 'check');
}

/** A share without the warning tones: a pool that is full is no problem. */
function plainMeter(value, label, text) {
  return `<span class="ds-meter" role="meter" aria-label="${esc(label)}" aria-valuemin="0" aria-valuemax="100" aria-valuenow="${Math.round(value * 100)}" aria-valuetext="${esc(text)}" style="--ds-share: ${value.toFixed(3)}"></span>`;
}

/** Whether a pool's cost is known whatever its budget: on Depot it is, but for the contract of the Business plan. */
const showsCost = (p) => isDepot(p) && !!usage(p).at && usage(p).includedMin > 0;

/** The included minutes of Depot's plan in the row, where they are not its budget: they show with every budget. */
function planMeterHtml(p) {
  if (!showsCost(p) || p.limitMin > 0) return '<span class="cp-meter"></span>';
  const short = (v) => (v || 0).toLocaleString('en', { notation: 'compact', maximumFractionDigits: 1 });
  const text = `${num(p.includedUsedMin)} of ${num(usage(p).includedMin)}`;
  return meterBlock('Included', `${short(p.includedUsedMin)} of ${short(usage(p).includedMin)}`, plainMeter(share(p.includedUsedMin, usage(p).includedMin), 'Included sandbox minutes of the plan this month', `${text} minutes`));
}

/** The budget of a pool in the row: what it used of what it may, with a meter where there is a limit. */
function budgetMeterHtml(p) {
  const kind = budgetKind(p);
  if (kind === 'dollars') {
    const text = `${usd(p.spentUsd)} of ${usd(p.budgetUsd)}`;
    return meterBlock('Cost', text, meter(share(p.spentUsd, p.budgetUsd), `Cost of ${p.name} this month`, text));
  }
  if (p.limitMin > 0) {
    const text = `${num(p.includedUsedMin)} of ${num(p.limitMin)}`;
    return meterBlock('Included', text, meter(share(p.includedUsedMin, p.limitMin), `Included minutes of the plan this month`, `${text} minutes`));
  }
  const b = kind === 'github' ? tightest(p) : null;
  if (b) {
    const text = `${usd(b.consumedUsd)} of ${usd(b.amountUsd)}`;
    return meterBlock('Budget', text, meter(b.amountUsd ? share(b.consumedUsd, b.amountUsd) : 1, `Budget on GitHub of ${b.entity}`, text));
  }
  if (kind === 'credits') {
    const text = `${num(p.credits)} of ${num(p.budgetCredits)}`;
    return meterBlock('Credits', text, meter(share(p.credits, p.budgetCredits), `CircleCI credits of ${p.name} this month`, `${text} credits`));
  }
  if (kind === 'minutes' && p.budgetMin) {
    const text = `${p.usedMin} of ${p.budgetMin}`;
    return meterBlock('Minutes', text, meter(share(p.usedMin, p.budgetMin), `Runner minutes of ${p.name} this month`, `${text} minutes`));
  }
  if (kind === 'minutes') return showsCost(p) ? meterBlock('Cost', `${usd(p.spentUsd)}, no limit`) : meterBlock('Minutes', `${num(p.usedMin)}, no limit`);
  return meterBlock('Minutes', `${num(p.usedMin)}${kind === 'free' ? ', included only' : ''}`);
}

function poolMetersHtml(p) {
  const runners = `${p.active} of ${p.max}`;
  return '<span class="cp-meters">' +
    meterBlock('Runners', runners, plainMeter(share(p.active, p.max), `Runners of ${p.name} now`, runners)) +
    budgetMeterHtml(p) + planMeterHtml(p) + '</span>';
}

/** The monthly budget of a pool in words. */
function budgetText(p) {
  if (isDepot(p) && budgetKind(p) !== 'minutes') {
    const included = `the ${num((DEPOT_PLANS[depotPlan(p)] || [])[1])} sandbox minutes of Depot's ${depotPlanName(depotPlan(p))} plan`;
    return budgetKind(p) === 'free' ? `Only ${included}` : `${usd(p.budgetUsd)} beyond ${included}`;
  }
  switch (budgetKind(p)) {
    case 'dollars': return `${usd(p.budgetUsd)}, as GitHub bills the minutes of ${p.repo}`;
    case 'free': return p.limitMin ? `Only the ${num(p.limitMin)} minutes included in the plan of ${ownerOf(p.repo)}` : `Only the minutes included in the plan of ${ownerOf(p.repo)}`;
    case 'github': return `The budgets set on GitHub for ${planOwner(p)}` + (p.limitMin ? `: no paid usage, so the ${num(p.limitMin)} minutes of the plan` : '');
    case 'credits': return `${num(p.budgetCredits)} CircleCI credits`;
    default: return p.budgetMin ? `${p.budgetMin.toLocaleString('en')} runner minutes` : isDepot(p) ? 'No limit: Depot bills everything beyond the plan' : 'No limit';
  }
}

/** When a used-up budget lets the pool take jobs again. */
function againText(p) {
  const kind = budgetKind(p);
  const raise = kind === 'github' ? ', or when the budget is raised on GitHub' : kind === 'free' ? '' : ', or when you raise its budget';
  if (p.limitMin && kind === 'github') return `It takes jobs again on ${nextMonth()}, or when a budget on GitHub allows paid usage.`;
  return `It takes jobs again on ${budgetAgain(p)}${raise}.`;
}

/** The lines of "This month" that are about the budget. */
function budgetLinesHtml(p) {
  const kind = budgetKind(p);
  const u = usage(p);
  const bar = (v) => `<span class="ds-meter${v >= 1 ? ' ds-tone-error' : v >= 0.85 ? ' ds-tone-warning' : ''}" aria-hidden="true" style="--ds-share: ${Math.min(v, 1).toFixed(3)}"></span>`;
  const minutesLine = (limit) => `<li><span>${p.limitMin > 0 ? 'Runner minutes of this pool' : 'Runner minutes'}</span><strong>${p.usedMin.toLocaleString('en')}${limit ? ` of ${limit.toLocaleString('en')}${p.budgetStop ? ', used up' : ''}` : kind === 'minutes' && !showsCost(p) ? ', no limit' : ''}</strong>` +
    `${limit ? bar(share(p.usedMin, limit)) : ''}</li>`;
  let html = '';
  switch (kind) {
    case 'dollars':
      html += `<li><span>${isDepot(p) ? 'Cost beyond the plan' : 'Cost'}</span><strong>${usd(p.spentUsd)} of ${usd(p.budgetUsd)}${p.budgetStop && !p.budgetWaits ? ', used up' : ''}</strong>${bar(share(p.spentUsd, p.budgetUsd))}</li>`;
      break;
    case 'free':
      if (!isDepot(p)) html += `<li><span>Billed for Actions minutes of ${esc(ownerOf(p.repo))}</span><strong>${u.at ? (u.accountNetUsd >= 0.005 ? `${usd(u.accountNetUsd)}: the included minutes are used up` : 'Nothing: within the included minutes') : 'Not read yet'}</strong></li>`;
      break;
    case 'github': {
      const list = u.budgets || [];
      html += list.length
        ? list.map((b) => (b.stop && !b.amountUsd
          ? `<li><span>Budget of ${esc(b.entity)} for ${esc(b.sku)}</span><strong>$0: no paid usage</strong></li>`
          : `<li><span>Budget of ${esc(b.entity)} for ${esc(b.sku)}</span><strong>${usd(b.consumedUsd)} of ${usd(b.amountUsd)}${b.stop ? (b.consumedUsd > 0 && b.consumedUsd >= b.amountUsd ? ', used up' : '') : ', only alerts'}</strong>` +
            `${bar(b.amountUsd ? share(b.consumedUsd, b.amountUsd) : b.consumedUsd > 0 ? 1 : 0)}</li>`)).join('')
        : `<li><span>Budgets on GitHub</span><strong>${u.at ? 'None covers these minutes' : 'Not read yet'}</strong></li>`;
      break;
    }
    case 'credits':
      html += `<li><span>CircleCI credits</span><strong>${num(p.credits)} of ${num(p.budgetCredits)}${p.budgetStop && !p.budgetWaits ? ', used up' : ''}</strong>${bar(share(p.credits, p.budgetCredits))}</li>`;
      break;
    default:
      if (showsCost(p)) html += `<li><span>Cost beyond the plan</span><strong>${usd(p.spentUsd)}${p.budgetMin ? '' : ', no limit'}</strong></li>`;
      if (isCircle(p)) html += `<li><span>Credits this month</span><strong>${num(p.credits)}</strong></li>`;
  }
  if (isDepot(p) && usage(p).at) {
    const all = usage(p).includedMin;
    html += `<li><span>Sandbox minutes of the organisation</span><strong>${num(p.includedUsedMin)}${all ? ` of ${num(all)} included` : ''}${all && p.includedUsedMin >= all ? ', used up' : ''}</strong>${all ? bar(share(p.includedUsedMin, all)) : ''}</li>`;
  } else if (p.limitMin > 0) {
    html += `<li><span>Included minutes of the plan</span><strong>${num(p.includedUsedMin)} of ${num(p.limitMin)}${p.includedUsedMin >= p.limitMin ? ', used up' : ''}</strong>${bar(share(p.includedUsedMin, p.limitMin))}</li>`;
  }
  return html + minutesLine(kind === 'minutes' ? p.budgetMin : 0);
}

/** What the included minutes are, where they are the limit, or what GitHub says about them otherwise. */
function includedNoteHtml(p) {
  const u = usage(p);
  if (!u.at || !u.includedMin || isDepot(p)) return '';
  const who = `all private repositories of ${esc(planOwner(p))}`;
  if (p.limitMin > 0) {
    return `<p class="ds-meta">The plan (${esc(u.plan)}) includes ${num(u.includedMin)} minutes a month, and ${who} use them; public repositories run free of charge. ` +
      `${budgetKind(p) === 'github' ? 'The budget on GitHub allows no paid usage, so GitHub stops the runs once they are used up' : 'This pool uses nothing beyond them'}: that is the limit of this pool.</p>`;
  }
  return `<p class="ds-meta">The plan (${esc(u.plan)}) includes ${num(u.includedMin)} minutes a month; ${who} have used ${num(Math.ceil(u.includedUsedMin))} of them.</p>`;
}

/** What CircleCI counted for the pool's project, or why CI-Plane estimates alone. */
function circleCountHtml(p) {
  const u = usage(p);
  const project = (p.circleci && p.circleci.project) || 'the project';
  if (!u.at) {
    return '<p class="ds-meta">CI-Plane estimates the credits from the minutes of the runners it starts here' +
      (u.error ? `. To see CircleCI's count: ${esc(sentence(u.error))}</p>` : ' until it has read the usage from CircleCI.</p>');
  }
  return `<p class="ds-meta">CircleCI counts ${num(Math.round(u.credits))} credits for the pipelines of ${esc(project)} this month` +
    (u.creditRate ? `, at ${rate(u.creditRate)} credits a minute` : '') +
    `; CI-Plane adds its estimate for the runner time CircleCI does not count yet. Read from CircleCI ${esc(ago(u.at))}.` +
    (u.error && budgetKind(p) === 'minutes' ? ` The latest reading failed: ${esc(sentence(u.error))}` : '') + '</p>';
}

/** What Depot counted for the organisation, or why it is not shown. */
function depotCountHtml(p) {
  const u = usage(p);
  const own = '<p class="ds-meta">The runner minutes are those of this pool, as CI-Plane counts them, whatever the size of the sandbox.';
  if (!u.at) return `${own} ${u.error ? `To see Depot's count: ${esc(sentence(u.error))}` : 'CI-Plane has not read the usage from Depot yet.'}</p>`;
  return `${own} Depot counts ${num(Math.round(u.includedUsedMin))} sandbox minutes of the whole organisation in this billing period` +
    (u.periodEnd ? `, which ends on ${esc(day(u.periodEnd))}` : '') +
    ': at 2 CPUs, so a minute with 4 CPUs counts twice. Depot CI and other sandboxes use the same minutes. ' +
    `CI-Plane adds its estimate for what Depot does not show yet. Read from Depot ${esc(ago(u.at))}.` +
    (u.error && budgetKind(p) === 'minutes' ? ` The latest reading failed: ${esc(sentence(u.error))}` : '') + '</p>';
}

/** What GitHub counted, per machine, or why CI-Plane counts alone. */
function githubCountHtml(p) {
  const u = usage(p);
  if (isCircle(p)) return circleCountHtml(p);
  if (isDepot(p)) return depotCountHtml(p);
  if (!u.at) {
    if (p.kind !== 'github') return '<p class="ds-meta">CI-Plane counts the minutes of the runners it starts here itself; the provider\'s bill may round them differently.</p>';
    const shared = (ctx.data.pools || []).some((o) => o.id !== p.id && o.repo.toLowerCase() === p.repo.toLowerCase());
    if (shared) return `<p class="ds-meta">CI-Plane counts the minutes of the runners it starts here itself: another pool uses ${esc(p.repo)} too, and GitHub bills by repository.</p>`;
    return '<p class="ds-meta">CI-Plane counts the minutes of the runners it starts here itself' +
      (u.error ? `. To see GitHub's count and price per machine: ${esc(sentence(u.error))}</p>` : ' until it has read GitHub\'s billing.</p>');
  }
  const mins = (v) => (Math.round(v * 10) / 10).toLocaleString('en');
  const rows = (u.machines || []).map((m) => `<tr><td><code>${esc(m.sku)}</code></td><td class="ds-num">${mins(m.minutes)}</td><td class="ds-num">${usd(m.grossUsd)}</td><td class="ds-num">${usd(m.netUsd)}</td></tr>`).join('');
  return `<p class="ds-meta">GitHub counts ${mins(u.minutes)} minutes of ${esc(p.repo)} this month, CI-Plane ${p.ownMin.toLocaleString('en')}: the higher one counts, as GitHub shows its numbers a few hours late. Read from GitHub ${esc(ago(u.at))}.</p>` +
    (rows ? '<div class="ds-table-wrap"><table class="ds-table ds-density-tight"><caption class="ds-sr">Machines this month, as GitHub bills them</caption><thead><tr>' +
      '<th scope="col">Machine</th><th scope="col" class="ds-num">Minutes</th><th scope="col" class="ds-num">List price</th><th scope="col" class="ds-num">Billed</th></tr></thead>' +
      `<tbody>${rows}</tbody></table></div>` : '');
}

export function poolRowHtml(p, d, withTier = false) {
  const current = ps.poolId === p.id && $('#sheet').open ? ' aria-current="true"' : '';
  return `<li class="ds-list__item" data-ds-key="p${p.id}" data-pool="${p.id}"${current}>` +
    `<span class="ds-list__media" aria-hidden="true">${icon(kindGlyph(p.kind), 20)}</span>` +
    `<span class="ds-list__text"><span class="ds-list__title"><button class="ds-list__action" type="button" data-open-pool="${p.id}" id="pool-${p.id}">${esc(p.name)}</button> <span class="ds-tag ds-tone-neutral">${kindName(p.kind)}</span></span>` +
    `<span class="ds-list__meta">${withTier ? `Tier ${p.tier} · ` : ''}${esc(throughText(p))}${isCircle(p) && p.circleAccount ? ` · CircleCI account: ${esc(p.circleAccount)}` : ''} · ${esc(useText(p, true))} · ${esc(machinesText(p))}</span></span>` +
    poolMetersHtml(p) + `<span class="cp-col-status">${poolChip(p, d)}</span>` +
    `<span class="ds-list__actions">${switchHtml({ id: `pool-enable-${p.id}`, attrs: `data-pool-enable="${p.id}"`, label: `${p.name} takes jobs`, checked: p.enabled, srLabel: true })}</span></li>`;
}

/* ── Pools: the sheet ─────────────────────────────────────────────── */

/** The page of a CircleCI project's pipelines: its slug names the VCS by a short name the web app spells out. */
function circleUrl(project) {
  const [vcs, ...rest] = project.split('/');
  const long = { gh: 'github', bb: 'bitbucket', gl: 'gitlab' }[vcs] || vcs;
  return `https://app.circleci.com/pipelines/${[long, ...rest].map(encodeURIComponent).join('/')}`;
}

/** The config a CircleCI project needs, with the steps to set it up. */
function circleConfigHtml(p, d, open) {
  if (!d.circleciConfig) return '';
  const branch = p.circleci && p.circleci.branch;
  // Chosen by its repository: CI-Plane committed the file and set up the project itself.
  const steps = p.repo
    ? `<p class="ds-muted">CI-Plane keeps this file as <code>${CIRCLE_FILE}</code> in ${esc(p.repo)}, set up as a project on CircleCI. Check says whether both are in order.</p>`
    : '<div class="ds-prose ds-prose--dense"><ol>' +
      '<li>Create a private repository for the relay and set it up as a project on CircleCI.</li>' +
      `<li>Commit this file as <code>${CIRCLE_FILE}</code> on ${branch ? `the branch <code>${esc(branch)}</code>` : 'its default branch'}, unchanged: CI-Plane hands runners only to pipelines that run exactly this file.</li>` +
      '<li>Create a personal API token on CircleCI (User Settings, Personal API Tokens) and enter it in the pool.</li>' +
      '<li>Enter the project slug (Project Settings, Overview), and for a project connected through CircleCI\'s GitHub App, the pipeline definition id (Project Settings, Pipelines).</li>' +
    '</ol></div>';
  return `<details class="ds-collapsible ds-disclosure" id="pool-workflow"${open ? ' open' : ''}><summary>${p.repo ? 'The CircleCI config' : 'Set up the CircleCI project'}${icon('chevronDown', 20, 'ds-chevron')}</summary><div class="ds-disclosure__body ds-stack">` +
    steps +
    '<figure class="ds-code"><div class="ds-code__head ds-sm">' +
      `<span class="ds-code__title">${CIRCLE_FILE}</span><span class="ds-code__actions">` +
      '<button class="ds-btn ds-btn--quiet ds-btn--icon" type="button" aria-label="Copy the CircleCI config" data-tip="Copy" data-copy="circle-config">' +
      `<span class="ds-icon-swap" data-swap="a"><span class="ds-icon-swap__a">${icon('copy', 20)}</span><span class="ds-icon-swap__b">${icon('check', 20)}</span></span></button></span></div>` +
      `<pre class="ds-code-block" id="circle-config" tabindex="0" aria-label="The CircleCI config, ${CIRCLE_FILE}"><code>${esc(d.circleciConfig)}</code></pre></figure>` +
    '</div></details>';
}

function workflowHtml(d, open) {
  if (!d.workflow) return '';
  return `<details class="ds-collapsible ds-disclosure" id="pool-workflow"${open ? ' open' : ''}><summary>The relay workflow${icon('chevronDown', 20, 'ds-chevron')}</summary><div class="ds-disclosure__body ds-stack">` +
    `<p class="ds-muted">The pool's repository needs this file as <code>${RELAY_FILE}</code> on its default branch: each of its runs starts one runner on a machine of the provider. Check adds it where the app of an account for runners may, and says whether it is there.</p>` +
    '<figure class="ds-code"><div class="ds-code__head ds-sm">' +
      `<span class="ds-code__title">${RELAY_FILE}</span><span class="ds-code__actions">` +
      '<button class="ds-btn ds-btn--quiet ds-btn--icon" type="button" aria-label="Copy the relay workflow" data-tip="Copy" data-copy="relay-workflow">' +
      `<span class="ds-icon-swap" data-swap="a"><span class="ds-icon-swap__a">${icon('copy', 20)}</span><span class="ds-icon-swap__b">${icon('check', 20)}</span></span></button></span></div>` +
      `<pre class="ds-code-block" id="relay-workflow" tabindex="0" aria-label="The relay workflow, ${RELAY_FILE}"><code>${esc(d.workflow)}</code></pre></figure>` +
    '</div></details>';
}

/** What the last check of a pool found: ready, or what is missing and the way to add the workflow. */
function checkHtml(p) {
  const c = ps.checks.get(p.id);
  if (!c) return '';
  if (!c.problems.length) {
    return alertHtml('success', 'Ready', isCircle(p)
      ? `CircleCI accepts the token for ${esc(through(p))}, and its pipelines can reach CI-Plane.`
      : isDepot(p) ? `Depot accepts the token of ${esc(through(p) || 'the organisation')}, and lets it start sandboxes and read the usage.`
      : `${esc(p.repo)} has the relay workflow, and its runs can reach CI-Plane.`);
  }
  const add = c.addUrl ? `<a class="ds-btn ds-btn--text ds-sm" href="${esc(c.addUrl)}" target="_blank" rel="noopener">Add the workflow on GitHub${icon('external', 16)}</a>` : '';
  return alertHtml('warning', `${p.name} is not ready`, c.problems.map((x) => esc(sentence(x))).join('</p><p>'),
    add + busyButton('ds-btn ds-btn--text ds-sm', 'Check again', 'Checking', 'Checked', 'data-act="pool-check"'));
}

function poolSheetHtml(p, d, workflowOpen) {
  let notes = '';
  if (!d.publicUrl && !isDepot(p)) {
    notes += alertHtml('error', 'Cloudflare tunnel not connected', 'The runs of this pool could not reach CI-Plane, so it takes no jobs until the tunnel is up.',
      `<a class="ds-btn ds-btn--text ds-sm" href="#/settings?section=cloudflare">Open the settings${icon('arrowRight', 16)}</a>`);
  }
  if (p.paused) {
    notes += alertHtml('warning', `Pauses until ${hm(p.pausedUntil)}`,
      `${esc(sentence(p.pauseReason || 'A runner did not start'))} CI-Plane tries it again by itself then; if that fails too, it pauses for ${span(p.nextPauseSec * 1000)}.`,
      busyButton('ds-btn ds-btn--text ds-sm', 'Try again now', 'Starting', 'Started', 'data-act="pool-resume"'));
  }
  if (p.budgetWaits) {
    notes += alertHtml('warning', `Waits for its usage from ${counter(p)}`, `${esc(sentence(p.budgetStop))} It takes jobs again once CI-Plane can read it.`,
      busyButton('ds-btn ds-btn--text ds-sm', 'Check', 'Checking', 'Checked', 'data-act="pool-check"'));
  } else if (p.budgetStop) {
    notes += alertHtml('warning', 'The budget of this month is used up', `${esc(sentence(p.budgetStop))} ${esc(againText(p))}`);
  }
  if (usage(p).error && !p.budgetWaits && budgetKind(p) !== 'minutes') {
    notes += alertHtml('warning', `CI-Plane cannot read ${counter(p)}'s numbers`,
      `${esc(sentence(usage(p).error))} It goes on with the last reading, from ${esc(ago(usage(p).at))}, for up to three hours.`);
  }
  const c = p.circleci || {};
  const where = isDepot(p)
    ? [['Organisation on Depot', p.depotAccount ? esc(p.depotAccount) : '<span class="ds-muted">None: connect one under Pools, Accounts for runners</span>'],
      ['Depot plan', `${esc(depotPlanName(depotPlan(p)))}${(DEPOT_PLANS[depotPlan(p)] || [])[1] ? ` <span class="ds-meta">(${num(DEPOT_PLANS[depotPlan(p)][1])} sandbox minutes a month)</span>` : ''}`]]
    : isCircle(p)
    ? [...(p.repo ? [['Repository', `<a href="https://github.com/${esc(p.repo)}" target="_blank" rel="noopener">${esc(p.repo)}${icon('external', 16)}</a>`]] : []),
      ['CircleCI project', c.project ? `<a href="${esc(circleUrl(c.project))}" target="_blank" rel="noopener">${esc(c.project)}${icon('external', 16)}</a>` : '<span class="ds-muted">None</span>'],
      ...(c.definitionId ? [['Pipeline definition', `<code>${esc(c.definitionId)}</code>`]] : []),
      ['Branch', c.branch ? `<code>${esc(c.branch)}</code>` : '<span class="ds-muted">The default branch</span>'],
      ['CircleCI plan', `${esc(planName(p.runLimitMin))} <span class="ds-meta">(jobs up to ${esc(jobLimit(p.runLimitMin || 360))})</span>`],
      ['CircleCI account', p.circleAccount
        ? `${esc(p.circleAccount)}${c.accountId ? '' : ' <span class="ds-meta">(automatic: the account that sees the organisation)</span>'}`
        : `<span class="ds-muted">${p.hasCircleToken ? 'None: the token stored for this pool' : 'None: connect one under Pools, Accounts for runners'}</span>`]]
    : [['Repository', `<a href="https://github.com/${esc(p.repo)}" target="_blank" rel="noopener">${esc(p.repo)}${icon('external', 16)}</a>`]];
  const machine = machineName(p.kind);
  const facts = [
    ['Provider', esc(kindName(p.kind))],
    ...where,
    ['Started by', esc(appText(p, d))],
    ['Tier', `${p.tier} <span class="ds-meta">(takes turns with the others of tier ${p.tier})</span>`],
    ['Use', esc(useText(p))],
    ['Runners at the same time', String(p.max)],
    [`${machine} for standard jobs`, `<code>${esc(p.standard)}</code>`],
    [`${machine} for large jobs`, p.large ? `<code>${esc(p.large)}</code>` : '<span class="ds-muted">None: large jobs never go here</span>'],
    ['Monthly budget', esc(budgetText(p))],
    ['Added', day(p.createdAt)],
  ];
  return '<div class="ds-stack">' +
    `<div class="cp-row">${poolChip(p, d)}<span class="ds-tag ds-tone-neutral">${kindName(p.kind)}</span></div>` +
    notes + `<div class="ds-stack" id="pool-check" aria-live="polite">${checkHtml(p)}</div>` +
    switchHtml({ id: 'sheet-pool-enable', attrs: `data-pool-enable="${p.id}"`, label: 'Takes jobs', checked: p.enabled, hint: 'Off: no new runners start here; running jobs finish.' }) +
    '<div class="cp-row">' +
      `<button class="ds-btn" type="button" data-act="pool-edit" aria-haspopup="dialog">${icon('pencil', 16)}Edit</button>` +
      busyButton('ds-btn', 'Check', 'Checking', 'Checked', 'data-act="pool-check"', 'shieldCheck') +
      '<button class="ds-btn ds-btn--text" type="button" data-act="pool-remove">Remove ...</button>' +
    '</div>' +
    (isCircle(p)
      ? '<p class="ds-meta">Check asks CircleCI whether the token opens the project and whether its pipelines can reach CI-Plane.</p>'
      : isDepot(p)
      ? '<p class="ds-meta">Check asks Depot whether the token may start sandboxes and read the usage.</p>'
      : '<p class="ds-meta">Check asks GitHub whether the repository has the relay workflow and whether its runs can reach CI-Plane.</p>') +
    '<h3 class="ds-card__subtitle">This month</h3>' +
    '<ul class="ds-kv-list ds-kv-list--bars">' +
      `<li><span>Runners now</span><strong>${p.active} of ${p.max}</strong><span class="ds-meter" aria-hidden="true" style="--ds-share: ${share(p.active, p.max).toFixed(3)}"></span></li>` +
      budgetLinesHtml(p) +
    '</ul>' +
    includedNoteHtml(p) +
    githubCountHtml(p) +
    `<dl class="ds-facts ds-facts--rows">${facts.map(([k, v]) => `<div><dt>${k}</dt><dd>${v}</dd></div>`).join('')}</dl>` +
    (isCircle(p) ? circleConfigHtml(p, d, workflowOpen) : isDepot(p) ? '' : workflowHtml(d, workflowOpen)) +
    '</div>';
}

const findPool = (id) => (ctx.data?.pools || []).find((p) => p.id === id);

export function openPool(id, opener) {
  const p = findPool(id);
  if (!p) {
    toast('This pool does not exist any more.', { kind: 'info' });
    return;
  }
  ps.poolId = id;
  const c = ps.checks.get(id);
  ctx.openSheet({ title: p.name, subtitle: `${kindName(p.kind)} · tier ${p.tier}`, html: poolSheetHtml(p, ctx.data, !!(c && c.problems.length)), opener });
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
  $('#sheet-subtitle').textContent = `${kindName(p.kind)} · tier ${p.tier}`;
  DS.dom.morphHtml(ctx.sheetBody, poolSheetHtml(p, ctx.data, !!$('#pool-workflow')?.open));
}

/** Asks GitHub whether a pool would work, and shows what it found in its sheet. */
async function checkPool(id, button) {
  let r;
  try {
    const ask = () => api.post(`/api/pools/${id}/check`);
    r = await (button ? M.busy(button, ask) : ask());
  } catch (error) {
    toastError(error, 'pool-check');
    return;
  }
  const problems = r.problems || [];
  ps.checks.set(id, { problems, addUrl: r.addUrl || '' });
  refreshPoolSheet();
  // Not ready: the workflow is what is missing most of the time.
  if (problems.length && $('#pool-workflow')) $('#pool-workflow').open = true;
  const p = findPool(id);
  const name = p ? p.name : 'The pool';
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

export async function setPoolEnabled(input) {
  const id = Number(input.getAttribute('data-pool-enable'));
  for (const other of $$(`[data-pool-enable="${id}"]`, document)) other.checked = input.checked;
  try {
    await api.patch(`/api/pools/${id}`, { enabled: input.checked });
  } catch (error) {
    for (const other of $$(`[data-pool-enable="${id}"]`, document)) other.checked = !input.checked;
    toastError(error, 'pool-enable');
  }
}

async function removePool(p, opener) {
  let failed = null;
  const ok = await DS.overlay.confirm({
    title: `Remove ${p.name}?`,
    text: isDepot(p)
      ? `CI-Plane stops starting runners on ${p.name} and forgets it. The organisation on Depot stays connected until you remove it under Accounts for runners.`
      : isCircle(p)
      ? `CI-Plane stops starting runners on ${p.name} and forgets it. The config stays in ${p.repo || `the CircleCI project ${through(p)}`} until you delete it there.`
      : `CI-Plane stops starting runners on ${p.name} and forgets it. The relay workflow stays in ${p.repo} until you delete it there.`,
    confirmLabel: `Remove ${p.name}`,
    destructive: true,
    opener,
    // The server says why it refuses (runners on it right now): show its words.
    onConfirm: async () => {
      try {
        await api.del(`/api/pools/${p.id}`);
      } catch (error) {
        failed = error;
      }
    },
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

/* ── Pools: the dialog to add or edit one ─────────────────────────── */

/*
 * pool: the pool being edited, or null when adding one; kind and values: what
 * the form shows; accounts: the accounts for runners. touched: the settings
 * changed while adding a pool. Only those are sent: the server fills in the
 * rest, as More settings shows them.
 */
/** What a provider calls its machines. */
const machineName = (kind) => (isCircle(kind) ? 'Resource class' : isDepot(kind) ? 'Sandbox size' : 'Machine');

const dlg = { pool: null, kind: '', values: null, accounts: [], touched: new Set(), budgetBefore: '' };
/* The repository picker of a new pool, a DS.combobox. */
let repoCombo = null;

const preset = (kind) => (ctx.data.presets || []).find((x) => x.kind === kind) || { kind, label: kindName(kind), name: '', standard: '', large: '', hint: '', docs: '' };

function valuesFrom(p) {
  const c = p.circleci || {};
  return { name: p.name, accountId: p.accountId, repo: p.repo, tier: p.tier, afterSec: p.afterSec, max: p.max, standard: p.standard, large: p.large,
    budgetKind: budgetKind(p), budgetMin: p.budgetMin, budgetUsd: p.budgetUsd, budgetCredits: p.budgetCredits || 0, enterprise: p.enterprise || '',
    project: c.project || '', definitionId: c.definitionId || '', branch: c.branch || '', runLimitMin: p.runLimitMin || 0, circleAccountId: c.accountId || 0,
    depotAccountId: (p.depot && p.depot.accountId) || 0, depotPlan: depotPlan(p) };
}

/** Whether pools of a kind can run here: CircleCI, Depot and the relay workflow are available apart. */
const kindAvailable = (kind) => (isCircle(kind) ? !!ctx.data.circleci : isDepot(kind) ? !!ctx.data.depot : !!ctx.data.available);
/** Whether a pool of any kind can run here. */
const anyAvailable = (d) => !!(d.available || d.circleci || d.depot);

/* The kinds a new pool can have, with whose minutes it uses. Pools of other kinds stay editable. */
const NEW_KINDS = [
  ['github', 'GitHub-hosted runners', 'Uses the GitHub Actions minutes of the repository\'s owner.'],
  ['circleci', 'CircleCI', 'Uses the credits of the organisation on CircleCI.'],
  ['depot', 'Depot', 'Uses the sandbox minutes of the organisation on Depot. Needs no repository.'],
];

/** The repositories a new pool can use: private ones of accounts for runners, whose apps may add files there. */
const newRepos = () => (ctx.data.repos || []).filter((r) => r.runners && r.private);
const repoKey = (r) => `${r.accountId}|${r.fullName}`;

/** The name the server gives a new pool, like GitHub (acme). */
function autoName(kind, repo) {
  const owner = ownerOf(repo && repo.fullName);
  const base = (preset(kind).name || 'Pool') + (owner ? ` (${owner})` : '');
  const taken = new Set([...(ctx.data.pools || []), ...(ctx.data.workers || [])].map((o) => o.name.toLowerCase()));
  let name = base;
  for (let i = 2; taken.has(name.toLowerCase()); i++) name = `${base} ${i}`;
  return name.slice(0, 40);
}

/** What the server gives a new pool that names only its kind and its repository. */
function defaultsFor(kind, repo) {
  const x = preset(kind);
  const circle = isCircle(kind);
  // The plan another pool of the only organisation names.
  const org = depotAccounts()[0];
  const sibling = org && (ctx.data.pools || []).find((p) => isDepot(p) && p.depot.accountId === org.id);
  return { name: '', accountId: repo ? repo.accountId : 0, repo: repo ? repo.fullName : '', tier: MAX_TIER, afterSec: 180, max: 5, standard: x.standard, large: x.large,
    // An organisation: only the minutes of its plan, never a bill nobody wanted.
    budgetKind: circle ? 'credits' : isDepot(kind) ? 'free' : repo && repo.ownerType === 'Organization' ? 'free' : 'minutes',
    budgetMin: 0, budgetUsd: 0, budgetCredits: circle ? 30000 : 0, enterprise: '', project: '', definitionId: '', branch: '', runLimitMin: 60, circleAccountId: 0,
    depotAccountId: org ? org.id : 0, depotPlan: sibling ? depotPlan(sibling) : 'developer' };
}

/** The repository the picker of a new pool names: the choice, else a name typed out in full. */
function pickedRepo() {
  if (!repoCombo) return null;
  const value = String(repoCombo.get() ?? '');
  const typed = ($('#pool-repo-find')?.value || '').trim().toLowerCase();
  const repos = newRepos();
  return repos.find((r) => repoKey(r) === value) || repos.find((r) => r.fullName.toLowerCase() === typed) || null;
}

const repoHint = (kind) => (isCircle(kind)
  ? 'CI-Plane adds its config to this repository and sets it up as a project on CircleCI.'
  : 'The runners start from this repository, and its owner pays their minutes. CI-Plane adds the relay workflow to it.');

/** Links to the pages on GitHub where the apps of the accounts for runners choose their repositories. */
const installLinks = (accounts) => accounts.map((a) => `<a href="${esc(a.installUrl)}">${esc(a.owner)}</a>`).join(' or ');
const CONNECT_LINK = '<a class="ds-link-btn" href="#/pools" data-pool-connect>connect another GitHub account</a>';

/** The dialog that adds a pool: where its runners run and their repository, or their organisation on Depot; the rest under More settings. */
function newPoolHtml() {
  const accounts = dlg.accounts;
  const tiles = '<div class="ds-radios" role="radiogroup" aria-label="Where the runners run">' +
    NEW_KINDS.map(([kind, label, text]) => {
      const off = !kindAvailable(kind);
      return `<label class="ds-radio${off ? ' ds-radio--disabled' : ''}"><input type="radio" name="pool-kind" value="${kind}"${kind === dlg.kind ? ' checked' : ''}${off ? ' disabled' : ''}>` +
        `<span class="ds-radio__icon" aria-hidden="true">${icon(kindGlyph(kind), 20)}</span>` +
        `<span><strong>${label}</strong>${off ? `<small class="ds-radio__note">${icon('alert', 16)}Not available in this mode.</small>` : `<small>${text}</small>`}</span></label>`;
    }).join('') + '</div>';
  const intro = '<p class="ds-dialog__text">A pool takes the jobs your workers have no room for. Choose where its runners run and what they start from: CI-Plane sets up the rest.</p>';
  const more = `<details class="ds-collapsible ds-disclosure" id="pool-more"><summary>More settings${icon('chevronDown', 20, 'ds-chevron')}</summary>` +
    `<div class="ds-disclosure__body ds-stack" id="pool-more-body">${settingsHtml(dlg.values, true)}</div></details>`;
  if (isDepot(dlg.kind)) return intro + tiles + depotFieldsHtml(dlg.values) + more;
  if (!accounts.length) {
    return intro + tiles + '<p class="ds-dialog__text">These runners start from a private repository of a GitHub account that you connect for runners, and CI-Plane adds what they need to that repository by itself. ' +
      'No account for runners is connected yet. Connect the account the repository should belong to: for GitHub-hosted runners, it pays the minutes.</p>';
  }
  if (!newRepos().length) {
    const one = accounts.length === 1;
    return intro + tiles + alertHtml('warning', 'No private repository yet',
      `The app${one ? '' : 's'} of ${esc(accounts.map((a) => a.owner).join(', '))} ${one ? 'sees' : 'see'} no private repository yet. ` +
      'Choose one for it on GitHub, for example a new one called ci-plane-relay, then add the pool. Or ' + CONNECT_LINK + '.',
      accounts.map((a) => `<a class="ds-btn ds-btn--text ds-sm" href="${esc(a.installUrl)}">${accounts.length > 1 ? `${esc(a.owner)}: ` : ''}Choose repositories on GitHub${icon('external', 16)}</a>`).join(''));
  }
  return intro + tiles +
    '<div class="ds-field"><label class="ds-field__label" for="pool-repo-find">Repository</label>' +
      '<div class="ds-combo" id="pool-repo-combo">' +
        '<input class="ds-input ds-combo__input" id="pool-repo-find" data-field="repo" role="combobox" aria-expanded="false" aria-controls="pool-repo-list" aria-autocomplete="list" autocomplete="off" spellcheck="false" aria-describedby="pool-repo-hint">' +
        `<button class="ds-combo__clear" type="button" aria-label="Clear the repository" hidden>${icon('close', 20)}</button>` +
        `<button class="ds-combo__toggle" type="button" tabindex="-1" aria-label="Show all repositories">${icon('chevronDown', 20)}</button>` +
        '<div class="ds-combo__popup" hidden><ul class="ds-combo__list" id="pool-repo-list" role="listbox" aria-label="Repositories"></ul>' +
        '<p class="ds-combo__status" role="status"></p></div>' +
      '</div>' +
      `<small class="ds-field__hint" id="pool-repo-hint">${esc(repoHint(dlg.kind))}</small></div>` +
    `<p class="ds-meta">Not in the list? Choose it for the app of ${installLinks(accounts)} on GitHub, or ${CONNECT_LINK}.</p>` +
    `<div class="ds-stack" id="pool-new-token">${newTokenHtml()}</div>` + more;
}

const DEPOT_TOKEN_LINK = `<a href="https://depot.dev/orgs/_/settings" target="_blank" rel="noopener">settings of the organisation on Depot${icon('external', 16)}</a>`;

/** Where the runners of a pool on Depot start: its organisation there, as a choice or by its token, and its plan. */
function depotFieldsHtml(v) {
  const list = depotAccounts();
  const token = (hint) => field('pool-depot-token', 'depotToken', 'API token of Depot', '<input class="ds-input" id="pool-depot-token" data-field="depotToken" type="password" autocomplete="new-password" spellcheck="false" placeholder="depot_org_..." aria-describedby="pool-depot-token-hint">', hint);
  const plans = Object.entries(DEPOT_PLANS).map(([plan, [label, min]]) =>
    `<option value="${plan}"${plan === v.depotPlan ? ' selected' : ''}>${label}: ${min ? `${num(min)} sandbox minutes a month` : 'minutes by contract'}</option>`).join('');
  const plan = field('pool-depot-plan', 'depotPlan', 'Depot plan', `<select class="ds-input" id="pool-depot-plan" data-field="depotPlan" aria-describedby="pool-depot-plan-hint">${plans}</select>`,
    'The sandbox minutes that come with it, counted at 2 CPUs. Depot does not tell CI-Plane which plan you have.');
  if (!list.length) {
    return token(`An API token of the organisation, from API Tokens in the ${DEPOT_TOKEN_LINK}. A token of a project does not work. CI-Plane keeps it encrypted and starts the sandboxes with it.`) + plan;
  }
  const option = (value, text) => `<option value="${value}"${String(value) === String(v.depotAccountId) ? ' selected' : ''}>${esc(text)}</option>`;
  // One that is gone stays selected, so saving does not change it unseen.
  const gone = v.depotAccountId && !list.some((a) => a.id === v.depotAccountId);
  return '<div class="ds-form-grid ds-form-grid--2">' +
      field('pool-depot-account', 'depotAccountId', 'Organisation on Depot', '<select class="ds-input" id="pool-depot-account" data-field="depotAccountId" aria-describedby="pool-depot-account-hint">' +
        (gone ? option(v.depotAccountId, 'An organisation that is no longer connected') : '') +
        list.map((a) => option(a.id, a.name || a.orgId)).join('') + '<option value="new">Another organisation ...</option></select>',
        'Its plan pays for the sandboxes.') + plan +
    '</div>' +
    `<div id="pool-depot-new" hidden>${token(`An API token of the other organisation, from API Tokens in the ${DEPOT_TOKEN_LINK}. CI-Plane keeps it encrypted, and this pool uses it.`)}</div>`;
}

/** Which CircleCI account a new pool on CircleCI uses. */
function newTokenHtml() {
  if (!isCircle(dlg.kind)) return '';
  const c = circleChoiceHtml(dlg.values.circleAccountId || 0, false);
  return c.choice + c.token;
}

const NEW_TOKEN_LINK = `<a href="https://app.circleci.com/settings/user/tokens" target="_blank" rel="noopener">new token on CircleCI${icon('external', 16)}</a>`;

/**
 * The CircleCI account of a pool: without accounts, the token of a new one;
 * else a choice, automatic first, with the token of another account behind
 * its last option. choice and token: apart, so a grid can take the choice.
 */
function circleChoiceHtml(chosen, stored) {
  const list = circleAccounts();
  if (!list.length) {
    return { choice: tokenFieldHtml(stored, stored ? circleTokenHint : 'No CircleCI account is connected yet. Create a personal API token under User Settings, Personal API Tokens: ' +
      `${NEW_TOKEN_LINK}. CI-Plane keeps it encrypted as a CircleCI account, sets up the project with it and starts the pipelines with it.`), token: '' };
  }
  const option = (value, text) => `<option value="${value}"${String(value) === String(chosen) ? ' selected' : ''}>${esc(text)}</option>`;
  const known = !chosen || list.some((a) => a.id === chosen);
  const options = option(0, 'Automatic') +
    // A choice that is gone stays selected, so saving does not change it unseen.
    (known ? '' : option(chosen, 'An account that is no longer connected')) +
    list.map((a) => option(a.id, `${a.login || `Account ${a.id}`}${(a.orgs || []).length ? ` (${a.orgs.join(', ')})` : ''}`)).join('') +
    '<option value="new">Another account ...</option>';
  return {
    choice: field('pool-circle-account', 'circleAccountId', 'CircleCI account',
      `<select class="ds-input" id="pool-circle-account" data-field="circleAccountId" aria-describedby="pool-circle-account-hint">${options}</select>`, '&nbsp;'),
    token: `<div id="pool-circle-new" hidden>${tokenFieldHtml(false, 'A personal API token of the other account, from User Settings, Personal API Tokens: ' +
      `${NEW_TOKEN_LINK}. CI-Plane keeps it as another CircleCI account, and this pool uses it.`)}</div>`,
  };
}

/** The organisation on CircleCI of the pool in the dialog, like gh/acme: of its repository, or of the project set up by hand. */
function circleOrg() {
  const project = $('#pool-project');
  if (project) return slugOrg(project.value.trim());
  const repo = dlg.pool ? ($('#pool-repo') ? (chosenRepo() || {}).fullName : dlg.values.repo) : (pickedRepo() || {}).fullName;
  return repo ? `gh/${ownerOf(repo)}` : '';
}

/** Names the account automatic resolves to for the repository chosen now, and shows the token of another account when that is chosen. */
function syncCircleAccount() {
  const select = $('#pool-circle-account');
  if (!select) return;
  const org = circleOrg();
  const who = org ? org.replace(/^(gh|github)\//i, '') : 'the owner of the repository';
  select.options[0].textContent = `Automatic (the account that sees ${who})`;
  const a = autoCircleAccount(org);
  const sees = !!(a && org && (a.orgs || []).some((o) => o.toLowerCase() === org.toLowerCase()));
  const login = a.login || `account ${a.id}`;
  $('#pool-circle-account-hint').textContent = !org
    ? `Automatic: the account that sees the organisation of the repository, else the first one, ${login}.`
    : sees ? `Automatic uses ${login}: it sees ${org}.`
      : `Automatic uses ${login}, the first account: CI-Plane knows of none that sees ${org}.`;
  $('#pool-circle-new').hidden = select.value !== 'new';
}

/** The API token of CircleCI. */
function tokenFieldHtml(stored, hint) {
  return field('pool-circle-token', 'circleToken', 'API token of CircleCI', `<input class="ds-input" id="pool-circle-token" data-field="circleToken" type="password" autocomplete="new-password" spellcheck="false" placeholder="${stored ? 'Stored; enter a new one to replace it' : 'CCIPAT_...'}" aria-describedby="pool-circle-token-hint">`, hint);
}

function field(id, key, label, control, hint = '') {
  return `<div class="ds-field"><label class="ds-field__label" for="${id}">${label}</label>${control}` +
    (hint ? `<small class="ds-field__hint" id="${id}-hint">${hint}</small>` : '') + '</div>';
}

const BUDGET_KINDS = [
  ['minutes', 'Runner minutes', 'CI-Plane counts them, and takes GitHub\'s count where it is higher.'],
  ['dollars', 'US dollars', 'What GitHub bills for the minutes of the repository, priced per machine.'],
  ['free', 'Only the included minutes', 'Stops once GitHub bills anything for the Actions minutes of the account this month.'],
  ['github', 'The budgets set on GitHub', 'Stops when a budget on GitHub that stops usage is used up. Organisations only.'],
  ['none', 'No limit', 'The pool never stops because of its usage: GitHub bills what the plan does not include.'],
];

const DEPOT_BUDGET_KINDS = [
  ['free', 'Only the included minutes', 'Stops once the sandbox minutes of the plan are used up, by Depot CI and other sandboxes of the organisation too.'],
  ['dollars', 'US dollars', 'Goes on beyond the included minutes, until this much is used at Depot\'s price. Credits you have on Depot pay for it.'],
  ['minutes', 'Runner minutes', 'CI-Plane counts the minutes of the runners it starts, whatever the plan includes.'],
  ['none', 'No limit', 'The pool never stops because of its usage: Depot bills everything beyond the plan. CI-Plane still shows the cost.'],
];

const CIRCLE_BUDGET_KINDS = [
  ['minutes', 'Runner minutes', 'CI-Plane counts the minutes of the runners it starts.'],
  ['credits', 'CircleCI credits', 'What CircleCI counts for the pipelines of the project, as it bills them.'],
  ['none', 'No limit', 'The pool never stops because of its usage: CircleCI uses up the credits, or bills them.'],
];

/** The repository the form has chosen, with its owner's type and whether a token is stored for it. */
function chosenRepo() {
  if (!dlg.pool) return pickedRepo();
  const value = $('#pool-repo')?.value || '';
  return (ctx.data.repos || []).find((r) => `${r.accountId}|${r.fullName}` === value) || null;
}

/** The budget as the form offers it: a budget of 0 minutes is no limit, which is a choice of its own. */
const budgetChoice = (v) => ((v.budgetKind || 'minutes') === 'minutes' && !v.budgetMin ? 'none' : v.budgetKind);
const pickedBudget = () => $('input[name="pool-budget-kind"]:checked')?.value || 'none';
function pickBudget(kind) { $(`input[name="pool-budget-kind"][value="${kind}"]`).checked = true; }

/** The budget's fields: for a pool of GitHub-hosted runners its kind, its amount and how CI-Plane reads GitHub's billing; on CircleCI minutes or credits; on Depot minutes, those of the plan, or dollars beyond them. */
function budgetFieldsHtml(v) {
  const kind = budgetChoice(v);
  const choice = dlg.kind === 'github' || isCircle(dlg.kind) || isDepot(dlg.kind);
  const minutesInput = `<div class="ds-input-group"><input class="ds-input" id="pool-budget" data-field="budgetMin" type="number" min="0" step="1" inputmode="numeric" value="${v.budgetMin || ''}" ${choice ? '' : ' placeholder="No limit"'} aria-describedby="pool-budget-hint"><span class="ds-input-group__suffix" aria-hidden="true">minutes</span></div>`;
  const circle = isCircle(dlg.kind);
  const depot = isDepot(dlg.kind);
  if (dlg.kind !== 'github' && !circle && !depot) {
    return field('pool-budget', 'budgetMin', 'Monthly budget (optional)', minutesInput,
      'Runner minutes per calendar month; CI-Plane counts them. Used up, the pool takes no jobs until next month.');
  }
  const kinds = circle ? CIRCLE_BUDGET_KINDS : depot ? DEPOT_BUDGET_KINDS : BUDGET_KINDS;
  const head = '<fieldset class="ds-fieldset" id="pool-budget-set"><legend class="ds-fieldset__legend">Monthly budget</legend>' +
    '<div class="ds-radios" role="radiogroup" aria-label="What limits the pool each month" id="pool-budget-kind" data-field="budgetKind" tabindex="-1">' +
    kinds.map(([k, label, hint]) => `<label class="ds-radio"><input type="radio" name="pool-budget-kind" value="${k}"${k === kind ? ' checked' : ''}>` +
      `<span><strong>${label}</strong><small>${hint}</small></span></label>`).join('') +
    '</div>' +
    // One field shows at a time; the long hint of credits needs the whole width.
    `<div class="${circle ? 'ds-stack' : 'ds-form-grid ds-form-grid--2'}">` +
      `<div class="ds-field" id="pool-budget-min-field"${kind === 'minutes' ? '' : ' hidden'}><label class="ds-field__label" for="pool-budget">Runner minutes per month</label>${minutesInput}` +
        '<small class="ds-field__hint" id="pool-budget-hint">Per calendar month (UTC).</small></div>';
  if (circle) {
    return head +
      `<div class="ds-field" id="pool-budget-credits-field"${kind === 'credits' ? '' : ' hidden'}><label class="ds-field__label" for="pool-budget-credits">CircleCI credits per month</label>` +
        `<div class="ds-input-group"><input class="ds-input" id="pool-budget-credits" data-field="budgetCredits" type="number" min="1" max="100000000" step="1" inputmode="numeric" value="${v.budgetCredits || ''}" aria-describedby="pool-budget-credits-hint"><span class="ds-input-group__suffix" aria-hidden="true">credits</span></div>` +
        '<small class="ds-field__hint" id="pool-budget-credits-hint">Per calendar month (UTC). CircleCI\'s Free plan has 30,000 credits a month; CI-Plane counts the credits CircleCI reports for this pool\'s project and stops the pool before the budget is used up. ' +
        'Other projects of the organisation use the same credits without CI-Plane seeing them.</small></div>' +
      '</div></fieldset>';
  }
  const usdField = (hint) => `<div class="ds-field" id="pool-budget-usd-field"${kind === 'dollars' ? '' : ' hidden'}><label class="ds-field__label" for="pool-budget-usd">US dollars per month</label>` +
    `<div class="ds-input-group"><span class="ds-input-group__prefix" aria-hidden="true">$</span><input class="ds-input" id="pool-budget-usd" data-field="budgetUsd" type="number" min="1" max="1000000" step="1" inputmode="numeric" value="${v.budgetUsd || ''}" aria-describedby="pool-budget-usd-hint"></div>` +
    `<small class="ds-field__hint" id="pool-budget-usd-hint">${hint}</small></div>`;
  if (depot) return `${head}${usdField('Beyond the minutes of the plan, for the whole organisation: $0.006 a minute with 2 CPUs.')}</div></fieldset>`;
  const repo = dlg.pool ? (ctx.data.repos || []).find((r) => r.accountId === v.accountId && r.fullName.toLowerCase() === (v.repo || '').toLowerCase()) : null;
  const stored = repo ? repo.hasUsageToken : false;
  return head + usdField('What GitHub bills after the included minutes.') +
    '</div>' +
    '<p class="ds-meta" id="pool-billing-org" hidden>CI-Plane reads the billing with the app of the account: on GitHub it needs the organisation permission <strong>Administration: Read-only</strong>. Apps CI-Plane creates now ask for it.</p>' +
    '<div class="ds-field" id="pool-enterprise-field" hidden><label class="ds-field__label" for="pool-enterprise">Enterprise (optional)</label>' +
      `<div class="ds-input-group"><span class="ds-input-group__prefix" aria-hidden="true">github.com/enterprises/</span><input class="ds-input" id="pool-enterprise" data-field="enterprise" autocomplete="off" spellcheck="false" maxlength="100" value="${esc(v.enterprise || '')}" aria-describedby="pool-enterprise-hint"></div>` +
      '<small class="ds-field__hint" id="pool-enterprise-hint">Only if the organisation belongs to an enterprise: the enterprise keeps the budgets then, and GitHub shows them to a person, not to the app. Empty: the budgets of the organisation itself.</small></div>' +
    '<div class="ds-field" id="pool-token-field" hidden><label class="ds-field__label" for="pool-token">Token to read the billing</label>' +
      `<input class="ds-input" id="pool-token" data-field="usageToken" type="password" autocomplete="new-password" spellcheck="false" placeholder="${stored ? 'Stored; enter a new one to replace it' : 'github_pat_...'}" aria-describedby="pool-token-hint">` +
      '<small class="ds-field__hint" id="pool-token-hint"><span id="pool-token-hint-user">GitHub lets no app read the billing of a personal account. Create a fine-grained token of the account with the account permission ' +
      `<strong>Plan: Read-only</strong> and nothing else: <a href="https://github.com/settings/personal-access-tokens/new" target="_blank" rel="noopener">new token on GitHub${icon('external', 16)}</a>. ` +
      'CI-Plane keeps it encrypted. With a budget of minutes it is optional, and shows GitHub\'s numbers.</span>' +
      '<span id="pool-token-hint-enterprise" hidden>A classic token of an owner or billing manager of the enterprise, with the scope <strong>manage_billing:enterprise</strong> and nothing else: ' +
      `<a href="https://github.com/settings/tokens/new?scopes=manage_billing:enterprise&amp;description=CI-Plane%20budgets" target="_blank" rel="noopener">new token on GitHub${icon('external', 16)}</a>. ` +
      'If the organisation asks for single sign-on, authorise the token for it. CI-Plane keeps it encrypted and only reads the budgets with it.</span></small></div>' +
    '</fieldset>';
}

/** Shows the fields that belong to the chosen budget and to the owner of the chosen repository. */
function syncBudgetFields() {
  if (!$('#pool-budget-set')) return;
  const kind = pickedBudget();
  if (isCircle(dlg.kind)) {
    $('#pool-budget-min-field').hidden = kind !== 'minutes';
    $('#pool-budget-credits-field').hidden = kind !== 'credits';
    return;
  }
  if (isDepot(dlg.kind)) {
    // The Business plan has minutes and prices CI-Plane does not know.
    const byContract = $('#pool-depot-plan')?.value === 'business';
    const known = (k) => k === 'minutes' || k === 'none';
    for (const radio of $$('input[name="pool-budget-kind"]')) radio.disabled = byContract && !known(radio.value);
    // Back on another plan, the budget chosen before returns.
    if (byContract && !known(kind)) {
      dlg.budgetBefore = kind;
      pickBudget('minutes');
    } else if (!byContract && dlg.budgetBefore) {
      pickBudget(dlg.budgetBefore);
      dlg.budgetBefore = '';
    }
    const now = pickedBudget();
    $('#pool-budget-min-field').hidden = now !== 'minutes';
    $('#pool-budget-usd-field').hidden = now !== 'dollars';
    return;
  }
  const repo = chosenRepo();
  const user = repo && repo.ownerType === 'User';
  const org = repo && repo.ownerType === 'Organization';
  // The budgets of an enterprise are read with a token of a person, like the billing of a personal account.
  const enterprise = !!(org && kind === 'github' && $('#pool-enterprise').value.trim());
  $('#pool-budget-min-field').hidden = kind !== 'minutes';
  $('#pool-budget-usd-field').hidden = kind !== 'dollars';
  $('#pool-billing-org').hidden = !(org && kind !== 'minutes' && kind !== 'none');
  $('#pool-enterprise-field').hidden = !(org && kind === 'github');
  $('#pool-token-field').hidden = !(user || enterprise);
  $('#pool-token-hint-user').hidden = enterprise;
  $('#pool-token-hint-enterprise').hidden = !enterprise;
  $('#pool-token').placeholder = repo && repo.hasUsageToken ? 'Stored; enter a new one to replace it' : enterprise ? 'ghp_...' : 'github_pat_...';
  const follow = $('input[name="pool-budget-kind"][value="github"]');
  follow.disabled = !!user;
  if (user && follow.checked) {
    $('input[name="pool-budget-kind"][value="dollars"]').checked = true;
    syncBudgetFields();
  }
}

/** The repository of a pool being edited, as a select: one choice for the repository and the app that writes to it. */
function repoSelectHtml(v, runnersOnly) {
  const d = ctx.data;
  const key = (accountId, repo) => `${accountId}|${repo}`;
  const chosen = v.repo ? key(v.accountId || 0, v.repo) : '';
  const usable = (d.repos || []).filter((r) => r.private && (r.runners || !runnersOnly));
  const groups = new Map();
  for (const r of usable) {
    const label = r.runners ? `${r.owner}: account for runners` : `${r.owner}: repository integration`;
    if (!groups.has(label)) groups.set(label, []);
    groups.get(label).push(r);
  }
  const option = (value, text) => `<option value="${esc(value)}"${value === chosen ? ' selected' : ''}>${esc(text)}</option>`;
  let options = `<option value=""${chosen ? '' : ' selected'}>Choose a repository</option>`;
  if (chosen && !usable.some((r) => key(r.accountId, r.fullName) === chosen)) options += option(chosen, v.repo);
  for (const [label, list] of groups) {
    options += `<optgroup label="${esc(label)}">${list.map((r) => option(key(r.accountId, r.fullName), r.fullName)).join('')}</optgroup>`;
  }
  const runnerRepos = usable.some((r) => r.runners);
  const hint = runnersOnly
    ? 'A private repository of an account for runners. CI-Plane keeps its config there, set up as a project on CircleCI.'
    : (runnerRepos
      ? 'A private repository of an account for runners; its owner pays the minutes. Its runs show the names of your runners, so never a public one.'
      : 'Connect the GitHub account whose minutes the pool should use under Pools, Accounts for runners, and choose a private repository for its app, for example ci-plane-relay.') +
      (dlg.kind === 'blacksmith' ? ' Blacksmith needs a repository of an organisation.' : '');
  return field('pool-repo', 'repo', 'Repository', `<select class="ds-input" id="pool-repo" data-field="repo" aria-describedby="pool-repo-hint">${options}</select>`, esc(hint));
}

/** Shows the token of another organisation on Depot when that is chosen. */
function syncDepotAccount() {
  if ($('#pool-depot-account')) $('#pool-depot-new').hidden = $('#pool-depot-account').value !== 'new';
}

/** Where the runners of a pool being edited start: its repository, its CircleCI project, or its organisation on Depot. */
function whereHtml(v) {
  if (isDepot(dlg.kind)) return depotFieldsHtml(v);
  if (!isCircle(dlg.kind)) return repoSelectHtml(v, false);
  if (!v.repo) return circleFieldsHtml(v);
  // Chosen by its repository: CI-Plane set the project up with the token of a CircleCI account, connected under Accounts for runners.
  const c = circleChoiceHtml(v.circleAccountId || 0, !!(dlg.pool && dlg.pool.hasCircleToken));
  return repoSelectHtml(v, true) +
    `<div class="ds-form-grid ds-form-grid--2">${planFieldHtml(v)}${c.choice}</div>${c.token}`;
}

/**
 * The settings of a pool. simple: those of a new pool under More settings, which
 * show what the server would choose; an empty name takes the automatic one.
 */
function settingsHtml(v, simple) {
  const x = preset(dlg.kind);
  const d = ctx.data;
  const counts = (n) => {
    const w = (d.workers || []).filter((o) => o.tier === n).length;
    const p = (d.pools || []).filter((o) => o.tier === n && (!dlg.pool || o.id !== dlg.pool.id)).length;
    const parts = [w ? plural(w, 'worker') : '', p ? plural(p, 'pool') : ''].filter(Boolean).join(', ');
    return `Tier ${n}${n === 1 ? ', used first' : ''}${parts ? ` (${parts})` : ''}`;
  };
  const tiers = Array.from({ length: MAX_TIER }, (_, i) => i + 1)
    .map((n) => `<option value="${n}"${n === Number(v.tier) ? ' selected' : ''}>${counts(n)}</option>`).join('');
  const wait = Number(v.afterSec) > 0;
  const circle = isCircle(dlg.kind);
  const depot = isDepot(dlg.kind);
  const docs = docsLink(x);
  const machine = machineName(dlg.kind);
  // A budget with a choice of kinds gets a fieldset of its own, below the grid.
  const ownBudget = dlg.kind === 'github' || circle || depot;
  const name = simple
    ? field('pool-name', 'name', 'Name (optional)', `<input class="ds-input" id="pool-name" data-field="name" autocomplete="off" maxlength="40" value="" placeholder="${esc(autoName(dlg.kind, pickedRepo()))}" aria-describedby="pool-name-hint">`,
      'Shown in CI-Plane, on jobs that ran here. Empty: the name shown in the field.')
    : field('pool-name', 'name', 'Name', `<input class="ds-input" id="pool-name" data-field="name" autocomplete="off" maxlength="40" value="${esc(v.name)}" aria-describedby="pool-name-hint">`,
      'Shown in CI-Plane, on jobs that ran here.');
  return name + (simple ? '' : whereHtml(v)) +
    field('pool-tier', 'tier', 'Tier', `<select class="ds-input" id="pool-tier" data-field="tier" aria-describedby="pool-tier-hint">${tiers}</select>`,
      '1 is used first; the workers and pools of a tier take turns.') +
    '<fieldset class="ds-fieldset"><legend class="ds-fieldset__legend">Use</legend>' +
      '<div class="ds-radios" role="radiogroup" aria-label="Use">' +
        `<label class="ds-radio"><input type="radio" name="pool-use" value="now"${wait ? '' : ' checked'}><span><strong>As soon as no worker or pool of a lower tier has room</strong>` +
          '<small>With a low tier, this pool is used first: for example to use up free minutes.</small></span></label>' +
        `<label class="ds-radio"><input type="radio" name="pool-use" value="wait"${wait ? ' checked' : ''}><span><strong>Only for jobs that have waited a while</strong>` +
          '<small>For the hours when your workers are full: a job waits for them this long first.</small></span></label>' +
      '</div>' +
      `<div class="ds-field" id="pool-wait-field"${wait ? '' : ' hidden'}><label class="ds-field__label" for="pool-after">Waited at least</label>` +
        `<div class="ds-input-group"><input class="ds-input" id="pool-after" data-field="afterSec" type="number" min="0.5" max="1440" step="any" inputmode="decimal" value="${wait ? Math.round((v.afterSec / 60) * 10) / 10 : 3}">` +
        '<span class="ds-input-group__suffix" aria-hidden="true">minutes</span></div></div>' +
    '</fieldset>' +
    '<div class="ds-form-grid ds-form-grid--2">' +
      field('pool-max', 'max', 'Runners at the same time', `<input class="ds-input" id="pool-max" data-field="max" type="number" min="1" max="100" step="1" inputmode="numeric" value="${esc(v.max)}" aria-describedby="pool-max-hint">`,
        'Your plan with the provider may have a lower limit.') +
      (ownBudget ? '' : budgetFieldsHtml(v)) +
      field('pool-standard', 'standard', `${machine} for standard jobs`, `<input class="ds-input" id="pool-standard" data-field="standard" autocomplete="off" spellcheck="false" value="${esc(v.standard)}" aria-describedby="pool-standard-hint">`,
        (circle ? 'A resource class of CircleCI\'s machine executor, like large (4 vCPU, 15 GB).' : depot ? 'CPUs x GB of memory, like <code>2x8</code> or <code>4x16</code>.' : 'The runs-on label of the machine, like ubuntu-latest.') + (simple ? docs : '')) +
      field('pool-large', 'large', `${machine} for large jobs (optional)`, `<input class="ds-input" id="pool-large" data-field="large" autocomplete="off" spellcheck="false" value="${esc(v.large)}" aria-describedby="pool-large-hint">`,
        circle ? 'Like xlarge (8 vCPU, 32 GB). Leave it empty, and jobs with the label large never go to this pool.' : 'Leave it empty, and jobs with the label large never go to this pool.') +
      (simple && circle ? planFieldHtml(v) : '') +
    '</div>' +
    (ownBudget ? budgetFieldsHtml(v) : '');
}

/** The provider's list of its machines. */
const docsLink = (x) => (x.docs ? ` <a href="${esc(x.docs)}" target="_blank" rel="noopener">${isCircle(x.kind) ? 'Resource classes' : isDepot(x.kind) ? 'Sandbox sizes' : 'Machines'} of ${esc(x.label)}${icon('external', 16)}</a>` : '');

/** The form of a pool being edited: all its settings, for every kind of pool. */
function editHtml() {
  const x = preset(dlg.kind);
  return (x.hint ? alertHtml('', x.label, esc(x.hint) + docsLink(x)) : '') + settingsHtml(dlg.values, false);
}

/** The plan of CircleCI, which decides how long a job may run there. */
function planFieldHtml(v) {
  const limits = ctx.data.circleciRunLimits || [60, 180, 300];
  const current = Number(v.runLimitMin) || limits[0];
  // A limit no plan has any more stays selectable, so saving does not change it unseen.
  const options = (limits.includes(current) ? limits : [...limits, current])
    .map((m) => `<option value="${m}"${m === current ? ' selected' : ''}>${esc(planName(m))}: jobs up to ${esc(jobLimit(m))}</option>`).join('');
  return field('pool-plan', 'runLimitMin', 'CircleCI plan', `<select class="ds-input" id="pool-plan" data-field="runLimitMin" aria-describedby="pool-plan-hint">${options}</select>`,
    'The plan of your CircleCI organisation decides how long a job may run there: CI-Plane sends longer jobs elsewhere.');
}

const circleTokenHint = 'A personal API token from User Settings, Personal API Tokens: ' +
  `<a href="https://app.circleci.com/settings/user/tokens" target="_blank" rel="noopener">new token on CircleCI${icon('external', 16)}</a>. CI-Plane keeps it encrypted and starts the pipelines with it.`;

/** The fields of a pool on CircleCI set up by hand: its project, its pipeline, the plan and its CircleCI account. */
function circleFieldsHtml(v) {
  const c = circleChoiceHtml(v.circleAccountId || 0, !!(dlg.pool && dlg.pool.hasCircleToken));
  return field('pool-project', 'project', 'CircleCI project', `<input class="ds-input" id="pool-project" data-field="project" autocomplete="off" spellcheck="false" maxlength="250" value="${esc(v.project || '')}" placeholder="gh/acme/ci-plane-relay" aria-describedby="pool-project-hint">`,
      'The project\'s slug from Project Settings, Overview on CircleCI, like gh/acme/ci-plane-relay or circleci/… for a project connected through CircleCI\'s GitHub App. Use a private repository: its pipelines show the names of your runners.') +
    '<div class="ds-form-grid ds-form-grid--2">' +
      field('pool-definition', 'definitionId', 'Pipeline definition id (optional)', `<input class="ds-input" id="pool-definition" data-field="definitionId" autocomplete="off" spellcheck="false" maxlength="36" value="${esc(v.definitionId || '')}" aria-describedby="pool-definition-hint">`,
        'From Project Settings, Pipelines. Needed for a project whose slug starts with circleci/.') +
      field('pool-branch', 'branch', 'Branch (optional)', `<input class="ds-input" id="pool-branch" data-field="branch" autocomplete="off" spellcheck="false" maxlength="200" value="${esc(v.branch || '')}" placeholder="Default branch" aria-describedby="pool-branch-hint">`,
        `The branch with ${CIRCLE_FILE}. Empty: the default branch.`) +
      planFieldHtml(v) +
      c.choice +
    '</div>' + c.token;
}

function dialogActionsHtml() {
  const cancel = '<button class="ds-btn ds-btn--text" type="button" data-ds-close>Cancel</button>';
  const needsRepo = !dlg.pool && !isDepot(dlg.kind);
  if (needsRepo && !dlg.accounts.length) return cancel + `<a class="ds-btn ds-btn--filled" href="#/pools" data-pool-connect>${icon('plus', 16)}Connect a GitHub account</a>`;
  if (needsRepo && !newRepos().length) return cancel;
  return cancel + (dlg.pool
    ? busyButton('ds-btn ds-btn--filled', 'Save', 'Saving', 'Saved', 'type="submit"')
    : busyButton('ds-btn ds-btn--filled', 'Add pool', 'Setting up', 'Added', 'type="submit"'));
}

function renderDialog() {
  if (repoCombo) {
    repoCombo.destroy();
    repoCombo = null;
  }
  const body = $('#pool-dialog-body');
  $('#pool-dialog-title').textContent = dlg.pool ? `Edit ${dlg.pool.name}` : 'Add a pool';
  // Built afresh: a morph would keep what was typed before, a token too.
  body.replaceChildren();
  DS.dom.morphHtml(body, dlg.pool ? editHtml() : newPoolHtml());
  DS.dom.morphHtml($('#pool-dialog-actions'), dialogActionsHtml());
  if (!dlg.pool && $('#pool-repo-combo')) {
    const repos = newRepos();
    const used = (r) => (ctx.data.pools || []).filter((p) => p.repo.toLowerCase() === r.fullName.toLowerCase()).map((p) => p.name);
    repoCombo = DS.combobox.create($('#pool-repo-combo'), {
      items: repos.map((r) => ({ value: repoKey(r), label: r.fullName, meta: used(r).length ? `Used by ${used(r).join(', ')}` : r.ownerType === 'Organization' ? 'Organisation' : 'Personal account' })),
      // One repository to choose from: chosen already.
      value: repos.length === 1 ? repoKey(repos[0]) : null,
    });
    repoCombo.on('change', repoChanged);
    $('#pool-repo-find').addEventListener('input', repoChanged);
    repoChanged();
  }
  syncBudgetFields();
  syncCircleAccount();
  syncDepotAccount();
}

/** The repository of a new pool changed: its automatic name and, unless chosen, its budget follow. */
function repoChanged() {
  const r = pickedRepo();
  if ($('#pool-repo-find').getAttribute('aria-invalid') && r) setError($('#pool-repo-find'), '');
  $('#pool-name').placeholder = autoName(dlg.kind, r);
  syncCircleAccount();
  if (!dlg.touched.has('budget') && !isCircle(dlg.kind)) {
    const radio = $(`input[name="pool-budget-kind"][value="${budgetChoice(defaultsFor(dlg.kind, r))}"]`);
    if (radio) radio.checked = true;
  }
  syncBudgetFields();
}

/** Another kind for a new pool: its defaults, keeping the settings changed that every kind has. */
function changeKind(kind) {
  const before = $('#pool-more-body') ? readPoolForm() : null;
  const keep = ['tier', 'afterSec', 'max'].filter((k) => before && dlg.touched.has(k));
  // A pool on Depot has no repository: the dialog asks other things then.
  const other = !before || isDepot(kind) !== isDepot(dlg.kind);
  dlg.kind = kind;
  dlg.values = defaultsFor(kind, pickedRepo());
  for (const k of keep) dlg.values[k] = before[k];
  dlg.touched = new Set(keep);
  if (other) {
    const open = !!$('#pool-more')?.open;
    renderDialog();
    if ($('#pool-more')) $('#pool-more').open = open;
    $(`input[name="pool-kind"][value="${kind}"]`).focus();
  } else {
    const more = $('#pool-more-body');
    more.replaceChildren();
    DS.dom.morphHtml(more, settingsHtml(dlg.values, true));
    const token = $('#pool-new-token');
    token.replaceChildren();
    DS.dom.morphHtml(token, newTokenHtml());
    $('#pool-repo-hint').textContent = repoHint(kind);
    syncBudgetFields();
    syncCircleAccount();
  }
  if (before && $('#pool-name')) $('#pool-name').value = before.name;
}

/* The settings of More settings by the fields that change them; the budget's are sent together. */
const BUDGET_FIELDS = ['budgetKind', 'budgetMin', 'budgetUsd', 'budgetCredits', 'enterprise', 'usageToken'];
function touch(target) {
  if (dlg.pool || !target.closest('#pool-more')) return;
  const f = target.name === 'pool-use' ? 'afterSec' : target.name === 'pool-budget-kind' ? 'budgetKind' : target.getAttribute('data-field');
  if (f) dlg.touched.add(BUDGET_FIELDS.includes(f) ? 'budget' : f);
}

/** What the form shows now, as the API takes it. */
function readPoolForm() {
  const num = (id) => Number($(id).value || 0);
  const wait = $('input[name="pool-use"]:checked')?.value === 'wait';
  const repo = $('#pool-repo');
  const circle = isCircle(dlg.kind);
  const project = $('#pool-project');
  const token = $('#pool-circle-token');
  const choice = $('#pool-circle-account');
  // A pool on CircleCI set up by hand names its project; one chosen by its repository, the repository.
  // The token of another account replaces the choice of one: the pool uses the account it adds.
  const depotToken = $('#pool-depot-token');
  const depotChoice = $('#pool-depot-account');
  const extra = isDepot(dlg.kind) ? {
    depotPlan: $('#pool-depot-plan').value,
    ...(depotToken && !depotToken.closest('[hidden]') ? { depotToken: depotToken.value.trim() } : {}),
    ...(depotChoice && depotChoice.value !== 'new' ? { depotAccountId: Number(depotChoice.value) || 0 } : {}),
  } : circle ? {
    ...(project ? { project: project.value.trim(), definitionId: $('#pool-definition').value.trim(), branch: $('#pool-branch').value.trim() } : {}),
    runLimitMin: $('#pool-plan') ? num('#pool-plan') : 0,
    ...(token && !token.closest('[hidden]') ? { circleToken: token.value.trim() } : {}),
    ...(choice && choice.value !== 'new' ? { circleAccountId: Number(choice.value) || 0 } : {}),
  } : {};
  // Only the amount of the chosen budget is sent: the others stay as they
  // are, so that going back to one finds its amount again.
  const budget = $('#pool-budget-set') ? pickedBudget() : 'minutes';
  return {
    name: $('#pool-name').value.trim(),
    kind: dlg.kind,
    accountId: repo ? Number(repo.value.split('|')[0]) || 0 : dlg.values?.accountId || 0,
    repo: repo ? repo.value.split('|').slice(1).join('|') : dlg.values?.repo || '',
    ...extra,
    tier: num('#pool-tier'),
    afterSec: wait ? Math.round(num('#pool-after') * 60) : 0,
    max: num('#pool-max'),
    standard: $('#pool-standard').value.trim(),
    large: $('#pool-large').value.trim(),
    budgetKind: budget === 'none' ? 'minutes' : budget,
    ...(budget === 'none' ? { budgetMin: 0 } : budget === 'minutes' ? { budgetMin: num('#pool-budget') } : {}),
    ...(budget === 'credits' ? { budgetCredits: num('#pool-budget-credits') } : {}),
    ...(budget === 'dollars' ? { budgetUsd: num('#pool-budget-usd') } : {}),
    enterprise: $('#pool-enterprise') && !$('#pool-enterprise-field').hidden ? $('#pool-enterprise').value.trim() : '',
    usageToken: $('#pool-token') && !$('#pool-token-field').hidden ? $('#pool-token').value.trim() : '',
  };
}

/** A new pool as the API takes it: its kind and repository, or its organisation on Depot, and only the settings the person changed. */
function readNewPool(repo) {
  const all = readPoolForm();
  const body = repo ? { kind: dlg.kind, accountId: repo.accountId, repo: repo.fullName } : { kind: dlg.kind };
  for (const key of ['depotPlan', 'depotToken', 'depotAccountId']) if (all[key]) body[key] = all[key];
  if (all.circleToken) body.circleToken = all.circleToken;
  // Automatic is what the server does anyway.
  if (all.circleAccountId) body.circleAccountId = all.circleAccountId;
  if (all.name) body.name = all.name;
  for (const key of ['tier', 'afterSec', 'max', 'standard', 'large', 'runLimitMin']) {
    if (dlg.touched.has(key)) body[key] = all[key];
  }
  if (dlg.touched.has('budget')) for (const key of BUDGET_FIELDS) if (key in all) body[key] = all[key];
  return body;
}

export async function openPoolDialog(pool, opener) {
  let accounts = ctx.data.runnerAccounts;
  // The Workers page does not load the accounts for runners.
  if (!pool && !accounts) {
    try {
      accounts = (await api.get('/api/runner-accounts')).accounts;
    } catch (error) {
      toastError(error, 'pool');
      return;
    }
  }
  if (pool) {
    Object.assign(dlg, { pool, kind: pool.kind, values: valuesFrom(pool), accounts: accounts || [], touched: new Set(), budgetBefore: '' });
  } else {
    const kind = (NEW_KINDS.find(([k]) => kindAvailable(k)) || NEW_KINDS[0])[0];
    Object.assign(dlg, { pool: null, kind, values: defaultsFor(kind, null), accounts: accounts || [], touched: new Set(), budgetBefore: '' });
  }
  renderDialog();
  DS.overlay.open($('#pool-dialog'), { opener });
}

async function submitPool(event) {
  event.preventDefault();
  const form = $('#pool-form');
  clearErrors(form);
  const token = $('#pool-circle-token');
  if ($('#pool-circle-account')?.value === 'new' && !token.value.trim()) {
    setError(token, 'Enter the API token of the other CircleCI account, or choose one of the accounts.');
    token.focus();
    return;
  }
  const depotToken = $('#pool-depot-token');
  if (depotToken && !depotToken.closest('[hidden]') && !depotToken.value.trim()) {
    setError(depotToken, $('#pool-depot-account') ? 'Enter the API token of the other organisation, or choose one that is connected.' : 'Enter an API token of your organisation on Depot.');
    depotToken.focus();
    return;
  }
  if ($('#pool-budget-set') && pickedBudget() === 'minutes' && !(Number($('#pool-budget').value) > 0)) {
    if ($('#pool-more')) $('#pool-more').open = true;
    setError($('#pool-budget'), 'Enter the minutes per month, or choose No limit.');
    $('#pool-budget').focus();
    return;
  }
  let body;
  if (dlg.pool) {
    body = readPoolForm();
    // Sent only when changed: a pool keeps the account it has.
    if (body.circleAccountId === dlg.values.circleAccountId) delete body.circleAccountId;
  } else if (isDepot(dlg.kind)) {
    body = readNewPool(null);
  } else {
    const repo = pickedRepo();
    const input = $('#pool-repo-find');
    if (!repo) {
      setError(input, input.value.trim()
        ? 'No private repository of an account for runners has this name. Choose one from the list.'
        : 'Choose the repository the runners start from.');
      input.focus();
      return;
    }
    body = readNewPool(repo);
  }
  let r;
  try {
    r = await M.busy(event.submitter || $('[type="submit"]', form), () => (dlg.pool ? api.patch(`/api/pools/${dlg.pool.id}`, body) : api.post('/api/pools', body)));
  } catch (error) {
    // A field under More settings shows its error once the section is open.
    // The token of the account in use was refused: the field to enter another one.
    const choice = $('#pool-circle-account');
    if (error.fields && error.fields.circleToken && choice && choice.value !== 'new') {
      choice.value = 'new';
      syncCircleAccount();
    }
    const more = $('#pool-more');
    if (more && error.fields && $$('[data-field]', more).some((el) => error.fields[el.getAttribute('data-field')])) more.open = true;
    if (!showFieldErrors(form, error.fields)) toastError(error, 'pool');
    DS.overlay.announce(error.message, { assertive: true });
    return;
  }
  const saved = r.pool;
  DS.overlay.close($('#pool-dialog'));
  toast(dlg.pool ? `${saved.name} saved.` : `${saved.name} was added. Checking whether it is ready ...`);
  // The list and the sheet show it at once; the check says whether its repository is ready.
  const d = ctx.data;
  const i = d.pools.findIndex((p) => p.id === saved.id);
  const shown = { active: 0, usedMin: 0, ownMin: 0, spentUsd: 0, credits: 0, limitMin: 0, includedUsedMin: 0, budgetStop: '', budgetWaits: false, nextPauseSec: 60, ...(i >= 0 ? d.pools[i] : {}), ...saved, paused: false };
  if (isCircle(saved) && body.circleToken) shown.hasCircleToken = true;
  if (isDepot(saved)) shown.depotAccount = (depotAccounts().find((a) => a.id === saved.depot.accountId) || {}).name || shown.depotAccount || '';
  if (i >= 0) d.pools[i] = shown;
  else d.pools.push(shown);
  ps.checks.delete(saved.id);
  relist();
  openPool(saved.id, null);
  await checkPool(saved.id, $('#sheet-body [data-act="pool-check"]'));
  ctx.refresh(new Set(['state']));
}

/** Opens the form that connects a GitHub account for runners, on the Pools page. */
async function connectFromDialog(event) {
  ra.connecting = true;
  const here = ctx.view === view;
  // Elsewhere the link opens the Pools page, which shows the form.
  if (here) event.preventDefault();
  await DS.overlay.close($('#pool-dialog'));
  if (here) {
    rerenderAccounts();
    focusConnect();
  }
}

const poolForm = $('#pool-form');
poolForm.addEventListener('submit', submitPool);
poolForm.addEventListener('change', (event) => {
  const t = event.target;
  touch(t);
  if (t.name === 'pool-kind') changeKind(t.value);
  if (t.name === 'pool-use') $('#pool-wait-field').hidden = t.value !== 'wait';
  if (t.name === 'pool-budget-kind' || t.id === 'pool-repo') syncBudgetFields();
  if (t.id === 'pool-repo') syncCircleAccount();
  if (t.id === 'pool-depot-plan') syncBudgetFields();
  if (t.id === 'pool-depot-account') {
    syncDepotAccount();
    if (t.value === 'new') $('#pool-depot-token').focus();
  }
  if (t.id === 'pool-circle-account') {
    syncCircleAccount();
    if (t.value === 'new') $('#pool-circle-token').focus();
  }
});
poolForm.addEventListener('input', (event) => {
  touch(event.target);
  if (event.target.id === 'pool-enterprise') syncBudgetFields();
  if (event.target.id === 'pool-project') syncCircleAccount();
});
poolForm.addEventListener('click', (event) => {
  if (event.target.closest('[data-pool-connect]')) connectFromDialog(event);
});

export function poolSheetAction(t) {
  const button = t.closest('[data-act]');
  const p = findPool(ps.poolId);
  if (!button || !p) return;
  switch (button.getAttribute('data-act')) {
    case 'pool-edit': openPoolDialog(p, button); break;
    case 'pool-check': checkPool(p.id, button); break;
    case 'pool-resume': resumePool(p.id, button); break;
    case 'pool-remove': removePool(p, button); break;
    default:
  }
}

/* ── Accounts for runners ─────────────────────────────────────────── */

/* connecting: the form to connect an account is open; kind and org: what it shows. */
const ra = { connecting: false, kind: 'user', org: '' };

function connectFormHtml() {
  const org = ra.kind === 'org';
  return '<form class="ds-form" id="ra-form" novalidate>' +
    '<div class="ds-radios ds-radios--tiles" role="radiogroup" aria-label="Whose minutes">' +
      `<label class="ds-radio"><input type="radio" name="ra-kind" value="user"${org ? '' : ' checked'}><span class="ds-radio__icon" aria-hidden="true">${icon('user', 20)}</span>` +
        `<span><strong>My personal account</strong><small>The minutes of the account you are signed in with on GitHub.</small></span><span class="ds-radio__mark" aria-hidden="true">${icon('check', 14)}</span></label>` +
      `<label class="ds-radio"><input type="radio" name="ra-kind" value="org"${org ? ' checked' : ''}><span class="ds-radio__icon" aria-hidden="true">${icon('building', 20)}</span>` +
        `<span><strong>An organisation</strong><small>You need to be an owner of it. Blacksmith needs one.</small></span><span class="ds-radio__mark" aria-hidden="true">${icon('check', 14)}</span></label>` +
    '</div>' +
    (org ? '<div class="ds-field"><label class="ds-field__label" for="ra-org">Name of the organisation</label><div class="ds-input-group">' +
      `<span class="ds-input-group__prefix" aria-hidden="true">github.com/</span><input class="ds-input" id="ra-org" autocomplete="off" spellcheck="false" data-field="org" value="${esc(ra.org)}" aria-describedby="ra-org-hint"></div>` +
      '<small class="ds-field__hint" id="ra-org-hint">As in its address on GitHub, for example acme-labs.</small></div>' : '') +
    '<h3 class="ds-card__subtitle">What happens on GitHub</h3>' +
    '<div class="ds-prose ds-prose--dense"><ol>' +
      `<li>GitHub shows the app CI-Plane prepared for ${org ? 'the organisation' : 'your account'}. Choose <strong>Create GitHub App</strong>.</li>` +
      '<li>GitHub asks where to install it. Choose only the private repository for the relay workflow, for example ci-plane-relay, then <strong>Install</strong>.</li>' +
      '<li>GitHub sends you back here. Add a pool with that repository.</li></ol></div>' +
    `<p class="ds-meta">The app may start and read workflows (Actions: read and write)${org ? ', and read the organisation\'s billing for the budgets of pools (Administration: read-only)' : ''}, nothing else. It has no webhook and no access to runners, so CI-Plane runs no jobs of this account through it.</p>` +
    '<div class="ds-form-actions"><button class="ds-btn ds-btn--text" type="button" data-act="ra-cancel">Cancel</button>' +
      `${busyButton('ds-btn ds-btn--filled', 'Continue on GitHub', 'Preparing', 'Opening', 'type="submit"')}</div>` +
    '</form>';
}

function accountChip(a) {
  if (!a.installationId) return chip('warning', 'Not installed', 'alert');
  if (a.health.lastError) return chip('error', 'Problem', 'alertCircle');
  if (!a.repos.length) return chip('warning', 'No repository', 'alert');
  return chip('ok', 'Ready', 'check');
}

function accountRowHtml(a) {
  const org = a.ownerType === 'Organization';
  const repos = a.repos.map((r) => r.fullName + (r.private ? '' : ' (public)')).join(', ');
  const meta = [`App ${a.slug}`, repos || 'no repository yet', a.pools.length ? `used by ${a.pools.join(', ')}` : 'no pool yet'].join(' · ');
  const install = a.installationId ? 'Choose repositories on GitHub' : 'Install on GitHub';
  return `<li class="ds-list__item" data-ds-key="ra${a.id}">` +
    `<span class="ds-list__media" aria-hidden="true">${icon(org ? 'building' : 'user', 20)}</span>` +
    `<span class="ds-list__text"><span class="ds-list__title">${esc(a.owner)} <span class="ds-tag ds-tone-neutral">${org ? 'Organisation' : 'Personal account'}</span></span>` +
    `<span class="ds-list__meta">${esc(meta)}</span></span>` +
    `<span class="cp-col-status">${accountChip(a)}</span>` +
    '<span class="ds-list__actions">' +
      `<a class="ds-btn ds-btn--quiet ds-btn--icon" href="${esc(a.installUrl)}" aria-label="${esc(install)}: ${esc(a.owner)}" data-tip="${esc(install)}">${icon('external', 18)}</a>` +
      `<button class="ds-btn ds-btn--quiet ds-btn--icon" type="button" data-ra-sync="${a.id}" aria-label="Read the repositories of ${esc(a.owner)} again" data-tip="Read again from GitHub">${icon('refresh', 18)}</button>` +
      `<button class="ds-btn ds-btn--quiet ds-btn--icon" type="button" data-ra-remove="${a.id}" aria-label="Remove ${esc(a.owner)}" data-tip="Remove">${icon('trash', 18)}</button>` +
    '</span></li>';
}

function accountNotes(accounts) {
  let html = '';
  for (const a of accounts) {
    if (!a.installationId) {
      html += alertHtml('warning', `The app of ${esc(a.owner)} is not installed yet`, 'Install it on the private repository that runs the relay workflow; until then its pools start no runners.',
        `<a class="ds-btn ds-btn--text ds-sm" href="${esc(a.installUrl)}">Install on GitHub${icon('external', 16)}</a>`);
    } else if (a.health.lastError) {
      html += alertHtml('warning', `GitHub reports a problem with the app of ${esc(a.owner)}`, esc(sentence(a.health.lastError)));
    }
  }
  return html;
}

/*
 * The accounts of other providers, each an API token: people on CircleCI (cc)
 * and organisations on Depot (dp). connecting: the form for a token is open.
 */
const TOKEN_ACCOUNTS = {
  cc: {
    connecting: false, path: 'circleci-accounts', list: 'circleciAccounts', available: 'circleci', glyph: 'circleDot', provider: 'CircleCI',
    title: 'CircleCI accounts', button: 'Connect a CircleCI account', placeholder: 'CCIPAT_...',
    name: (a) => a.login || `Account ${a.id}`,
    about: orgsText,
    ok: (a) => (a.orgs || []).length > 0,
    uses: (p, a) => isCircle(p) && !!a.login && (p.circleAccount || '').toLowerCase() === a.login.toLowerCase(),
    intro: 'Personal API tokens of people on CircleCI. Pools on CircleCI set up their projects and start their pipelines with them: each uses the account that sees the organisation of its repository, unless you choose one in the pool. ' +
      'Connect one account for each person whose organisations run pools.',
    none: 'No CircleCI account yet. You can also enter a token when you add the first pool on CircleCI.',
    hint: `A personal API token from User Settings, Personal API Tokens: ${NEW_TOKEN_LINK}. ` +
      'CI-Plane keeps it encrypted and reads which organisations it sees. A token of a person connected already replaces theirs.',
  },
  dp: {
    connecting: false, path: 'depot-accounts', list: 'depotAccounts', available: 'depot', glyph: 'box', provider: 'Depot',
    title: 'Organisations on Depot', button: 'Connect an organisation on Depot', placeholder: 'depot_org_...',
    name: (a) => a.name || a.orgId,
    about: (a) => (a.name ? a.orgId : ''),
    ok: () => true,
    uses: (p, a) => isDepot(p) && p.depot.accountId === a.id,
    intro: 'API tokens of organisations on Depot. Pools on Depot start a sandbox for each runner with them, and read how many sandbox minutes are used.',
    none: 'No organisation on Depot yet. You can also enter its token when you add the first pool on Depot.',
    hint: `An API token of the organisation, from API Tokens in the ${DEPOT_TOKEN_LINK}. A token of a project does not work. ` +
      'CI-Plane keeps it encrypted. A token of an organisation connected already replaces the old one.',
  },
};
const tokenFormOpen = () => Object.values(TOKEN_ACCOUNTS).some((x) => x.connecting);

function tokenRowHtml(key, a, d) {
  const x = TOKEN_ACCOUNTS[key];
  const pools = (d.pools || []).filter((p) => x.uses(p, a)).map((p) => p.name);
  const name = x.name(a);
  const meta = [x.about(a), pools.length ? `used by ${pools.join(', ')}` : 'no pool yet'].filter(Boolean).join(' · ');
  return `<li class="ds-list__item" data-ds-key="${key}${a.id}">` +
    `<span class="ds-list__media" aria-hidden="true">${icon(x.glyph, 20)}</span>` +
    `<span class="ds-list__text"><span class="ds-list__title">${esc(name)}</span><span class="ds-list__meta">${esc(meta)}</span></span>` +
    `<span class="cp-col-status">${x.ok(a) ? chip('ok', 'Connected', 'check') : chip('warning', 'Enter the token again', 'alert')}</span>` +
    '<span class="ds-list__actions">' +
      `<button class="ds-btn ds-btn--quiet ds-btn--icon" type="button" data-token-connect="${key}" aria-label="Enter the API token of ${esc(name)} again" data-tip="Enter the token again">${icon('key', 18)}</button>` +
      `<button class="ds-btn ds-btn--quiet ds-btn--icon" type="button" data-token-remove="${key}" data-id="${a.id}" aria-label="Remove ${esc(name)}" data-tip="Remove">${icon('trash', 18)}</button>` +
    '</span></li>';
}

/** The accounts of a provider whose tokens its pools use, and the way to connect another. */
function tokenAccountsHtml(key, d) {
  const x = TOKEN_ACCOUNTS[key];
  if (!d[x.available]) return '';
  const list = d[x.list] || [];
  const rows = list.length
    ? `<ul class="ds-list" aria-labelledby="${key}-title">${list.map((a) => tokenRowHtml(key, a, d)).join('')}</ul>`
    : (x.connecting ? '' : `<p class="ds-muted">${x.none}</p>`);
  const connect = x.connecting
    ? `<form class="ds-form" id="${key}-form" data-token-form="${key}" novalidate>` +
      field(`${key}-token`, 'token', `API token of ${x.provider}`, `<input class="ds-input" id="${key}-token" data-field="token" type="password" autocomplete="new-password" spellcheck="false" placeholder="${x.placeholder}" aria-describedby="${key}-token-hint">`, x.hint) +
      `<div class="ds-form-actions"><button class="ds-btn ds-btn--text" type="button" data-token-cancel="${key}">Cancel</button>` +
        `${busyButton('ds-btn ds-btn--filled', 'Connect', 'Checking', 'Connected', 'type="submit"')}</div>` +
      '</form>'
    : `<div class="cp-row"><button class="ds-btn" type="button" data-token-connect="${key}" id="${key}-connect">${icon('plus', 16)}${x.button}</button></div>`;
  return `<h3 class="ds-card__subtitle" id="${key}-title">${x.title}</h3><p class="ds-muted">${x.intro}</p>` + rows + connect;
}

async function connectToken(key, form, button) {
  const x = TOKEN_ACCOUNTS[key];
  clearErrors(form);
  const input = $(`#${key}-token`);
  const token = input.value.trim();
  if (!token) {
    setError(input, `Enter the API token of ${x.provider}.`);
    input.focus();
    return;
  }
  let a;
  try {
    a = (await M.busy(button, () => api.post(`/api/${x.path}`, { token }))).account;
  } catch (error) {
    if (!showFieldErrors(form, error.fields)) toastError(error, key);
    return;
  }
  x.connecting = false;
  const list = ctx.data[x.list] || [];
  const known = list.some((o) => o.id === a.id);
  ctx.data[x.list] = known ? list.map((o) => (o.id === a.id ? a : o)) : [...list, a];
  rerenderAccounts();
  toast(known ? `The token of ${x.name(a)} was replaced.` : `${x.name(a)} is connected.`);
  ctx.refresh(new Set(['state']));
}

async function removeToken(key, id, opener) {
  const x = TOKEN_ACCOUNTS[key];
  const a = (ctx.data[x.list] || []).find((o) => o.id === id);
  if (!a) return;
  const name = x.name(a);
  let failed = null;
  const ok = await DS.overlay.confirm({
    title: `Remove ${name}?`,
    text: `CI-Plane forgets the API token of ${name}. The token stays valid on ${x.provider} until you delete it there.`,
    confirmLabel: `Remove ${name}`,
    destructive: true,
    opener,
    // The server says why it refuses (pools that use it): show its words.
    onConfirm: async () => {
      try {
        await api.del(`/api/${x.path}/${id}`);
      } catch (error) {
        failed = error;
      }
    },
  });
  if (!ok) return;
  if (failed && failed.status !== 404) {
    toastError(failed, `${key}-remove`);
    return;
  }
  ctx.data[x.list] = ctx.data[x.list].filter((o) => o.id !== id);
  rerenderAccounts();
  toast(`${name} was removed.`);
  ctx.refresh(new Set(['state']));
}

function accountsHtml(d) {
  const accounts = d.runnerAccounts || [];
  const intro = '<p class="ds-muted">GitHub accounts whose private repositories the pools start their runners from, and whose Actions minutes GitHub-hosted runners use. They are kept apart from the repositories: their app may only start the relay workflow, ' +
    'CI-Plane runs no jobs of theirs and registers no runners there. Connect as many as you like, also accounts whose repositories never use CI-Plane.</p>';
  const connect = ra.connecting ? `<div id="ra-connect">${connectFormHtml()}</div>`
    : `<div class="cp-row"><button class="ds-btn" type="button" data-act="ra-connect">${icon('plus', 16)}Connect a GitHub account</button></div>`;
  const list = accounts.length
    ? `<ul class="ds-list" id="ra-list" aria-label="Accounts for runners">${accounts.map(accountRowHtml).join('')}</ul>`
    : (ra.connecting ? '' : `<p class="ds-muted">No account for runners yet.</p>`);
  return '<div class="ds-card__row"><h2 class="ds-card__title" id="ra-title">Accounts for runners</h2></div>' +
    intro + accountNotes(accounts) + list + connect + tokenAccountsHtml('cc', d) + tokenAccountsHtml('dp', d);
}

/** Shows the open form to connect an account for runners and puts the focus in it. */
function focusConnect() {
  const form = $('#ra-connect');
  if (!form) return;
  form.scrollIntoView({ block: 'center' });
  $('input[name="ra-kind"]:checked', form)?.focus({ preventScroll: true });
}

function rerenderAccounts() {
  const card = $('#ra-card');
  if (card && ctx.data) DS.dom.morphHtml(card, accountsHtml(ctx.data));
}

async function startConnect(button) {
  const form = $('#ra-form');
  clearErrors(form);
  const org = ra.kind === 'org' ? ($('#ra-org').value || '').trim() : '';
  if (ra.kind === 'org' && !org) {
    setError($('#ra-org'), 'Enter the name of the organisation.');
    $('#ra-org').focus();
    return;
  }
  let manifest;
  try {
    manifest = await M.busy(button, () => api.post('/api/runner-accounts/manifest', { org }), { done: false });
  } catch (error) {
    if (!showFieldErrors(form, error.fields)) toastError(error, 'ra');
    return;
  }
  try {
    sessionStorage.setItem('cp-github-from', 'pools');
  } catch (error) {
    // Without storage the return lands on Repositories.
  }
  // GitHub's manifest flow: a form posted to github.com with the manifest as one field.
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

async function syncAccount(id, button) {
  const a = (ctx.data.runnerAccounts || []).find((x) => x.id === id);
  try {
    await M.busy(button, () => api.post(`/api/runner-accounts/${id}/sync`));
    toast(`The repositories of ${a ? a.owner : 'the account'} were read again.`);
  } catch (error) {
    toastError(error, 'ra-sync');
  }
  ctx.refresh(new Set(['state']));
}

async function removeAccount(id, opener) {
  const a = (ctx.data.runnerAccounts || []).find((x) => x.id === id);
  if (!a) return;
  let failed = null;
  let settingsUrl = '';
  const ok = await DS.overlay.confirm({
    title: `Remove ${a.owner}?`,
    text: `CI-Plane forgets the app ${a.slug} and its key. GitHub has no way to delete an app from outside, so CI-Plane then links to its settings, where you delete it.`,
    confirmLabel: `Remove ${a.owner}`,
    destructive: true,
    opener,
    // The server says why it refuses (pools that use the account): show its words.
    onConfirm: async () => {
      try {
        settingsUrl = (await api.del(`/api/runner-accounts/${id}`)).settingsUrl || '';
      } catch (error) {
        failed = error;
      }
    },
  });
  if (!ok) return;
  if (failed) {
    toastError(failed, 'ra-remove');
    return;
  }
  ctx.data.runnerAccounts = ctx.data.runnerAccounts.filter((x) => x.id !== id);
  rerenderAccounts();
  toast(`${a.owner} was removed. Delete its GitHub App on GitHub too.`,
    settingsUrl ? { action: { label: 'Open on GitHub', onClick: () => window.open(settingsUrl, '_blank', 'noopener') } } : {});
  ctx.refresh(new Set(['state']));
}

/* ── The view ─────────────────────────────────────────────────────── */

const byOrder = (x, y) => x.tier - y.tier || x.position - y.position || x.id - y.id;

function poolsListHtml(d) {
  return [...d.pools].sort(byOrder).map((p) => poolRowHtml(p, d, true)).join('');
}

function poolsCardHtml(d) {
  if (!d.pools.length) {
    return empty({ glyph: 'cloud', title: 'No pool yet',
      text: 'A pool runs jobs on machines of another provider, like GitHub-hosted runners, CircleCI or Depot: to take the overflow when your workers are full, or to use up free minutes first.' +
        ((d.runnerAccounts || []).length || !d.available ? '' : ' For a pool on GitHub, connect the GitHub account whose minutes it should use first, below.'),
      action: anyAvailable(d) ? '<button class="ds-btn ds-btn--tonal" type="button" data-act="add-pool" aria-haspopup="dialog">Add the first pool</button>' : '' });
  }
  return '<div class="ds-card__row"><h2 class="ds-card__title" id="pools-title">Pools</h2></div>' +
    '<p class="ds-muted">Each pool is used in its tier, where workers and pools take turns; the Workers page shows the whole order.</p>' +
    `<ul class="ds-list ds-list--interactive" id="pools-list" aria-labelledby="pools-title">${poolsListHtml(d)}</ul>`;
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
    const action = anyAvailable(d) ? `<button class="ds-btn ds-btn--filled" type="button" data-act="add-pool" aria-haspopup="dialog">${icon('plus', 16)}Add pool</button>` : '';
    const lead = 'Runners on machines of GitHub, CircleCI or Depot, for the jobs your workers have no room for. CI-Plane sets up what they start from: a private repository of an account for runners, or sandboxes on Depot.';
    return head('Pools', lead, action) +
      `<section class="ds-card" id="pools-card" aria-label="Pools">${poolsCardHtml(d)}</section>` +
      `<section class="ds-card" id="ra-card" aria-labelledby="ra-title">${accountsHtml(d)}</section>`;
  },

  mount() {
    if (ps.poolId) openPool(ps.poolId, null);
    // Come from the dialog that adds a pool, to connect an account.
    else if (ra.connecting) focusConnect();
  },

  update(d) {
    DS.dom.morphHtml($('#pools-card'), poolsCardHtml(d));
    // The connect form keeps what was typed and the focus.
    if (!ra.connecting && !tokenFormOpen()) rerenderAccounts();
    if (ps.poolId) refreshPoolSheet();
  },

  relist() {
    if (ctx.data) DS.dom.morphHtml($('#pools-card'), poolsCardHtml(ctx.data));
  },

  leave() {
    ra.connecting = false;
    for (const x of Object.values(TOKEN_ACCOUNTS)) x.connecting = false;
    applied = null;
  },

  sheetClosed() {
    const pool = ps.poolId;
    ps.poolId = 0;
    if (pool) this.relist();
  },

  on(type, event) {
    const t = event.target;
    if (type === 'submit' && t.id === 'ra-form') {
      event.preventDefault();
      startConnect(event.submitter || $('[type="submit"]', t));
      return;
    }
    if (type === 'submit' && t.hasAttribute('data-token-form')) {
      event.preventDefault();
      connectToken(t.getAttribute('data-token-form'), t, event.submitter || $('[type="submit"]', t));
      return;
    }
    if (type === 'change' && t.name === 'ra-kind') {
      ra.kind = t.value;
      DS.dom.morphHtml($('#ra-connect'), connectFormHtml());
      if (ra.kind === 'org') $('#ra-org').focus();
      return;
    }
    if (type === 'input' && t.id === 'ra-org') {
      ra.org = t.value;
      return;
    }
    if (type === 'change' && t.hasAttribute('data-pool-enable')) {
      setPoolEnabled(t);
      return;
    }
    if (type !== 'click') return;
    let el;
    if ((el = t.closest('[data-open-pool]'))) openPool(Number(el.getAttribute('data-open-pool')), el);
    else if ((el = t.closest('[data-act="add-pool"]'))) openPoolDialog(null, el);
    else if ((el = t.closest('[data-ra-sync]'))) syncAccount(Number(el.getAttribute('data-ra-sync')), el);
    else if ((el = t.closest('[data-ra-remove]'))) removeAccount(Number(el.getAttribute('data-ra-remove')), el);
    else if ((el = t.closest('[data-act="ra-connect"]'))) {
      ra.connecting = true;
      rerenderAccounts();
      $('input[name="ra-kind"]:checked')?.focus();
    } else if ((el = t.closest('[data-act="ra-cancel"]'))) {
      ra.connecting = false;
      rerenderAccounts();
      $('[data-act="ra-connect"]')?.focus();
    } else if ((el = t.closest('[data-token-connect]'))) {
      const key = el.getAttribute('data-token-connect');
      TOKEN_ACCOUNTS[key].connecting = true;
      rerenderAccounts();
      $(`#${key}-token`)?.focus();
    } else if ((el = t.closest('[data-token-cancel]'))) {
      const key = el.getAttribute('data-token-cancel');
      TOKEN_ACCOUNTS[key].connecting = false;
      rerenderAccounts();
      $(`#${key}-connect`)?.focus();
    } else if ((el = t.closest('[data-token-remove]'))) removeToken(el.getAttribute('data-token-remove'), Number(el.getAttribute('data-id')), el);
  },

  sheet(type, event) {
    const t = event.target;
    if (type === 'change' && t.hasAttribute('data-pool-enable')) {
      setPoolEnabled(t);
      return;
    }
    if (type === 'click') poolSheetAction(t);
  },
};

export default view;
