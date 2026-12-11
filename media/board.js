// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

'use strict';

const vscode = acquireVsCodeApi();
const root = document.getElementById('board');
const drawer = document.getElementById('drawer');
const notice = document.getElementById('notice');
const columns = [['todo', 'TODO'], ['in_progress', 'In Progress'], ['review', 'Review'], ['done', 'Done']];
const projectId = document.body.dataset.projectId;
const saved = vscode.getState() || {};
const collapsed = new Set(saved.collapsed || []);
const laneHeights = new Map(Object.entries(saved.laneHeights || {}));
const laneScroll = new Map();
const runsByTask = new Map();
let laneDrag;
let state = null;
let overlay = '';
let previewDrawer;
let detailKey;
let detailDrawerId;
let detailReply;
let lastDetails;

const send = (type, data = {}) => vscode.postMessage({ type, ...data });
const saveBoardState = () => vscode.setState({ projectId, collapsed: [...collapsed], laneHeights: Object.fromEntries(laneHeights) });

function node(tag, className, value) {
  const result = document.createElement(tag);
  if (className) result.className = className;
  if (value !== undefined && value !== null) result.textContent = value;
  return result;
}

function button(value, action, className = '') {
  const result = node('button', className, value);
  result.type = 'button';
  result.addEventListener('click', action);
  return result;
}

function agentName(value) { return value === 'claude' ? 'Claude Code' : 'Codex'; }

function statusName(value) { return columns.find(([id]) => id === value)?.[1] || value; }

const usageNumberFormat = new Intl.NumberFormat(undefined, { notation: 'compact', maximumFractionDigits: 2 });

function formatUsageAmount(amount) {
  if (amount > 0 && amount < 0.01) return `<${usageNumberFormat.format(0.01)}`;
  return usageNumberFormat.format(amount);
}

function recordedTokens(run) {
  if (!run.imported && (run.tokensUsed > 0 || run.usage?.reported)) return run.tokensUsed ?? 0;
}

function usageSummary(tasks) {
  let tokens;
  let missingTokens = false;
  let missingCosts = false;
  const costs = new Map();
  const seen = new Set();
  for (const task of tasks) {
    const attempts = runsByTask.get(task.key) || [];
    if (!attempts.length && task.status === 'done') {
      missingTokens = missingCosts = true;
    }
    for (const run of attempts) {
      const id = run.imported && run.sessionId ? `imported:${run.agent}:${run.sessionId}` : run.id;
      if (seen.has(id)) continue;
      seen.add(id);
      const count = recordedTokens(run);
      if (count === undefined) missingTokens = true;
      else tokens = (tokens ?? 0) + count;

      const units = new Map();
      for (const cost of run.imported ? [] : run.usage?.costs || []) {
        // When both are available, a reported amount supersedes its estimate for this run.
        if (!units.has(cost.unit) || !cost.estimated) units.set(cost.unit, cost);
      }
      if (!units.size) missingCosts = true;
      for (const cost of units.values()) {
        const key = JSON.stringify([run.agent, cost.unit, !!cost.estimated]);
        const total = costs.get(key) || { ...cost, agent: run.agent, amountMicros: 0 };
        total.amountMicros += cost.amountMicros;
        costs.set(key, total);
      }
    }
  }
  return { tokens, missingTokens, missingCosts, costs: [...costs.values()] };
}

function costAmount(cost) {
  const amount = cost.amountMicros / 1_000_000;
  const formatted = cost.unit === 'credits' ? formatUsageAmount(amount) : amount.toLocaleString(undefined, { maximumFractionDigits: 6 });
  return `${formatted} ${cost.unit}`;
}

const activeTimeRoles = [['worker', 'Worker'], ['repair', 'Repair'], ['reviewer', 'Reviewer']];

function activeDuration(intervals) {
  let total = 0;
  let end = 0;
  for (const interval of intervals.sort((a, b) => a.start - b.start)) {
    total += Math.max(0, interval.end - Math.max(end, interval.start));
    end = Math.max(end, interval.end);
  }
  return total;
}

function formatActiveTime(milliseconds) {
  if (milliseconds === undefined) return 'Unavailable';
  if (milliseconds > 0 && milliseconds < 1000) return '<1s';
  const seconds = Math.floor(milliseconds / 1000);
  const hours = Math.floor(seconds / 3600);
  const minutes = Math.floor(seconds / 60) % 60;
  return [hours && `${hours}h`, minutes && `${minutes}m`, `${seconds % 60}s`].filter(Boolean).join(' ');
}

function attemptActiveTime(task, run, previous, history) {
  const since = history ? 0 : run.workTimeSince || 0;
  const roles = activeTimeRoles.flatMap(([key, label]) => {
    const log = (history || run.activeTime)?.[key];
    const historyMissing = !history && (run.activeTimeMissing?.[key] ||
      (key === 'worker' && run.sessionId && !['setup', 'preparing', 'starting'].includes(run.phase)) ||
      (key === 'repair' && run.approvalRepairs?.some(repair => repair.nativeTurn && (repair.reviewUpdated || 0) >= since)) ||
      (key === 'reviewer' && run.projectReviews?.some(review => review.nativeTurn && (review.runUpdated || 0) >= since)));
    if (!log && !historyMissing) return [];
    const intervals = [...(log?.intervals || []), ...(log?.open ? [log.open] : [])]
      .filter(interval => interval.end >= since)
      .map(interval => ({ start: Math.max(interval.start, since), end: interval.end }));
    const unverifiedHistory = (previous || task.status === 'done') && log && (log.hookStops?.length || (history && !log.session && intervals.length > 0) ||
      Object.values(log.native || {}).some(bounds => bounds.startInterval || bounds.endInterval));
    return [{ label, intervals, incomplete: !log || !!(log.incomplete || log.awaitingHook || unverifiedHistory) }];
  });
  const intervals = roles.flatMap(role => role.intervals);
  const incomplete = roles.some(role => role.incomplete);
  return { agent: run.agent, roles, intervals, total: intervals.length || !incomplete ? activeDuration(intervals) : undefined, incomplete, previous };
}

function taskActiveTime(task, attempts, includeHistory = false) {
  const intervals = [];
  const breakdown = [];
  let incomplete = task.status === 'done' && (!task.runId || attempts.length === 0);
  for (const run of attempts) {
    const current = task.status !== 'todo' && run.workTimeSince === task.workTimeSince;
    if (includeHistory) {
      for (const history of run.activeTimeHistory || []) breakdown.push(attemptActiveTime(task, run, true, history));
    } else if (!current) continue;
    const attempt = attemptActiveTime(task, run, !current);
    if (current) {
      intervals.push(...attempt.intervals);
      incomplete ||= attempt.incomplete;
    }
    if (includeHistory && attempt.roles.length) breakdown.push(attempt);
  }
  return { total: intervals.length || !incomplete ? activeDuration(intervals) : undefined, incomplete, breakdown };
}

function activeTimeLabel(time) {
  return `${formatActiveTime(time.total)}${time.total !== undefined && time.incomplete ? ' recorded' : ''}`;
}

