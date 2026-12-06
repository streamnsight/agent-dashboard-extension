'use strict';

const vscode = acquireVsCodeApi();
const root = document.getElementById('board');
const drawer = document.getElementById('drawer');
const notice = document.getElementById('notice');
const columns = [['todo', 'TODO'], ['in_progress', 'In Progress'], ['review', 'Review'], ['done', 'Done']];
const projectId = document.body.dataset.projectId;
const saved = vscode.getState() || {};
const collapsed = new Set(saved.collapsed || []);
const runsByTask = new Map();
let state = null;
let overlay = '';
let detailKey;
let lastDetails;

const send = (type, data = {}) => vscode.postMessage({ type, ...data });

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

function recordedTokens(run) {
  if (!run.imported && (run.tokensUsed > 0 || run.usage?.reported)) return run.tokensUsed ?? 0;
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
  actions.append(focused ? button('Open Global Board', () => send('global')) : button('New Project Plan', () => send('newProject'), 'primary'));
  if (!focused) actions.append(button('Global Plan', () => send('globalPlan')));
  actions.append(button('Settings', renderSettings));
  header.append(heading, actions);

  const capacity = node('section', 'capacity');
  capacity.setAttribute('aria-label', 'Agent activity across projects');
  capacity.append(stat('Agents active', state.running, 'active'), stat('Waiting for input', state.waiting, 'waiting'),
    stat('Slots available', `${state.available} / ${state.settings.maxConcurrent}`, 'available'));
  const limit = state.settings.tokenLimit;
  const used = state.budgetTokensUsed;
  const reached = limit > 0 && used >= limit;
  if (limit > 0) capacity.append(stat('Budget tokens used', `${used.toLocaleString()} / ${limit.toLocaleString()}`, reached ? 'waiting' : ''));
  const dispatch = node('div', `dispatch ${state.settings.dispatchEnabled && !reached ? 'enabled' : ''}`);
  const dispatchStatus = state.settings.dispatchEnabled ? 'Automatic dispatch on' : 'Dispatch paused';
  dispatch.append(node('span', 'indicator'), node('span', '', reached ? 'Token limit reached' : dispatchStatus));
  capacity.append(dispatch);
  const usage = drawer.querySelector('#recorded-budget-tokens');
  if (usage && used !== undefined) usage.textContent = `${used.toLocaleString()} tokens used since the last reset.`;

  const scroll = new Map(Array.from(root.querySelectorAll('.columns')).map(grid => [grid.dataset.lane, grid.scrollLeft]));
  root.replaceChildren(header, capacity);
  const providerProblems = Object.entries(state.providers || {}).filter(([, result]) => !result.ready && result.reason);
  if (providerProblems.length) {
    const provider = node('details', 'providers');
    provider.append(node('summary', '', `${providerProblems.length} ${providerProblems.length === 1 ? 'agent needs' : 'agents need'} attention`));
    for (const [agent, result] of providerProblems) {
      const row = node('p');
      row.append(node('strong', '', agentName(agent) + ' '), document.createTextNode(result.reason));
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
      empty.append(node('h2', '', 'Create your first project plan'), node('p', '', 'Choose a folder to open a planning chat and create its PLAN.md.'));
      lanes.append(empty);
    }
  }
  root.append(lanes);
  for (const grid of root.querySelectorAll('.columns')) grid.scrollLeft = scroll.get(grid.dataset.lane) || 0;
}