function activeTimeDetails(task, attempts) {
  const time = taskActiveTime(task, attempts, true);
  const section = node('section', 'criteria');
  section.append(node('h3', '', 'Work time'), node('p', '', `Total · ${activeTimeLabel(time)}`));
  if (time.incomplete || time.breakdown.some(attempt => attempt.incomplete)) {
    section.append(node('p', 'subtle', 'Some historical activity could not be measured.'));
  }
  if (time.breakdown.reduce((total, attempt) => total + (attempt.previous ? 0 : attempt.total ?? 0), 0) > time.total ||
      time.breakdown.some(attempt => attempt.roles.reduce((total, role) => total + activeDuration(role.intervals), 0) > attempt.total)) {
    section.append(node('p', 'subtle', 'Time worked in parallel counts once toward the total.'));
  }
  for (const [index, attempt] of time.breakdown.entries()) {
    const item = node('article', 'activity');
    item.append(node('strong', '', `Attempt ${index + 1} · ${agentName(attempt.agent)} · ${activeTimeLabel(attempt)}${attempt.previous ? ' · Previous cycle' : ''}`));
    for (const role of attempt.roles) {
      const total = role.intervals.length || !role.incomplete ? activeDuration(role.intervals) : undefined;
      item.append(node('div', 'subtle', `${role.label} · ${activeTimeLabel({ total, incomplete: role.incomplete })}`));
    }
    section.append(item);
  }
  return section;
}

function stat(name, value, appearance) {
  const item = node('div', `stat ${appearance}`);
  item.append(node('span', 'stat-value', value), node('span', 'stat-label', name));
  return item;
}

function renderOffline() {
  state = null;
  const header = node('header', 'top');
  header.append(node('h1', '', projectId ? 'Project Board' : 'Global Board'));
  const empty = node('section', 'empty');
  empty.append(node('h2', '', 'The local runner is stopped'), node('p', '', 'Start the runner to view projects, plans, and active sessions.'),
    button('Start Runner', () => send('start'), 'primary'));
  root.replaceChildren(header, empty);
}

function renderBoard() {
  if (!state) return;
  const focused = state.projects[projectId];
  const projects = Object.values(state.projects).sort((a, b) => a.name.localeCompare(b.name));
  const tasks = Object.values(state.tasks);
  const header = node('header', 'top');
  const heading = node('div', 'heading');
  if (focused) heading.append(node('span', 'eyebrow', 'Project Board'));
  heading.append(node('h1', '', focused?.name || 'Global Board'));
  heading.append(node('p', 'subtle', focused ? focused.path : `${projects.length} ${projects.length === 1 ? 'project' : 'projects'} · ${tasks.length} ${tasks.length === 1 ? 'task' : 'tasks'}`));
  const actions = node('div', 'actions');
  actions.append(focused ? button('View All Projects', () => send('global')) : button('New Project Plan', () => send('newProject'), 'primary'));
  if (!focused) actions.append(button('Adopt Existing Project', () => send('adoptProject')),
    button('Global Plan', () => send('globalPlan')));
  actions.append(button('Settings', renderSettings));
  header.append(heading, actions);

  const capacity = node('section', 'capacity');
  capacity.setAttribute('aria-label', focused ? 'Agent activity for this project' : 'Agent activity across projects');
  capacity.append(stat('Agents active', state.running, 'active'), stat('Waiting for input', state.waiting, 'waiting'),
    stat(focused ? 'Shared slots available' : 'Slots available', `${state.available} / ${state.settings.maxConcurrent}`, 'available'));
  if (Number.isInteger(state.ready)) capacity.append(stat('Ready to start', state.ready, ''));
  const limit = state.settings.tokenLimit;
  const used = state.budgetTokensUsed;
  const reached = limit > 0 && used >= limit;
  if (limit > 0) capacity.append(stat(focused ? 'Shared budget tokens used' : 'Budget tokens used',
    `${formatUsageAmount(used)} / ${formatUsageAmount(limit)}`, reached ? 'waiting' : ''));
  if (reached) capacity.append(node('p', 'budget-hold', focused ? 'Shared token limit reached.' : 'Token limit reached.'));
  const usage = drawer.querySelector('#recorded-budget-tokens');
  if (usage && used !== undefined) usage.textContent = `${formatUsageAmount(used)} tokens used since the last reset.`;

  const pageScroll = document.scrollingElement.scrollTop;
  const focusedHandle = document.activeElement?.dataset.laneResize;
  const focusedRunControl = document.activeElement?.dataset?.projectRun;
  const focusedPlanReview = document.activeElement?.dataset?.planReview;
  const focusedGear = document.activeElement?.dataset?.projectSettings;
  for (const grid of root.querySelectorAll('.columns')) {
    laneScroll.set(grid.dataset.lane, {
      left: grid.scrollLeft,
      columns: Array.from(grid.querySelectorAll('.card-list'), list => list.scrollTop)
    });
  }
  root.replaceChildren(header, capacity);
  const providerProblems = Object.entries(state.providers || {}).filter(([, result]) => !result.ready && result.reason);
  if (providerProblems.length) {
    const provider = node('section', 'providers');
    provider.setAttribute('aria-label', 'Agent status');
    for (const [agent, result] of providerProblems) {
      const row = node('p');
      row.append(node('strong', '', `${agentName(agent)} · `), document.createTextNode(result.reason));
      provider.append(row);
    }
    root.append(provider);
  }
  const lanes = node('section', 'lanes');
  if (focused) lanes.append(lane(focused, tasks.filter(task => task.projectId === focused.id), false));
  else {
    for (const project of projects) lanes.append(lane(project, tasks.filter(task => task.projectId === project.id), true));
    const external = tasks.filter(task => !task.projectId);
    if (external.length) lanes.append(lane({ id: '', name: 'Unassigned' }, external, true));
    if (projects.length === 0 && external.length === 0) {
      const empty = node('section', 'empty');
      empty.append(node('h2', '', 'No projects yet'),
        node('p', '', 'Start a new plan or adopt an existing project and its planning chat.'));
      lanes.append(empty);
    }
  }
  root.append(lanes);
  fitLanes();
  for (const grid of root.querySelectorAll('.columns')) {
    const scroll = laneScroll.get(grid.dataset.lane);
    if (!scroll) continue;
    grid.scrollLeft = scroll.left;
    grid.querySelectorAll('.card-list').forEach((list, index) => { list.scrollTop = scroll.columns[index]; });
  }
  document.scrollingElement.scrollTop = pageScroll;
  if (focusedHandle !== undefined) findResizeHandle(focusedHandle)?.focus({ preventScroll: true });
  else if (focusedRunControl) root.querySelector(`[data-project-run="${focusedRunControl}"]`)?.focus({ preventScroll: true });
  else if (focusedPlanReview) root.querySelector(`[data-plan-review="${focusedPlanReview}"]`)?.focus({ preventScroll: true });
  else if (focusedGear) root.querySelector(`[data-project-settings="${focusedGear}"]`)?.focus({ preventScroll: true });
}

function lane(project, tasks, collapsible) {
  const element = node('section', 'lane');
  const heading = node('header', 'lane-header');
  const label = node('div', 'lane-label');
  const closed = collapsible && collapsed.has(project.id);
  const plan = state.plans?.[project.id];
  const hasPlanReview = plan?.needsReview === true;
  if (collapsible) {
    const toggle = button(closed ? '›' : '⌄', () => {
      if (closed) collapsed.delete(project.id); else collapsed.add(project.id);
      saveBoardState();
      renderBoard();
      root.querySelector(`[data-lane-toggle="${project.id}"]`)?.focus();
    }, 'disclosure');
    toggle.dataset.laneToggle = project.id;
    toggle.setAttribute('aria-expanded', String(!closed));
    toggle.setAttribute('aria-label', `${closed ? 'Expand' : 'Collapse'} ${project.name}`);
    label.append(toggle);
  }
  const opensProjectBoard = project.id && !projectId;
  const name = node('h2', '', opensProjectBoard ? undefined : project.name);
  if (opensProjectBoard) name.append(button(project.name, () => send('projectBoard', { projectId: project.id }), 'project-name'));
  label.append(name);
  const hasRunState = Object.hasOwn(project, 'paused');
  if (hasRunState) {
    const pausing = state.projectPausing?.[project.id];
    label.append(node('span', `project-run-state ${project.paused ? 'held' : ''}`,
      project.completed ? 'Completed' : pausing ? `Pausing · ${pausing}` : project.paused ? 'Paused' : 'Running'));
  }
  const planningSession = project.planningSession && state.sessions[`${project.planningAgent}:${project.planningSession}`];
  if (planningSession?.status === 'active' || planningSession?.status === 'waiting') {
    label.append(node('span', 'planning-activity', planningSession.status === 'active' ? 'Planning active' : 'Planning needs input'));
  }
  heading.append(label);
  if (closed) {
    const counts = node('div', 'collapsed-counts');
    for (const [id, title] of columns) {
      const count = tasks.filter(task => task.status === id).length + Number(id === 'review' && hasPlanReview);
      counts.append(node('span', `count ${id}`, `${title} ${count}`));
    }
    heading.append(counts);
  }
  if (project.id) {
    const actions = node('div', 'actions lane-actions');
    if (hasRunState && !project.completed) {
      const action = button(project.paused ? 'Run' : 'Pause', () => send('projectRunState', { projectId: project.id, paused: !project.paused }),
        project.paused ? 'project-run-control held' : 'project-run-control');
      action.title = project.paused ? 'Start running the plan for this project' : 'Pause this project';
      action.dataset.projectRun = project.id;
      actions.append(action);
    }
    const gear = button('⚙︎', () => renderProjectSettings(project), 'project-settings-control');
    gear.setAttribute('aria-label', 'Project Settings');
    gear.setAttribute('aria-haspopup', 'dialog');
    gear.title = 'Project Settings';
    gear.dataset.projectSettings = project.id;
    actions.append(gear, button('Planning Chat', () => send('planning', { projectId: project.id }), plan?.empty ? 'primary' : ''));
    const more = node('details', 'more');
    more.append(node('summary', '', 'More'));
    const options = node('div', 'more-options');
    options.append(button('Open Plan', () => { more.removeAttribute('open'); send('plan', { projectId: project.id }); }),
      button('Edit Plan', () => { more.removeAttribute('open'); send('editPlan', { projectId: project.id }); }),
      button('Planning Instructions', () => { more.removeAttribute('open'); send('planningInstructions', { projectId: project.id }); }));
    if (!projectId) {
      more.dataset.projectMore = project.id;
      const complete = button('Mark Project Complete', () => {
        more.removeAttribute('open');
        renderProjectCompletion(project);
      });
      complete.setAttribute('aria-haspopup', 'dialog');
      options.append(complete);
    }
    more.append(options);
    actions.append(more);
    heading.append(actions);
    const usage = usageSummary(tasks);
    const amounts = [];
    if (usage.tokens !== undefined) amounts.push(`${formatUsageAmount(usage.tokens)} recorded tokens`);
    for (const cost of usage.costs) {
      amounts.push(`${agentName(cost.agent)} ${cost.estimated ? 'estimated ' : ''}${costAmount(cost)}`);
    }
    if (usage.missingTokens) amounts.push(usage.tokens === undefined ? 'Token usage unavailable' : 'Some token usage unavailable');
    if (usage.missingCosts) amounts.push(usage.costs.length ? 'Some costs unavailable' : 'Cost unavailable');
    if (amounts.length) {
      const summary = node('p', 'lane-usage', amounts.join(' · '));
      summary.setAttribute('aria-label', 'Project usage');
      heading.append(summary);
    }
  }
  element.append(heading);
  if (closed) return element;
  element.classList.add('expanded');
  const grid = node('div', 'columns');
  grid.id = `columns-${project.id}`;
  grid.dataset.lane = project.id;
  for (const [id, title] of columns) {
    const column = node('section', `column ${id}`);
    const list = tasks.filter(task => task.status === id).sort((a, b) => a.spec.id.localeCompare(b.spec.id));
    const reviewPlan = id === 'review' && hasPlanReview;
    const header = node('div', 'column-header');
    header.append(node('span', 'indicator'), node('h3', '', title), node('span', 'column-count', list.length + Number(reviewPlan)));
    const cards = node('div', 'card-list');
    if (reviewPlan) cards.append(planReviewCard(project, plan));
    for (const task of list) cards.append(card(task, project));
    column.append(header, cards);
    grid.append(column);
  }
  element.append(grid, resizeHandle(project, grid.id));
  return element;
}

function planReviewCard(project, plan) {
  const result = node('article', 'card');
  const open = button('Review Plan', () => send('preview', { projectId: project.id }), 'card-title');
  open.dataset.planReview = project.id;
  const summary = plan.issueCount ? `${plan.issueCount} validation ${plan.issueCount === 1 ? 'issue' : 'issues'}` :
    plan.changeCount ? `${plan.changeCount} card ${plan.changeCount === 1 ? 'change' : 'changes'}` : 'Saved draft ready for approval';
  result.append(open, node('p', 'card-note', summary));
  return result;
}

function findResizeHandle(id) {
  return root.querySelector(`[data-lane-resize="${CSS.escape(id)}"]`);
}

function fitLanes() {
  for (const handle of root.querySelectorAll('.lane-resize')) sizeLane(handle);
}

function sizeLane(handle, requested) {
  const lane = handle.parentElement;
  const id = handle.dataset.laneResize;
  const max = window.innerHeight;
  // Leave room for the project header, the grip, and a usable card-list viewport.
  const min = Math.min(max, lane.firstElementChild.offsetHeight + handle.offsetHeight + 74);
  if (requested !== undefined) {
    const height = lane.offsetHeight;
    const next = Math.min(max, Math.max(Math.min(min, height), Math.round(requested)));
    if (next !== height) laneHeights.set(id, next);
  }
  const preferred = laneHeights.get(id);
  if (preferred !== undefined) lane.style.setProperty('--lane-height', `${Math.max(min, preferred)}px`);
  const height = lane.offsetHeight;
  handle.setAttribute('aria-valuemin', Math.min(min, height));
  handle.setAttribute('aria-valuemax', max);
  handle.setAttribute('aria-valuenow', height);
}