function lane(project, tasks, collapsible) {
  const element = node('section', 'lane');
  const heading = node('header', 'lane-header');
  const label = node('div', 'lane-label');
  const closed = collapsible && collapsed.has(project.id);
  if (collapsible) {
    const toggle = button(closed ? '›' : '⌄', () => {
      if (closed) collapsed.delete(project.id); else collapsed.add(project.id);
      vscode.setState({ projectId, collapsed: [...collapsed] });
      renderBoard();
      root.querySelector(`[data-lane-toggle="${project.id}"]`)?.focus();
    }, 'disclosure');
    toggle.dataset.laneToggle = project.id;
    toggle.setAttribute('aria-expanded', String(!closed));
    toggle.setAttribute('aria-label', `${closed ? 'Expand' : 'Collapse'} ${project.name}`);
    label.append(toggle);
  }
  const name = node('h2', '', project.id ? undefined : project.name);
  if (project.id) name.append(button(project.name, () => send('plan', { projectId: project.id }), 'project-name'));
  label.append(name);
  const planningSession = project.planningSession && state.sessions[`${project.planningAgent}:${project.planningSession}`];
  if (planningSession?.status === 'active' || planningSession?.status === 'waiting') {
    label.append(node('span', 'planning-activity', planningSession.status === 'active' ? 'Planning active' : 'Planning needs input'));
  }
  heading.append(label);
  if (closed) {
    const counts = node('div', 'collapsed-counts');
    for (const [id, title] of columns) counts.append(node('span', `count ${id}`, `${title} ${tasks.filter(task => task.status === id).length}`));
    heading.append(counts);
  }
  if (project.id) {
    const actions = node('div', 'actions lane-actions');
    actions.append(button('Planning Chat', () => send('planning', { projectId: project.id })),
      button('Check Plan', () => send('preview', { projectId: project.id })));
    if (!projectId) actions.append(button('Open Project Window', () => send('projectWindow', { projectId: project.id })));
    const more = node('details', 'more');
    more.append(node('summary', '', 'More'));
    const options = node('div', 'more-options');
    options.append(button('Pin Planning Chat', () => { more.removeAttribute('open'); send('planning', { projectId: project.id, choose: true }); }),
      button('Project Settings', () => { more.removeAttribute('open'); send('projectSettings', { projectId: project.id }); }));
    more.append(options);
    actions.append(more);
    heading.append(actions);
  }
  element.append(heading);
  if (closed) return element;
  const grid = node('div', 'columns');
  grid.dataset.lane = project.id;
  for (const [id, title] of columns) {
    const column = node('section', `column ${id}`);
    const list = tasks.filter(task => task.status === id).sort((a, b) => a.spec.id.localeCompare(b.spec.id));
    const header = node('div', 'column-header');
    header.append(node('span', 'indicator'), node('h3', '', title), node('span', 'column-count', list.length));
    column.append(header);
    for (const task of list) column.append(card(task, project));
    grid.append(column);
  }
  element.append(grid);
  return element;
}

function card(task, project) {
  const result = node('article', 'card');
  const run = state.runs[task.runId];
  const meta = node('div', 'card-meta');
  meta.append(node('span', 'task-id', task.spec.id));
  if (task.source === 'imported') meta.append(node('span', '', 'Discovered'));
  const counts = (runsByTask.get(task.key) || []).map(recordedTokens).filter(count => count !== undefined);
  if (counts.length) meta.append(node('span', '', `${counts.reduce((total, count) => total + count, 0).toLocaleString()} tokens`));
  result.append(meta, button(task.spec.title, () => send('session', { taskKey: task.key }), 'card-title'));
  const reason = state.blocked[task.key] || task.reason;
  if (reason) result.append(node('p', 'card-note', reason));
  if (task.spec.dependencies?.length && !reason?.startsWith('Waiting for ')) {
    result.append(node('p', 'card-note', `Depends on ${task.spec.dependencies.join(', ')}`));
  }
  const footer = node('div', 'card-meta card-footer');
  const agent = run?.agent || task.spec.agent || project.defaultAgent;
  if (agent) footer.append(node('span', '', agentName(agent)));
  footer.append(button(task.status === 'review' ? 'Review' : 'Details', () => send('details', { taskKey: task.key }), 'text-button'));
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
  if (wasHidden) close.focus();
  return body;
}

function closeDrawer() {
  drawer.hidden = true;
  overlay = '';
  detailKey = null;
  lastDetails = null;
  send('close');
}

function renderSettings() {
  const body = showDrawer('Runner Settings', 'settings');
  const form = node('form', 'settings-form');
  const label = node('label', '', 'Max Concurrent Agents');
  const number = node('input');
  number.type = 'number'; number.step = '1'; number.min = '1'; number.required = true;
  number.value = state.settings.maxConcurrent;
  label.append(number);
  const check = node('label', 'check');
  const enabled = node('input'); enabled.type = 'checkbox'; enabled.checked = state.settings.dispatchEnabled;
  check.append(enabled, document.createTextNode('Enable automatic dispatch'));
  const supportsCredits = Object.hasOwn(state.settings, 'allowCodexWorkspaceCredits');
  const credits = node('input');
  credits.type = 'checkbox';
  credits.checked = state.settings.allowCodexWorkspaceCredits === true;
  const creditsLabel = node('label', 'check');
  creditsLabel.append(credits, document.createTextNode('Allow Codex to use workspace credits'));
  const save = node('button', 'primary', 'Save Settings');
  form.append(label, node('p', 'subtle', 'The limit applies across all project windows.'), check);
  const supportsBudget = Object.hasOwn(state.settings, 'tokenLimit');
  const limit = node('input');
  if (supportsBudget) {
    const limitLabel = node('label', '', 'Runner token limit');
    const usage = node('p', 'subtle', `${state.budgetTokensUsed.toLocaleString()} tokens used since the last reset.`);
    usage.id = 'recorded-budget-tokens';
    limit.type = 'number'; limit.min = '0'; limit.max = String(Number.MAX_SAFE_INTEGER); limit.step = '1'; limit.required = true;
    limit.value = state.settings.tokenLimit ?? 0;
    limitLabel.append(limit);
    form.append(limitLabel, node('p', 'subtle', 'Enter 0 for unlimited. The limit covers dashboard-managed Codex work across projects. In-flight requests can take usage over the limit.'),
      usage, button('Reset Token Counter', () => send('resetBudget')));
  }
  if (supportsCredits) {
    form.append(creditsLabel, node('p', 'subtle', 'Codex uses your ChatGPT sign-in across projects. Runs can draw from shared workspace credits when allowed by your workspace.'));
  }
  form.append(save);
  form.addEventListener('submit', event => {
    event.preventDefault();
    const settings = { maxConcurrent: Number(number.value), dispatchEnabled: enabled.checked };
    if (supportsCredits) settings.allowCodexWorkspaceCredits = credits.checked;
    if (supportsBudget) settings.tokenLimit = Number(limit.value);
    send('settings', { settings });
    closeDrawer();
  });
  body.append(form);
}