function resizeHandle(project, gridId) {
  const handle = node('div', 'lane-resize');
  handle.dataset.laneResize = project.id;
  handle.tabIndex = 0;
  handle.title = 'Drag or use the Up and Down arrow keys to resize';
  handle.setAttribute('role', 'separator');
  handle.setAttribute('aria-orientation', 'horizontal');
  handle.setAttribute('aria-label', `Resize ${project.name} lane`);
  handle.setAttribute('aria-controls', gridId);
  handle.addEventListener('keydown', event => {
    const height = handle.parentElement.offsetHeight;
    const step = 24;
    const sizes = { ArrowUp: height - step, ArrowDown: height + step, Home: 0, End: window.innerHeight };
    if (!Object.hasOwn(sizes, event.key)) return;
    event.preventDefault();
    sizeLane(handle, sizes[event.key]);
    saveBoardState();
  });
  handle.addEventListener('pointerdown', event => {
    if (event.button !== 0 || laneDrag) return;
    event.preventDefault();
    handle.focus({ preventScroll: true });
    laneDrag = { id: project.id, pointerId: event.pointerId, y: event.clientY, height: handle.parentElement.offsetHeight };
    // The board can replace its lanes while the pointer is down.
    root.setPointerCapture(event.pointerId);
  });
  return handle;
}

root.addEventListener('pointermove', event => {
  if (event.pointerId !== laneDrag?.pointerId) return;
  const handle = findResizeHandle(laneDrag.id);
  if (handle) sizeLane(handle, laneDrag.height + event.clientY - laneDrag.y);
});
root.addEventListener('lostpointercapture', event => {
  if (event.pointerId !== laneDrag?.pointerId) return;
  laneDrag = undefined;
  saveBoardState();
});
window.addEventListener('resize', fitLanes);

const reviewStageLabels = {
  queued: 'Waiting for reviewer', checking: 'Checking result', conflict: 'Repairing merge conflict',
  integration: 'Verified result', changes: 'Changes requested', decision: 'Needs a decision'
};

function card(task, project) {
  const result = node('article', 'card');
  const run = state.runs[task.runId];
  const opensProject = !projectId && project.id;
  const openDetails = () => send('details', { taskKey: task.key });
  const openSession = () => send('session', { taskKey: task.key });
  const question = task.status === 'in_progress' && state.sessions[`${run?.agent}:${run?.sessionId}`]?.input?.question;
  const reviewStage = state.reviewStage?.[task.key];
  const meta = node('div', 'card-meta');
  meta.append(node('span', 'task-id', task.spec.id));
  if (reviewStageLabels[reviewStage]) meta.append(node('span', reviewStage === 'decision' ? 'needs-input' : '', reviewStageLabels[reviewStage]));
  else if (question) meta.append(node('span', 'needs-input', 'Needs input'));
  if (task.source === 'imported') meta.append(node('span', '', 'Discovered'));
  const time = taskActiveTime(task, runsByTask.get(task.key) || []);
  meta.append(node('span', '', `Work time · ${activeTimeLabel(time)}`));
  const usage = usageSummary([task]);
  if (usage.tokens !== undefined) meta.append(node('span', '', `${formatUsageAmount(usage.tokens)} tokens`));
  for (const cost of usage.costs) {
    meta.append(node('span', '', `${cost.estimated ? 'Est. ' : ''}${costAmount(cost)}`));
  }
  result.append(meta, button(task.spec.title, opensProject ? openDetails : openSession, 'card-title'));
  const reason = state.blocked[task.key] || task.reason;
  if (reason) result.append(node('p', 'card-note', reason));
  if (question) result.append(node('p', 'card-note', question));
  if (task.spec.dependencies?.length && !reason?.startsWith('Waiting for ')) {
    result.append(node('p', 'card-note', `Depends on ${task.spec.dependencies.join(', ')}`));
  }
  const footer = node('div', 'card-meta card-footer');
  const agent = run?.agent || task.spec.agent || project.defaultAgent;
  if (agent) footer.append(node('span', '', agentName(agent)));
  if (state.reviewInPlanning?.[task.key]) {
    footer.append(button('Open Planning Chat', () => send('planning', { projectId: task.projectId }), 'text-button'));
  }
  const reviewer = state.reviewerSessions?.[task.key];
  if (reviewer) {
    footer.append(button('Open Review Session', () => send('reviewSession', { taskKey: task.key, sessionId: reviewer }), 'text-button'));
  }
  if (run?.sessionId && reviewStage === 'changes') {
    footer.append(button('Open Worker Session', openSession, 'text-button'));
  } else if (opensProject && (run?.sessionId || task.reviewKind === 'trust')) {
    footer.append(button('Open Session', openSession, 'text-button'));
  }
  footer.append(button(task.status === 'review' ? 'Review' : 'Details', openDetails, 'text-button'));
  result.append(footer);
  return result;
}

function showDrawer(title, name, subtitle) {
  const wasHidden = drawer.hidden;
  overlay = name;
  drawer.hidden = false;
  const panel = node('section', 'drawer-panel');
  panel.setAttribute('role', 'dialog');
  panel.setAttribute('aria-label', title);
  root.inert = name === 'project-settings' || name === 'project-completion';
  if (root.inert) panel.setAttribute('aria-modal', 'true');
  const header = node('header', 'drawer-header');
  const labels = node('div');
  labels.append(node('h2', '', title));
  if (subtitle) labels.append(node('p', 'subtle', subtitle));
  const close = button('×', closeDrawer, 'close');
  close.setAttribute('aria-label', 'Close details');
  header.append(labels, close);
  const body = node('div', 'drawer-body');
  panel.append(header, body);
  drawer.replaceChildren(panel);
  if (wasHidden || root.inert) close.focus();
  return body;
}

function closeDrawer() {
  const settingsProject = drawer.querySelector('[data-settings-project]')?.dataset.settingsProject;
  const completingProject = drawer.querySelector('[data-completing-project]')?.dataset.completingProject;
  const drawerId = overlay === 'preview' ? previewDrawer?.drawerId : detailDrawerId;
  drawer.hidden = true;
  root.inert = false;
  overlay = '';
  previewDrawer = null;
  detailKey = null;
  detailDrawerId = null;
  detailReply = null;
  lastDetails = null;
  send('close', { drawerId });
  if (settingsProject) root.querySelector(`[data-project-settings="${settingsProject}"]`)?.focus({ preventScroll: true });
  if (completingProject) root.querySelector(`[data-project-more="${completingProject}"] summary`)?.focus({ preventScroll: true });
}

function renderProjectCompletion(project) {
  const body = showDrawer(`Mark "${project.name}" complete?`, 'project-completion');
  body.dataset.completingProject = project.id;
  const actions = node('div', 'actions');
  const cancel = button('Cancel', closeDrawer);
  actions.append(cancel, button('Mark Project Complete', () => {
    closeDrawer();
    send('completeProject', { projectId: project.id });
  }, 'primary'));
  body.append(node('p', '', 'This will pause the project and hide it from the Global Board. To restore its cards and history, choose Adopt Existing Project and select the same folder.'), actions);
  cancel.focus();
}

function renderProjectSettings(project) {
  const body = showDrawer('Project Settings', 'project-settings', project.name);
  body.dataset.settingsProject = project.id;
  const select = (type, data = {}) => {
    closeDrawer();
    send(type, { projectId: project.id, ...data });
  };
  const actions = node('div', 'project-settings-actions');
  actions.append(button('Require Review of Finished Work', () => select('projectPreference', { setting: 'agentDashboard.requireReviewOfFinishedWork' })),
    button('Maximum Concurrent Project Agents', () => select('projectPreference', { setting: 'agentDashboard.maximumConcurrentProjectAgents' })),
    button('Default Agent and Integration Branch', () => select('projectSettings')));
  if (Object.hasOwn(project, 'codexApprovalReviewer')) {
    actions.append(button('Codex Approvals', () => select('projectCodexApprovals')));
  }
  body.append(actions);
}

function renderSettings() {
  const body = showDrawer('Runner Settings', 'settings');
  const form = node('form', 'settings-form');
  const label = node('label', '', 'Max Concurrent Agents');
  const number = node('input');
  number.type = 'number'; number.step = '1'; number.min = '1'; number.required = true;
  number.value = state.settings.maxConcurrent;
  label.append(number);
  const save = node('button', 'primary', 'Save Settings');
  form.append(label, node('p', 'subtle', 'The limit applies across all project windows.'));
  const supportsBudget = Object.hasOwn(state.settings, 'tokenLimit');
  const limit = node('input');
  if (supportsBudget) {
    const limitLabel = node('label', '', 'Runner token limit');
    const usage = node('p', 'subtle', `${formatUsageAmount(state.budgetTokensUsed)} tokens used since the last reset.`);
    usage.id = 'recorded-budget-tokens';
    limit.type = 'number'; limit.min = '0'; limit.max = String(Number.MAX_SAFE_INTEGER); limit.step = '1'; limit.required = true;
    limit.value = state.settings.tokenLimit ?? 0;
    limitLabel.append(limit);
    form.append(limitLabel, node('p', 'subtle', 'A positive limit lets managed Codex tasks across projects use your ChatGPT workspace billing, including eligible shared credits. Enter 0 for included usage only. In-flight requests can exceed the token limit.'),
      usage, button('Reset Token Counter', () => send('resetBudget')));
  }
  form.append(save);
  form.addEventListener('submit', event => {
    event.preventDefault();
    const settings = { maxConcurrent: Number(number.value) };
    if (supportsBudget) {
      settings.tokenLimit = Number(limit.value);
      settings.allowCodexWorkspaceCredits = settings.tokenLimit > 0;
    }
    send('settings', { settings });
    closeDrawer();
  });
  body.append(form);
}

function renderPreview(preview) {
  const { projectId: project, plan, projectName: title, drawerId } = preview;
  const body = showDrawer('Plan Preview', 'preview', title || state?.projects[project]?.name);
  const repair = plan.issues.length > 0;
  const importTasks = !repair && plan.tasks.length === 0;
  const startPlanning = importTasks && !plan.publishedRevision && !plan.needsReview;
  if (repair) {
    const issues = node('ul', 'issues');
    for (const issue of plan.issues) issues.append(node('li', '', `Line ${issue.line}${issue.task ? ` · ${issue.task}` : ''} · ${issue.reason}`));
    body.append(node('h3', '', 'Resolve these issues before publishing'), issues);
  }
  if (plan.changes.length) {
    const changes = node('ul', 'plan-changes');
    for (const change of plan.changes) {
      const row = node('li');
      const item = node('div', '', `${change.id} ${change.title}`);
      if (change.reason) item.append(node('div', 'subtle', change.reason));
      row.append(node('strong', '', change.kind), item);
      if (change.ready) row.append(node('span', 'ready', 'Eligible'));
      changes.append(row);
    }
    body.append(changes);
  } else if (!repair && !startPlanning) {
    body.append(node('p', 'subtle', plan.revision === plan.publishedRevision ? 'This saved revision is published.' : 'This draft has no card changes.'));
  }
  const changed = new Set(plan.changes.map(change => change.id));
  const held = plan.tasks.filter(task => task.hold && !changed.has(task.id));
  if (held.length) {
    const list = node('ul', 'criteria');
    for (const task of held) list.append(node('li', '', `${task.id} ${task.title} · ${task.hold}`));
    body.append(node('h3', '', 'Held tasks'), list);
  }
  const actions = node('div', 'actions');
  if (startPlanning) {
    body.append(node('p', 'subtle', 'Describe what you want this project to accomplish in Planning Chat.'));
    actions.append(button('Planning Chat', () => send('planning', { projectId: project }), 'primary'));
  }
  if (repair || importTasks) {
    body.append(node('p', 'subtle', repair
      ? 'Use the validation issues, chat history, and local planning documents to prepare a repair.'
      : 'Import tasks from the planning chat and local planning documents.'));
    actions.append(button(repair ? 'Repair with Planning Chat' : 'Import with Planning Chat',
      () => send('draftAdoption', { projectId: project, revision: plan.revision }), startPlanning ? '' : 'primary'));
  }
  const publishButtons = [
    { title: 'Publish Plan', start: false, detail: 'Publish the revision and keep the project’s current Run or Pause state' },
    { title: 'Publish and Start Working', start: true, detail: 'Publish the revision and set the project to Run' }
  ].map(({ title, start, detail }) => {
    const publish = button(title, () => {
      preview.pending = true;
      for (const action of publishButtons) action.disabled = true;
      send('publish', { projectId: project, revision: plan.revision, start, drawerId });
    }, !start && !repair && !importTasks ? 'primary' : '');
    publish.title = detail;
    publish.disabled = repair || !plan.needsReview || !!preview.pending || (start && !!state?.projects[project]?.completed);
    return publish;
  });
  actions.append(...publishButtons, button('Open PLAN.md', () => send('plan', { projectId: project })),
    button('Refresh Preview', () => send('refreshPreview', { drawerId })));
  body.append(actions);
}

function usageDetails(attempts) {
  const section = node('section');
  section.append(node('h3', '', 'Usage'));
  if (!attempts.length) {
    section.append(node('p', 'subtle', 'Usage unavailable. This task has no recorded session.'));
    return section;
  }
  const list = node('ul', 'criteria');
  for (const [index, run] of attempts.entries()) {
    const item = node('li');
    const usage = run.imported ? undefined : run.usage;
    const turns = Object.keys(usage?.turnIds || {}).length;
    const label = `Attempt ${index + 1} · ${agentName(run.agent)}`;
    item.append(node('strong', '', turns ? `${label} · ${turns} recorded ${turns === 1 ? 'turn' : 'turns'}` : label));
    const total = recordedTokens(run);
    if (total === undefined) {
      item.append(node('div', 'subtle', run.imported ? 'Usage unavailable for this imported session.' : 'Token usage unavailable.'));
    } else {
      const fields = [['inputTokens', 'Input'], ['cachedInputTokens', 'Cached input'], ['outputTokens', 'Output']];
      const breakdown = fields.filter(([field]) => usage?.[field] != null)
        .map(([field, name]) => `${name} ${formatUsageAmount(usage[field])}`);
      item.append(node('div', 'subtle', [`${formatUsageAmount(total)} tokens`, ...breakdown].join(' · ')));
      if (usage?.partial || breakdown.length < fields.length) {
        item.append(node('div', 'subtle', 'Partial usage. Some token or turn details are unavailable.'));
      }
    }
    for (const cost of usage?.costs || []) {
      item.append(node('div', 'subtle', `${cost.estimated ? 'Estimated cost' : 'Reported cost'} ${costAmount(cost)}`));
    }
    if (total !== undefined && !usage?.costs?.length) item.append(node('div', 'subtle', 'Cost unavailable.'));
    list.append(item);
  }
  section.append(list);
  return section;
}