function renderPreview(project, plan, title) {
  const body = showDrawer('Plan Preview', 'preview', title || state?.projects[project]?.name);
  if (plan.issues.length) {
    const issues = node('ul', 'issues');
    for (const issue of plan.issues) issues.append(node('li', '', `Line ${issue.line}${issue.task ? ` · ${issue.task}` : ''} · ${issue.reason}`));
    body.append(node('h3', '', 'Resolve these issues before publishing'), issues);
  } else if (plan.changes.length) {
    const changes = node('ul', 'plan-changes');
    for (const change of plan.changes) {
      const row = node('li');
      row.append(node('strong', '', change.kind), node('span', '', `${change.id} ${change.title}`));
      if (change.ready) row.append(node('span', 'ready', 'Eligible'));
      changes.append(row);
    }
    body.append(changes);
  } else {
    body.append(node('p', 'subtle', plan.revision === plan.publishedRevision ? 'This saved revision is published.' : 'This draft has no card changes.'));
  }
  const actions = node('div', 'actions');
  const publish = button('Publish Plan', () => {
    publish.disabled = true;
    send('publish', { projectId: project, revision: plan.revision });
  }, 'primary');
  publish.disabled = !!plan.issues.length || plan.revision === plan.publishedRevision;
  publish.dataset.publish = 'true';
  actions.append(publish, button('Open PLAN.md', () => send('plan', { projectId: project })));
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
        .map(([field, name]) => `${name} ${usage[field].toLocaleString()}`);
      item.append(node('div', 'subtle', [`${total.toLocaleString()} tokens`, ...breakdown].join(' · ')));
      if (usage?.partial || breakdown.length < fields.length) {
        item.append(node('div', 'subtle', 'Partial usage. Some token or turn details are unavailable.'));
      }
    }
    for (const cost of usage?.costs || []) {
      const amount = (cost.amountMicros / 1_000_000).toLocaleString(undefined, { maximumFractionDigits: 6 });
      item.append(node('div', 'subtle', `${cost.estimated ? 'Estimated cost' : 'Reported cost'} ${amount} ${cost.unit}`));
    }
    if (total !== undefined && !usage?.costs?.length) item.append(node('div', 'subtle', 'Cost unavailable.'));
    list.append(item);
  }
  section.append(list);
  return section;
}