function appendAcceptedResult(body, result, run) {
  if (result.integration) body.append(node('p', 'subtle', `Integrated at ${result.integration}`));
  if (result.deliverable && result.deliverable !== run?.handoff?.trim()) body.append(node('p', 'preserve', result.deliverable));
  if (run?.handoff) body.append(node('h3', '', 'Accepted handoff'), node('p', 'preserve', run.handoff));
  if (run?.completion) {
    const report = run.completion;
    const verification = node('details', 'result-history');
    verification.append(node('summary', '', 'Accepted verification'), node('p', 'preserve', `Verified commit ${report.commit}`));
    if (report.noTests) verification.append(node('p', 'preserve', report.noTests));
    const checks = node('ul', 'criteria');
    for (const test of report.tests || []) checks.append(node('li', 'preserve', `${test.command}\n${test.detail}`));
    for (const [index, criterion] of report.criteria.entries()) {
      checks.append(node('li', 'preserve', `${run.spec.acceptance[index]}\n${criterion.detail}`));
    }
    verification.append(checks);
    body.append(verification);
  }
  if (run?.acceptedAt) {
    const revision = run.revision ? ` · Plan revision ${run.revision.slice(0, 12)}` : '';
    body.append(node('p', 'subtle', `Source run ${run.id}${revision}`));
  }
}

function appendProjectReviews(body, reviews = [], currentReason) {
  for (const review of reviews.slice().reverse()) {
    if (!review.report) continue;
    const section = node('details', 'result-history project-review');
    const latest = review === reviews.at(-1);
    section.open = latest;
    section.append(node('summary', '', review.dedicated ? 'Dedicated review' : 'Project-agent review'));
    const commit = review.report.commit || review.commit;
    if (commit) section.append(node('p', 'preserve', `Reviewed commit ${commit}\nIntegration branch ${review.targetBranch}`));
    section.append(node('p', 'preserve', review.report.summary));
    if (review.report.tests?.length) {
      const evidence = node('ul', 'criteria');
      for (const test of review.report.tests) evidence.append(node('li', 'preserve', test));
      section.append(node('strong', '', 'Project-agent test evidence'), evidence);
    }
    for (const [label, checks] of [['Test results', review.report.checks], ['Criteria outcomes', review.report.criteria]]) {
      if (!checks?.length) continue;
      const evidence = node(label === 'Criteria outcomes' ? 'ol' : 'ul', 'criteria');
      for (const check of checks) evidence.append(node('li', 'preserve', [check.command, check.status, check.detail].filter(Boolean).join(' · ')));
      section.append(node('strong', '', label), evidence);
    }
    if (review.report.noTests) section.append(node('p', 'preserve', review.report.noTests));
    if (review.report.deliverable) section.append(node('p', 'preserve', review.report.deliverable));
    if (review.reason && review.reason !== review.report.summary && (!latest || review.reason !== currentReason)) {
      section.append(node('p', 'preserve', review.reason));
    }
    body.append(section);
  }
}

function appendRepair(body, task, run, repair) {
  const section = node('details', 'result-history approval-repair');
  section.open = repair.state !== 'finished' && task.status !== 'done';
  const failure = repair.failure;
  let label = 'Git approval repair';
  if (failure.kind === 'verification') label = 'Verification repair';
  if (failure.operation === 'Project agent review') label = 'Changes requested';
  section.append(node('summary', '', label));
  section.append(node('p', 'preserve', [failure.operation, failure.message, failure.output].filter(Boolean).join('\n')),
    node('p', 'preserve', `Task branch ${run.branch} at ${failure.sourceCommit}\nIntegration target ${failure.targetBranch} at ${failure.targetCommit}`));
  if (failure.conflicts?.length) {
    const paths = node('ul', 'criteria');
    for (const path of failure.conflicts) paths.append(node('li', 'preserve', path));
    section.append(node('strong', '', 'Conflicting paths'), paths);
  }
  if (repair.reviewDraft?.trim()) section.append(node('strong', '', 'Previous review draft'), node('p', 'preserve', repair.reviewDraft));
  body.append(section);
}

function renderDetails(task, run, details) {
  if (!task) return;
  const attempts = runsByTask.get(task.key) || [];
  const previous = Object.values(state?.runs || {})
    .filter(attempt => attempt.taskKey === task.key && attempt.acceptedAt && attempt.id !== run?.id)
    .sort((a, b) => b.acceptedAt - a.acceptedAt || a.id.localeCompare(b.id));
  const repair = run?.approvalRepairs?.at(-1);
  const boardReason = state?.blocked?.[task.key];
  const automaticReview = state?.automaticReview?.[task.key];
  const openPlanning = state?.reviewInPlanning?.[task.key];
  const reviewer = state?.reviewerSessions?.[task.key];
  const stage = reviewStageLabels[state?.reviewStage?.[task.key]];
  const raw = JSON.stringify([task, run, details, attempts, previous, boardReason, automaticReview, openPlanning, reviewer, stage]);
  if (overlay === 'details' && raw === lastDetails) return;
  const draft = new Map(detailReply?.draft);
  for (const input of drawer.querySelectorAll('[data-draft]')) {
    if (!input.hasAttribute('data-handoff') || input.value !== input.defaultValue) draft.set(input.dataset.draft, input.value);
  }
  const focused = document.activeElement;
  const selection = focused instanceof HTMLTextAreaElement ? [focused.selectionStart, focused.selectionEnd] : null;
  const scroll = drawer.querySelector('.drawer-body')?.scrollTop || 0;
  const historyOpen = drawer.querySelector('.previous-results')?.open || false;
  lastDetails = raw;
  const body = showDrawer(task.spec.title, 'details', [task.spec.id, statusName(task.status), stage].filter(Boolean).join(' · '));
  const reason = details?.importedReview ? details.importedReview.blocker :
    boardReason || (task.reviewKind === 'final' && run?.completionIssue) || (task.status === 'todo' && task.spec.hold) || task.reason;
  if (reason) body.append(node('p', 'review-reason', reason));
  if (repair) appendRepair(body, task, run, repair);
  appendProjectReviews(body, run?.projectReviews, reason);
  if (run?.revision && task.revision !== run.revision) body.append(node('p', 'subtle', 'This run uses the task definition from the earlier published revision.'));
  if (task.status === 'done') appendAcceptedResult(body, task, run);
  if (previous.length) {
    const history = node('details', 'result-history previous-results');
    history.open = historyOpen;
    history.append(node('summary', '', 'Previous accepted results'));
    for (const attempt of previous) {
      const entry = node('article', 'activity');
      entry.append(node('strong', '', attempt.spec.title));
      appendAcceptedResult(entry, attempt, attempt);
      appendProjectReviews(entry, attempt.projectReviews);
      history.append(entry);
    }
    body.append(history);
  }
  body.append(activeTimeDetails(task, attempts));
  if (attempts.length || task.status === 'done') body.append(usageDetails(attempts));
  const spec = run?.spec || task.spec;
  if (spec.description) body.append(node('p', 'preserve', spec.description));
  if (spec.acceptance?.length) {
    const criteria = node('ul', 'criteria');
    for (const text of spec.acceptance) criteria.append(node('li', '', text));
    body.append(node('h3', '', 'Acceptance criteria'), criteria);
  }
  const actions = node('div', 'actions detail-actions');
  const session = details?.session;
  const live = ['active', 'waiting'].includes(session?.status) || !!session?.input?.question ||
    (session?.fromHook && session.status === 'unknown');
  const managedCodex = run?.agent === 'codex' && !run.imported;
  const savedCodexIDE = session?.launcher === 'codex-vscode' && ['idle', 'done', 'failed'].includes(session.status);
  if (openPlanning) actions.append(button('Open Planning Chat', () => send('planning', { projectId: task.projectId })));
  if (reviewer) actions.append(button('Open Review Session', () => send('reviewSession', { taskKey: task.key, sessionId: reviewer })));
  if (run?.sessionId || task.reviewKind === 'trust') actions.append(button(task.reviewKind === 'trust' ? 'Open Claude Code to Trust Worktree' : 'Open Session', () => send('session', { taskKey: task.key }), 'primary'));
  const claudeTerminal = session?.agent === 'claude' &&
    (session.launcher === 'claude-background' || (!live && !session.pid && !session.fromHook));
  if ((managedCodex && run.sessionId) || (savedCodexIDE && !live) || claudeTerminal) {
    actions.append(button('Open in Terminal', () => send('session', { taskKey: task.key, terminal: true })));
  }
  if (run?.worktree) actions.append(
    button(run.imported ? 'View Checkout Changes' : 'View Changes', () => send('changes', { taskKey: task.key })),
    button(run.imported ? 'Open Checkout' : 'Open Worktree', () => send('worktree', { taskKey: task.key })));
  if (task.spec.originSession) {
    const origin = button('Open Originating Codex Chat', () => send('originatingChat', { taskKey: task.key }));
    origin.title = task.spec.originSession;
    actions.append(origin);
  }
  if (task.reviewKind === 'trust' || (task.status === 'todo' && run?.phase === 'setup')) actions.append(button('Retry Task', () => send('retry', { taskKey: task.key })));
  if (task.reviewKind === 'repair' && repair?.state === 'queued' && task.published) {
    actions.append(button('Retry Repair', () => send('retry', { taskKey: task.key })));
  }
  if (task.reviewKind === 'repair' && repair?.state === 'manual') {
    actions.append(button('Open Original Session with Repair', () => send('prepareRepair', { taskKey: task.key, repairId: repair.id })));
  }
  if (task.status === 'todo' && task.published && !run) actions.append(button('Record Completed Work', () => send('recordCompleted', { taskKey: task.key })));
  if (task.source === 'imported') {
    actions.append(button('Rename Card', () => send('rename', { taskKey: task.key })));
    if (task.status !== 'done') actions.append(button('Link to Plan Task', () => send('link', { taskKey: task.key })));
  }
  if (actions.children.length) body.append(actions);
  const projectReview = run?.projectReviews?.at(-1);
  const project = state?.projects?.[task.projectId];
  const planning = state?.sessions?.[`codex:${project?.planningSession}`];
  const reviewPending = (openPlanning && (planning?.status === 'waiting' || planning?.input?.question)) ||
    !!project?.coordination?.turn?.reviews?.[task.spec.id]?.report ||
    (automaticReview === undefined && (projectReview?.status === 'stale' ||
      (projectReview?.runUpdated === run?.updated && ['pending', 'blocked', 'worker', 'recheck'].includes(projectReview?.status))));
  if (task.status === 'review' && ['final', 'interrupted'].includes(task.reviewKind) && !live && !details?.requests?.length &&
      !reviewPending && !automaticReview) {
    appendApproval(body, task, run, details);
  }
  const replyFeedback = node('div', 'reply-feedback');
  replyFeedback.setAttribute('role', 'alert');
  body.append(replyFeedback);
  if (details?.reviewerRequests?.length) {
    body.append(node('h3', '', 'Reviewer requests'));
    for (const request of details.reviewerRequests) body.append(requestBlock(task, request, details.reviewerSession));
  }
  if (details?.requests?.length) {
    body.append(node('h3', '', 'Pending requests'));
    for (const request of details.requests) body.append(requestBlock(task, request));
  } else if (session?.owned && session.agent === 'codex' && !session.input?.question && task.status === 'review' &&
      task.reviewKind !== 'repair' && details.session.status !== 'active') {
    const input = node('textarea');
    input.placeholder = 'Reply in this Codex session'; input.required = true; input.dataset.draft = `${task.key}/reply`;
    input.setAttribute('aria-label', 'Reply in this Codex session');
    const form = replyForm({ taskKey: task.key }, () => ({ text: input.value }));
    form.append(input, node('button', 'primary', 'Send Reply'));
    body.append(form);
  }
  if (details?.tests?.length) {
    const evidence = node('ul', 'criteria');
    for (const test of details.tests) evidence.append(node('li', 'preserve', test));
    body.append(node('h3', '', 'Test evidence'), evidence);
  }
  if (details?.activity?.length) {
    body.append(node('h3', '', 'Session activity'));
    for (const activity of details.activity) {
      const entry = node('article', 'activity');
      entry.append(node('div', 'subtle', `${activity.kind}${activity.status ? ` · ${activity.status}` : ''}`), node('pre', '', activity.text));
      body.append(entry);
    }
  } else if (run?.sessionId) {
    body.append(node('p', 'subtle', `Session ${details?.session?.id || run.sessionId}`));
  }
  for (const input of body.querySelectorAll('[data-draft]')) {
    if (draft.has(input.dataset.draft)) input.value = draft.get(input.dataset.draft);
    if (input.dataset.draft === focused?.dataset?.draft) {
      input.focus({ preventScroll: true });
      if (selection && input instanceof HTMLTextAreaElement) input.setSelectionRange(...selection);
    }
  }
  updateReplyFeedback(body);
  body.scrollTop = scroll;
}

function appendApproval(body, task, run, details) {
  const result = details?.importedReview;
  if (run?.imported) {
    body.append(node('h3', '', 'Session result'));
    if (!result) {
      body.append(node('p', 'subtle', 'Checking the original session result…'));
      return;
    }
    if (result.commit) {
      body.append(node('p', 'preserve', `${result.subject}\nCommit ${result.commit}`),
        node('p', 'subtle', result.integrated ? `Already integrated into ${result.branch}` : `Approve integrates this commit into ${result.branch}.`),
        button('View Reviewed Commit', () => send('reviewedPatch', { taskKey: task.key, resultId: result.id })));
    }
    if (result.canPrepare) {
      body.append(button('Ask Original Session', () => send('prepareResult', { taskKey: task.key, runId: run.id })));
    }
    if (!result.id) return;
  }
  const form = node('form', 'reply');
  const label = node('label', '', 'Handoff');
  const input = node('textarea');
  input.rows = 6;
  input.placeholder = result?.canVerify ? 'What you verified and what passed' : 'Decisions, changed files or deliverables, test results, and open caveats';
  input.defaultValue = run?.reviewDraft ?? (details?.handoffDraft || '');
  const draftKey = `${task.key}/${run?.id}`;
  input.dataset.draft = `${draftKey}/handoff`;
  input.dataset.handoff = '';
  if (run) input.addEventListener('input', () => send('reviewDraft', { taskKey: task.key, runId: run.id, handoff: input.value }));
  label.append(input);
  form.append(label);
  const verificationOnly = result?.canVerify === true;
  input.required = verificationOnly;
  const checked = run?.projectReviews?.at(-1);
  if (run?.branch && !run.imported && !(checked?.dedicated && checked.report?.deliverable && !checked.commit)) {
    form.append(node('p', 'subtle', 'Approve merges the committed work into the project’s integration branch.'));
  }
  form.append(node('button', 'primary', verificationOnly ? 'Approve Verification' : 'Approve'));
  form.addEventListener('submit', event => {
    event.preventDefault();
    send('accept', { taskKey: task.key, runId: run?.id, runUpdated: run?.updated, handoff: input.value,
      resultId: result?.id, verificationOnly, drawerId: detailDrawerId });
  });
  body.append(form);
}