function renderDetails(task, run, details) {
  if (!task) return;
  const attempts = runsByTask.get(task.key) || [];
  const raw = JSON.stringify([task, run, details, attempts]);
  if (overlay === 'details' && raw === lastDetails) return;
  const draft = new Map(Array.from(drawer.querySelectorAll('[data-draft]')).map(input => [input.dataset.draft, input.value]));
  const focus = document.activeElement?.dataset?.draft;
  const scroll = drawer.querySelector('.drawer-body')?.scrollTop || 0;
  lastDetails = raw;
  const body = showDrawer(task.spec.title, 'details', `${task.spec.id} · ${statusName(task.status)}`);
  if (task.reason) body.append(node('p', 'review-reason', task.reason));
  if (run?.revision && task.revision !== run.revision) body.append(node('p', 'subtle', 'This run uses the task definition from the earlier published revision.'));
  if (task.status === 'done') {
    if (task.integration) body.append(node('p', 'subtle', `Integrated at ${task.integration.slice(0, 12)}`));
    if (task.deliverable) body.append(node('p', 'subtle', task.deliverable));
  }
  if (attempts.length || task.status === 'done') body.append(usageDetails(attempts));
  const spec = run?.spec || task.spec;
  if (spec.description) body.append(node('p', 'preserve', spec.description));
  if (spec.acceptance?.length) {
    const criteria = node('ul', 'criteria');
    for (const text of spec.acceptance) criteria.append(node('li', '', text));
    body.append(node('h3', '', 'Acceptance criteria'), criteria);
  }
  const actions = node('div', 'actions detail-actions');
  if (run?.sessionId || task.reviewKind === 'trust') actions.append(button(task.reviewKind === 'trust' ? 'Open Claude Code to Trust Worktree' : 'Open Session', () => send('session', { taskKey: task.key }), 'primary'));
  if (details?.session?.launcher === 'codex-vscode' && !['active', 'waiting'].includes(details.session.status)) {
    actions.append(button('Open in Terminal', () => send('session', { taskKey: task.key, terminal: true })));
  }
  if (run?.worktree) actions.append(button('View Changes', () => send('changes', { taskKey: task.key })), button('Open Worktree', () => send('worktree', { taskKey: task.key })));
  if (task.reviewKind === 'trust' || (task.status === 'todo' && run?.phase === 'setup')) actions.append(button('Retry Task', () => send('retry', { taskKey: task.key })));
  if (task.status === 'review' && ['final', 'interrupted'].includes(task.reviewKind)) actions.append(button('Accept & Mark Done', () => send('accept', { taskKey: task.key }), 'primary'));
  if (task.status === 'todo' && task.published && !run) actions.append(button('Record Completed Work', () => send('recordCompleted', { taskKey: task.key })));
  if (task.source === 'imported') {
    actions.append(button('Rename Card', () => send('rename', { taskKey: task.key })));
    if (task.status !== 'done') actions.append(button('Link to Plan Task', () => send('link', { taskKey: task.key })));
  }
  if (actions.children.length) body.append(actions);
  if (details?.requests?.length) {
    body.append(node('h3', '', 'Pending requests'));
    for (const request of details.requests) body.append(requestBlock(task, request));
  } else if (details?.session?.owned && details.session.agent === 'codex' && task.status === 'review' && details.session.status !== 'active') {
    const form = node('form', 'reply');
    const input = node('textarea');
    input.placeholder = 'Reply in this Codex session'; input.required = true; input.dataset.draft = `${task.key}/reply`;
    input.setAttribute('aria-label', 'Reply in this Codex session');
    form.append(input, node('button', 'primary', 'Send Reply'));
    form.addEventListener('submit', event => {
      event.preventDefault();
      if (input.value.trim()) send('reply', { taskKey: task.key, reply: { text: input.value.trim() } });
    });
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
    if (input.dataset.draft === focus) input.focus({ preventScroll: true });
  }
  body.scrollTop = scroll;
}

function requestBlock(task, request) {
  const block = node('div', 'request');
  block.append(node('p', 'preserve', request.text));
  if (request.type === 'approval') {
    const actions = node('div', 'actions');
    const labels = { accept: 'Approve Once', decline: 'Decline', cancel: 'Cancel' };
    for (const decision of request.decisions || Object.keys(labels)) {
      if (Object.hasOwn(labels, decision)) {
        actions.append(button(labels[decision], () => send('reply', { taskKey: task.key, reply: { requestId: request.id, decision } }), decision === 'accept' ? 'primary' : ''));
      }
    }
    block.append(actions);
  } else if (request.type === 'question') {
    const form = node('form', 'reply');
    const fields = new Map();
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
    form.addEventListener('submit', event => {
      event.preventDefault();
      const answers = Object.fromEntries([...fields].map(([id, field]) => [id, [field.value]]));
      send('reply', { taskKey: task.key, reply: { requestId: request.id, answers } });
    });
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
        if (!state.tasks[run.taskKey] || (!run.sessionId && !run.tokensUsed)) continue;
        if (!runsByTask.has(run.taskKey)) runsByTask.set(run.taskKey, []);
        runsByTask.get(run.taskKey).push(run);
      }
      for (const attempts of runsByTask.values()) attempts.sort((a, b) => a.created - b.created || a.id.localeCompare(b.id));
      renderBoard();
      break;
    case 'offline': renderOffline(); break;
    case 'preview': renderPreview(msg.projectId, msg.plan, msg.projectName); break;
    case 'details':
      if (msg.open) detailKey = msg.key;
      if (msg.open || (overlay === 'details' && detailKey === msg.key)) renderDetails(msg.task, msg.run, msg.details);
      break;
    case 'notice': showNotice(msg.message, false); break;
    case 'error':
      showNotice(msg.message, true);
      if (overlay === 'preview') {
        const publish = drawer.querySelector('[data-publish]');
        if (publish) publish.disabled = false;
      }
      break;
  }
});
window.addEventListener('keydown', event => { if (event.key === 'Escape' && !drawer.hidden) closeDrawer(); });
vscode.setState({ projectId, collapsed: [...collapsed] });
root.append(node('p', 'loading', 'Connecting to the local runner…'));
send('ready');