function replyForm({ taskKey, requestId, reviewerSession }, readReply) {
  const form = node('form', 'reply');
  form.dataset.reply = JSON.stringify([taskKey, reviewerSession, requestId]);
  form.addEventListener('submit', event => {
    event.preventDefault();
    if (detailReply?.pending) return;
    const reply = { requestId, ...readReply() };
    if (reply.text !== undefined) {
      reply.text = reply.text.trim();
      if (!reply.text) return;
    }
    const draft = Array.from(form.querySelectorAll('[data-draft]'), input => [input.dataset.draft, input.value]);
    detailReply = { form: form.dataset.reply, draft, pending: true };
    updateReplyFeedback(drawer.querySelector('.drawer-body'));
    send('reply', { taskKey, reviewerSession, reply, drawerId: detailDrawerId });
  });
  return form;
}

function updateReplyFeedback(body) {
  const feedback = body.querySelector('.reply-feedback');
  const forms = Array.from(body.querySelectorAll('[data-reply]'));
  for (const form of forms) {
    for (const button of form.querySelectorAll('button')) button.disabled = !!detailReply?.pending;
  }
  feedback.replaceChildren();
  if (!detailReply?.error) return;
  feedback.append(node('p', 'reply-error', detailReply.error));
  if (!forms.some(form => form.dataset.reply === detailReply.form)) {
    feedback.append(node('strong', '', 'Unsent reply'), node('p', 'preserve', detailReply.draft.map(([, value]) => value).join('\n')));
  }
}

function requestBlock(task, request, reviewerSession) {
  const target = { taskKey: task.key, reviewerSession, requestId: request.id };
  const decide = decision => send('reply', { taskKey: task.key, reviewerSession, reply: { requestId: request.id, decision } });
  const block = node('div', 'request');
  block.append(node('p', 'preserve', request.text));
  if (request.type === 'approval') {
    const actions = node('div', 'actions');
    const labels = { accept: 'Approve Once', decline: 'Decline', cancel: 'Cancel' };
    for (const decision of request.decisions || Object.keys(labels)) {
      if (Object.hasOwn(labels, decision)) {
        actions.append(button(labels[decision], () => decide(decision), decision === 'accept' ? 'primary' : ''));
      }
    }
    block.append(actions);
  } else if (request.type === 'dashboard-input') {
    const label = node('label', '', 'Answer');
    const field = node('textarea');
    field.required = true;
    field.dataset.draft = `${task.key}/${request.id}`;
    label.append(field);
    const form = replyForm(target, () => ({ text: field.value }));
    const actions = node('div', 'actions');
    const cancel = button('Cancel Question', () => decide('cancel'));
    actions.append(node('button', 'primary', 'Send Reply'), cancel);
    form.append(label, actions);
    block.append(form);
  } else if (request.type === 'question') {
    const fields = new Map();
    const form = replyForm(target, () => {
      const answers = Object.fromEntries([...fields].map(([id, field]) => [id, [field.value]]));
      return { answers };
    });
    for (const question of request.questions || []) {
      const label = node('label', '', question.text);
      let field;
      if (question.options?.length && !question.other) {
        field = node('select');
        field.required = true;
        const choose = node('option', '', 'Choose an answer');
        choose.value = '';
        choose.disabled = true;
        choose.selected = true;
        field.append(choose);
        for (const option of question.options) field.append(node('option', '', option));
      } else {
        field = node('input'); field.type = 'text'; field.required = true;
        if (question.options?.length) {
          const suggestions = node('datalist');
          suggestions.id = `answer-${encodeURIComponent(request.id)}-${fields.size}`;
          for (const choice of question.options) {
            const option = node('option');
            option.value = choice;
            suggestions.append(option);
          }
          field.setAttribute('list', suggestions.id);
          field.placeholder = 'Choose or enter an answer';
          form.append(suggestions);
        }
      }
      field.dataset.draft = `${request.id}/${question.id}`;
      fields.set(question.id, field);
      label.append(field); form.append(label);
    }
    form.append(node('button', 'primary', 'Send Answers'));
    block.append(form);
  }
  return block;
}

let noticeTimer;
function showNotice(text, error) {
  clearTimeout(noticeTimer);
  notice.textContent = text;
  notice.classList.toggle('error', error);
  if (!error) noticeTimer = setTimeout(() => { notice.textContent = ''; }, 3500);
}

window.addEventListener('message', event => {
  const msg = event.data;
  switch (msg.type) {
    case 'board':
      state = msg.state;
      runsByTask.clear();
      for (const run of Object.values(state.runs)) {
        if (!state.tasks[run.taskKey] || (!run.sessionId && !run.tokensUsed && !run.activeTime && !run.activeTimeMissing && !run.activeTimeHistory)) continue;
        if (!runsByTask.has(run.taskKey)) runsByTask.set(run.taskKey, []);
        runsByTask.get(run.taskKey).push(run);
      }
      for (const attempts of runsByTask.values()) attempts.sort((a, b) => a.created - b.created || a.id.localeCompare(b.id));
      renderBoard();
      break;
    case 'offline': renderOffline(); break;
    case 'preview':
      if (previewDrawer?.drawerId === msg.drawerId) Object.assign(previewDrawer, msg);
      else previewDrawer = msg;
      renderPreview(previewDrawer);
      break;
    case 'publication':
      if (overlay === 'preview' && previewDrawer?.drawerId === msg.drawerId) {
        if (msg.error) {
          previewDrawer.pending = false;
          renderPreview(previewDrawer);
        } else closeDrawer();
      }
      showNotice(msg.error || 'Plan published.', !!msg.error);
      break;
    case 'details':
      if (msg.open) {
        detailKey = msg.key;
        detailDrawerId = msg.drawerId;
        detailReply = null;
        lastDetails = null;
      }
      if (msg.open || (overlay === 'details' && detailDrawerId === msg.drawerId && detailKey === msg.key)) renderDetails(msg.task, msg.run, msg.details);
      break;
    case 'replyResult':
      if (overlay === 'details' && detailDrawerId === msg.drawerId && detailKey === msg.taskKey && detailReply) {
        if (msg.error) {
          detailReply.pending = false;
          detailReply.error = msg.error;
          updateReplyFeedback(drawer.querySelector('.drawer-body'));
          drawer.querySelector('.reply-error')?.scrollIntoView({ block: 'nearest' });
        } else closeDrawer();
      } else if (msg.error) showNotice(msg.error, true);
      break;
    case 'approved':
      if (overlay === 'details' && detailKey === msg.taskKey && detailDrawerId === msg.drawerId) closeDrawer();
      break;
    case 'notice': showNotice(msg.message, false); break;
    case 'error': showNotice(msg.message, true); break;
  }
});
window.addEventListener('keydown', event => { if (event.key === 'Escape' && !drawer.hidden) closeDrawer(); });
saveBoardState();
root.append(node('p', 'loading', 'Connecting to the local runner…'));
send('ready');
