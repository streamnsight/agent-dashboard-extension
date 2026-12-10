// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

'use strict';

const vscode = require('vscode');
const fs = require('node:fs/promises');
const path = require('node:path');
const crypto = require('node:crypto');
const { Runner } = require('./runner');
const { codexBundle } = require('./runner-platform');
const { Sessions } = require('./sessions');
const { CodexChatIntake } = require('./chat-intake');

const panelType = 'agentDashboard.board';
const planningGuideScheme = 'agent-dashboard-planning';
const reviewedPatchScheme = 'agent-dashboard-review';
const reviewSetting = 'agentDashboard.requireReviewOfFinishedWork';
const agentLimitSetting = 'agentDashboard.maximumConcurrentProjectAgents';
const projectPreferenceSettings = [reviewSetting, agentLimitSetting];
const taskSessionReloadKeys = { 'worker-session': 'workerSessionReload', 'review-session': 'reviewSessionReload' };
const windowOpenKinds = ['project-settings', 'planning', 'board', 'claude-session', ...Object.keys(taskSessionReloadKeys)];
const projectSettingsSearch = setting => ({ query: `@id:${setting}` });
const agents = [{ label: 'Codex', id: 'codex' }, { label: 'Claude Code', id: 'claude' }];

function activate(context) {
  const controller = new Dashboard(context);
  const commands = {
    openBoard: () => controller.open(),
    openGlobalBoard: () => controller.open(''),
    openMaster: () => controller.openMaster(),
    startRunner: () => controller.start(),
    stopRunner: () => controller.stop(),
    newProject: () => controller.newProject(),
    adoptProject: () => controller.adoptProject(),
    checkPlan: () => controller.checkPlan(),
    publishPlan: () => controller.checkPlan(),
    globalPlan: () => controller.openFile(path.join(controller.runner.dataDir, 'GLOBAL_PLAN.md')),
    discoverySetup: () => controller.discoverySetup(),
    chatIntakeSetup: () => controller.configureChatIntake(),
    codexSidebar: () => controller.configureCodexSidebar(),
    planningInstructions: () => controller.showPlanningInstructions()
  };
  for (const [name, action] of Object.entries(commands)) {
    context.subscriptions.push(vscode.commands.registerCommand(`agentDashboard.${name}`, () => controller.guard(action)));
  }
  context.subscriptions.push(vscode.window.registerUriHandler({
    handleUri: uri => controller.guard(() => controller.adoptFromChat(uri))
  }));
  const launcher = vscode.window.createTreeView('agentDashboard.launcher', {
    treeDataProvider: { getChildren: () => [], getTreeItem: item => item }
  });
  const openFromActivityBar = () => controller.guard(async () => {
    await vscode.commands.executeCommand('workbench.view.explorer');
    return controller.open();
  });
  context.subscriptions.push(launcher, launcher.onDidChangeVisibility(event => {
    if (event.visible) void openFromActivityBar();
  }));
  if (launcher.visible) void openFromActivityBar();
  context.subscriptions.push(vscode.window.registerWebviewPanelSerializer(panelType, {
    deserializeWebviewPanel: (panel, state) => controller.bind(panel, typeof state?.projectId === 'string' ? state.projectId : '')
  }));
  context.subscriptions.push(vscode.workspace.registerTextDocumentContentProvider('agent-dashboard-base', {
    provideTextDocumentContent: uri => {
      const options = JSON.parse(uri.query);
      return options.empty ? '' : controller.runner.call('originalFile', { taskKey: options.taskKey, path: options.path });
    }
  }));
  context.subscriptions.push(vscode.workspace.registerTextDocumentContentProvider(planningGuideScheme, {
    provideTextDocumentContent: uri => controller.planningInstructions(uri.query)
  }));
  context.subscriptions.push(vscode.workspace.registerTextDocumentContentProvider(reviewedPatchScheme, {
    provideTextDocumentContent: uri => controller.runner.call('reviewedPatch', JSON.parse(uri.query))
  }));
  context.subscriptions.push(vscode.workspace.onDidSaveTextDocument(document => controller.planSaved(document)));
  context.subscriptions.push(vscode.workspace.onDidChangeWorkspaceFolders(() => controller.guard(() => controller.resumeNewProject())));
  context.subscriptions.push(vscode.window.onDidChangeWindowState(state => {
    if (state.focused) void controller.guard(() => controller.resumeWindowOpens());
  }));
  controller.watchProjectPreferences();
  void controller.connectRunner();
  void controller.guard(() => controller.watchWindowOpens());
  if (controller.isMaster()) void controller.guard(async () => {
    await controller.open('');
    await controller.resumeNewProject();
  });
  if (context.extensionMode === vscode.ExtensionMode.Test) return controller;
}

class Dashboard {
  constructor(context) {
    this.context = context;
    this.panels = new Map();
    this.sessions = new Sessions(context);
    this.runner = new Runner(context.extensionPath, () => {
      const config = vscode.workspace.getConfiguration('agentDashboard');
      return { codex: config.get('codexExecutable'), claude: config.get('claudeExecutable') };
    }, context.extension.packageJSON.version);
    this.chatIntake = new CodexChatIntake(context.extensionPath, this.runner.dataDir);
  }

  async guard(work) {
    try { return await work(); } catch (error) { void vscode.window.showErrorMessage(`Agent Dashboard: ${error.message}`); }
  }

  isMaster() {
    const current = vscode.workspace.workspaceFile;
    if (current?.scheme !== 'file') return false;
    const expected = path.join(this.runner.dataDir, 'Dashboard.code-workspace');
    return path.relative(current.fsPath, expected) === '' || current.fsPath.replace(/^\/private\/tmp\//, '/tmp/') === expected.replace(/^\/private\/tmp\//, '/tmp/');
  }

  async defaultScope() {
    if (this.isMaster() || vscode.workspace.workspaceFolders?.length !== 1) return '';
    const folder = vscode.workspace.workspaceFolders[0].uri;
    if (folder.scheme !== 'file' || !(await this.runner.health())) return '';
    const project = await this.runner.call('resolveProject', { path: folder.fsPath });
    return project?.id || '';
  }

  async open(scope) {
    const projectId = scope ?? await this.defaultScope();
    const known = this.panels.get(projectId);
    if (known) {
      known.panel.reveal(vscode.ViewColumn.One);
      return known;
    }
    const panel = vscode.window.createWebviewPanel(panelType, projectId ? 'Project Board' : 'Global Board', vscode.ViewColumn.One, this.webviewOptions());
    return this.bind(panel, projectId);
  }

  async openMaster() {
    const file = await this.runner.workspaceFile();
    if (this.isMaster()) return this.open('');
    return vscode.commands.executeCommand('vscode.openFolder', vscode.Uri.file(file), { forceNewWindow: true });
  }

  webviewOptions() {
    return { enableScripts: true, localResourceRoots: [vscode.Uri.joinPath(this.context.extensionUri, 'media')] };
  }

  bind(panel, projectId) {
    panel.webview.options = this.webviewOptions();
    const connection = { panel, projectId, state: null, preview: null, detail: null, disposed: false };
    this.panels.set(projectId, connection);
    const receive = panel.webview.onDidReceiveMessage(message => {
      void this.onMessage(connection, message).catch(error => this.post(connection, { type: 'error', message: error.message }));
    });
    const visible = panel.onDidChangeViewState(event => {
      if (event.webviewPanel.visible) void this.refresh(connection);
      else connection.ready = false;
    });
    const refresh = setInterval(() => {
      if (panel.visible) void this.refresh(connection);
    }, 1800);
    panel.onDidDispose(() => {
      clearInterval(refresh);
      receive.dispose();
      visible.dispose();
      if (this.panels.get(projectId) === connection) this.panels.delete(projectId);
      connection.disposed = true;
    });
    const nonce = crypto.randomBytes(20).toString('hex');
    const asset = name => panel.webview.asWebviewUri(vscode.Uri.joinPath(this.context.extensionUri, 'media', name));
    panel.webview.html = `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src ${panel.webview.cspSource}; script-src 'nonce-${nonce}';">
  <link rel="stylesheet" href="${asset('board.css')}">
  <title>Agent Dashboard</title>
</head>
<body data-project-id="${/^[a-f0-9]{20}$/.test(projectId) ? projectId : ''}">
  <main id="board" aria-label="Agent Dashboard"></main>
  <div id="notice" role="status" aria-live="polite"></div>
  <div id="drawer" hidden></div>
  <script nonce="${nonce}" src="${asset('board.js')}"></script>
</body>
</html>`;
    return connection;
  }

  post(connection, message) {
    if (!connection.disposed) return connection.panel.webview.postMessage(message);
  }

  async refresh(connection) {
    if (connection.fetching || connection.disposed) return;
    connection.fetching = true;
    const pendingDetail = connection.pendingDetail;
    try {
      const state = await this.runner.call('board', { projectId: connection.projectId }, 3000);
      connection.state = state;
      const resolved = state.projects[connection.projectId];
      connection.panel.title = resolved ? `${resolved.name} Board` : 'Global Board';
      const serialized = JSON.stringify(state);
      if (connection.lastState !== serialized) {
        connection.lastState = serialized;
        await this.post(connection, { type: 'board', state });
      }
      const preview = connection.preview;
      const saved = state.plans?.[preview?.projectId];
      if (preview?.plan && saved?.revision && (saved.revision !== preview.plan.revision ||
          saved.publishedRevision !== preview.plan.publishedRevision || saved.changeCount !== preview.plan.changes.length)) {
        await this.updatePreview(connection, preview).catch(() => {});
      }
      // A revealed webview can still be loading. Open the requested drawer after it receives the scoped board.
      if (pendingDetail && connection.pendingDetail === pendingDetail && connection.ready && connection.panel.visible) {
        connection.pendingDetail = null;
        if (state.tasks[pendingDetail]?.projectId === connection.projectId) {
          void this.showDetails(connection, pendingDetail).catch(error =>
            this.post(connection, { type: 'error', message: error.message }));
        } else {
          await this.post(connection, { type: 'error', message: 'That task is no longer on this Project Board.' });
        }
      } else if (connection.detail) void this.showDetails(connection, connection.detail.key, false).catch(() => {});
    } catch {
      connection.state = null;
      if (connection.lastState !== 'offline') {
        connection.lastState = 'offline';
        await this.post(connection, { type: 'offline' });
      }
    } finally {
      connection.fetching = false;
    }
  }

  async start() {
    return this.connectRunner(true);
  }

  async connectRunner(start = false) {
    try {
      const runtime = start
        ? await vscode.window.withProgress({ location: vscode.ProgressLocation.Window, title: 'Starting Agent Dashboard runner' }, () => this.runner.start())
        : await this.runner.reconnect();
      if (runtime) await this.syncProjectPreferences();
      return runtime;
    } catch (error) {
      const active = await this.runner.health();
      const pid = active?.pid ? ` (PID ${active.pid})` : '';
      const state = active ? `Runner ${active.version}${pid} is responding.` : 'No runner is responding.';
      void vscode.window.showErrorMessage(`Agent Dashboard: ${state} ${error.message}`, 'Retry').then(choice => {
        if (choice) void this.start();
      });
    } finally {
      this.refreshAll();
    }
  }

  async stop() {
    await this.runner.stop();
  }

  refreshAll() {
    for (const connection of this.panels.values()) void this.refresh(connection);
  }

  async requireRunner() {
    const active = await this.runner.health();
    if (active) return active;
    const choice = await vscode.window.showInformationMessage('Start the local Agent Dashboard runner?', 'Start Runner');
    return choice ? this.start() : null;
  }

  async newProject() {
    if (!await this.requireRunner()) return;
    const location = await vscode.window.showQuickPick([
      { label: 'Use an existing folder', existing: true }, { label: 'Create a project folder', existing: false }
    ], { title: 'New Project Plan' });
    if (!location) return;
    let directory = await this.chooseFolder(location.existing ? 'Select Project Folder' : 'Select Parent Folder');
    if (!directory) return;
    if (!location.existing) {
      const name = await vscode.window.showInputBox({ title: 'Project folder name', validateInput: value => {
        if (!value.trim() || ['.', '..'].includes(value.trim()) || /[/\u0000]/.test(value)) return 'Enter one folder name.';
      } });
      if (!name) return;
      directory = path.join(directory, name.trim());
    }
    const agent = await vscode.window.showQuickPick(agents, { title: 'Planning agent' });
    if (!agent) return;
    if (!location.existing) await fs.mkdir(directory);
    const project = await this.runner.call('register', { path: directory, agent: agent.id });
    return this.showEnrolledProject({ project, agent: agent.id });
  }

  async adoptFromChat(uri) {
    if (uri.path !== '/adopt') return;
    const query = new URLSearchParams(uri.query);
    const encoded = query.get('folder');
    const preferredSession = query.get('session');
    const folder = encoded && /^[\w-]+$/.test(encoded) ? Buffer.from(encoded, 'base64url').toString('utf8') : '';
    if (!path.isAbsolute(folder) || folder.includes('\0')) throw new Error('The chat did not provide a valid project folder.');
    return this.adoptProject({ folder, preferredSession });
  }

  async adoptProject({ folder, preferredSession } = {}) {
    if (!await this.requireRunner()) return;
    const fromChat = Boolean(folder);
    folder ||= await this.chooseFolder('Select Project Folder');
    if (!folder) return;
    const directory = await fs.realpath(folder);
    const registered = await this.runner.call('resolveProject', { path: directory });
    if (registered?.path === directory && registered.completed) {
      const project = await this.runner.call('restoreProject', { projectId: registered.id });
      await this.refresh(await this.open(''));
      return project;
    }
    const selection = await this.choosePlanning(registered?.path === directory ? registered : { path: directory }, {
      confirm: true, title: `Confirm a planning chat for ${fromChat ? directory : path.basename(directory)}`, preferredSession
    });
    if (!selection) return;
    const project = await this.runner.call('register', { path: directory, agent: selection.agent });
    const instructions = await this.planningInstructions(project.path);
    await this.runner.call('planning', { ...selection, projectId: project.id, instructions });
    return this.showEnrolledProject({ project, adopting: true });
  }

  async chooseFolder(openLabel) {
    const [folder] = (await vscode.window.showOpenDialog({
      canSelectFolders: true, canSelectFiles: false, canSelectMany: false, openLabel
    })) || [];
    return folder?.scheme === 'file' ? folder.fsPath : undefined;
  }

  async showEnrolledProject(pending) {
    const { project } = pending;
    this.syncedProjectPreferences = undefined;
    await this.syncProjectPreferences();
    const board = this.panels.get('');
    // Revealing the active board again can move focus from the enrollment picker to its webview.
    const connection = board?.panel.active ? board : await this.open('');
    await this.refresh(connection);
    if (this.isMaster() && !vscode.workspace.workspaceFolders?.some(folder => folder.uri.fsPath === project.path)) {
      const explorer = await vscode.window.showQuickPick([
        { label: 'Show on Board', add: false }, { label: 'Show on Board and Add to Master Explorer', add: true }
      ], { title: 'Project folder in the master workspace' });
      if (explorer?.add) {
        const start = vscode.workspace.workspaceFolders?.length || 0;
        await this.context.workspaceState.update('pendingProjectPlan', pending);
        if (vscode.workspace.updateWorkspaceFolders(start, 0, { uri: vscode.Uri.file(project.path), name: project.name })) return project;
        await this.context.workspaceState.update('pendingProjectPlan', undefined);
      }
    }
    await this.openEnrolledPlan(pending);
    return project;
  }

  async resumeNewProject() {
    const pending = this.context.workspaceState.get('pendingProjectPlan');
    if (!pending || !this.isMaster() || this.resumingProject) return;
    this.resumingProject = true;
    try {
      if (await this.runner.health()) {
        await this.context.workspaceState.update('pendingProjectPlan', undefined);
        await this.openEnrolledPlan(pending);
      }
    } finally {
      this.resumingProject = false;
    }
  }

  async openEnrolledPlan({ project, agent, adopting }) {
    if (adopting) {
      const connection = await this.open('');
      const plan = await this.runner.call('preview', { projectId: project.id });
      if (!plan.needsReview) return this.preview(connection, project.id, plan);
      return;
    }
    project = await this.resolveRegisteredProject(project.path, project.id);
    const selection = await this.choosePlanning(project, { agent });
    if (selection) await this.openPlanning(project, selection, { showPlan: true });
  }

  async openFile(filename, options) {
    const document = await vscode.workspace.openTextDocument(vscode.Uri.file(filename));
    return vscode.window.showTextDocument(document, { viewColumn: vscode.ViewColumn.One, ...options });
  }

  async openProjectPlan(project, edit) {
    const filename = path.join(project.path, 'PLAN.md');
    try {
      await fs.access(filename);
    } catch (error) {
      if (error.code !== 'ENOENT') throw error;
      throw new Error(`No PLAN.md found for ${project.name}.`);
    }
    if (edit) return this.openFile(filename);
    return vscode.commands.executeCommand('markdown.showPreview', vscode.Uri.file(filename));
  }

  async openFolder(filename) {
    await fs.access(filename);
    return vscode.commands.executeCommand('vscode.openFolder', vscode.Uri.file(filename), { forceNewWindow: true });
  }

  async chooseProject() {
    const runtime = await this.requireRunner();
    if (!runtime) return null;
    const scope = await this.defaultScope();
    const state = await this.runner.call('board', { projectId: scope });
    if (state.projects[scope]) return state.projects[scope];
    const items = Object.values(state.projects).map(project => ({ label: project.name, description: project.path, project }));
    if (!items.length) throw new Error('Register a project with New Project Plan or Adopt Existing Project.');
    return (await vscode.window.showQuickPick(items, { title: 'Select a project' }))?.project;
  }

  async checkPlan() {
    const project = await this.chooseProject();
    if (!project) return;
    const connection = await this.open(await this.defaultScope());
    return this.preview(connection, project.id);
  }

  async preview(connection, projectId, loaded) {
    const previous = connection.preview;
    const preview = { projectId, drawerId: crypto.randomUUID() };
    connection.preview = preview;
    connection.detail = null;
    try {
      return await this.updatePreview(connection, preview, loaded);
    } catch (error) {
      if (connection.preview === preview) connection.preview = previous?.plan ? previous : null;
      throw error;
    }
  }

  async updatePreview(connection, preview, loaded) {
    const { projectId, drawerId } = preview;
    const request = loaded ?? this.runner.call('preview', { projectId });
    preview.request = request;
    const plan = await request;
    if (connection.preview === preview && preview.request === request) {
      preview.plan = plan;
      await this.post(connection, { type: 'preview', drawerId, projectId, plan, projectName: connection.state?.projects[projectId]?.name });
    }
    return plan;
  }

  planSaved(document) {
    if (document.uri.scheme === 'file' && path.basename(document.uri.fsPath) === 'PLAN.md') this.refreshAll();
  }

  async planning(project) {
    try {
      if (!await this.runner.health()) throw new Error('Start the runner and retry.');
      project = await this.resolveRegisteredProject(project.path, project.id);
      const selection = await this.choosePlanning(project);
      if (selection) return this.openPlanning(project, selection);
    } catch (error) {
      return this.planningLaunchError(error.message, () => this.planning(project));
    }
  }

  async choosePlanning(project, { confirm, title = `Choose a planning chat for ${project.name}`, agent, preferredSession, unavailableSession } = {}) {
    if (!confirm && project.planningSession) return {};
    if (!confirm && !agent && project.pendingCodexPlanning) return { agent: 'codex' };
    const sessions = await this.runner.call('planningChoices', { projectId: project.id, path: project.path }) || [];
    if (!confirm && !sessions.length) return { agent };
    const isPinned = session => session.agent === project.planningAgent && session.id === project.planningSession;
    const items = sessions.filter(session => !isPinned(session)).map(session => ({
      label: session.title || session.id, description: agents.find(item => item.id === session.agent).label,
      detail: `${session.cwd} · ${session.id}`,
      selection: { agent: session.agent, sessionId: session.id }
    }));
    const originating = items.findIndex(item => item.selection.agent === 'codex' && item.selection.sessionId === preferredSession);
    if (originating >= 0) {
      const [item] = items.splice(originating, 1);
      item.description = 'Originating Codex chat';
      items.unshift(item);
    }
    if (project.planningSession && !(project.planningAgent === 'codex' && project.planningSession === unavailableSession)) {
      const pinned = sessions.find(isPinned);
      items.unshift({ label: 'Use the pinned planning chat', description: pinned?.title,
        detail: `${pinned?.cwd || project.path} · ${project.planningSession}`,
        selection: { agent: project.planningAgent } });
    }
    items.push({ label: 'Start a new planning chat', newChat: true });
    const item = await vscode.window.showQuickPick(items, { title, matchOnDetail: true });
    if (!item?.newChat) return item?.selection;
    agent ||= (await vscode.window.showQuickPick(agents, { title: 'Planning agent' }))?.id;
    if (agent) return { agent, replace: Boolean(project.planningSession) };
  }

  async projectWindowRoot() {
    if (this.isMaster() || vscode.workspace.workspaceFolders?.length !== 1) return;
    const root = vscode.workspace.workspaceFolders[0].uri;
    if (root.scheme === 'file') return fs.realpath(root.fsPath).catch(() => undefined);
  }

  async openProjectBoard(project, taskKey) {
    if (!vscode.workspace.workspaceFile && await this.projectWindowRoot() === project.path) {
      return this.showProjectBoard(await this.resolveRegisteredProject(project.path, project.id), taskKey);
    }
    return this.openProjectFolder(project, 'board', taskKey ? { taskKey } : undefined);
  }

  async showProjectBoard(project, taskKey) {
    const board = await this.open(project.id);
    if (taskKey) {
      board.pendingDetail = taskKey;
      await this.refresh(board);
      return board;
    }
    const terminal = this.prefersCodexTerminal();
    if (project.planningAgent === 'codex' && project.planningSession && (terminal || vscode.extensions.getExtension('openai.chatgpt'))) {
      const runtime = await this.runner.health();
      if (!runtime) return board;
      const session = await this.runner.call('codexPlanningSession', { projectId: project.id, sessionId: project.planningSession });
      if (session?.id === project.planningSession) {
        await this.sessions.open(session, runtime, { planning: true, terminal, sidebar: !terminal, projectPath: project.path }).catch(() => {});
      }
    }
    return board;
  }

  async openPlanning(project, selection, { showPlan, draftRequest } = {}) {
    const pinnedCodex = project.planningAgent === 'codex' && !selection.sessionId && !selection.replace ? project.planningSession : undefined;
    const request = { projectId: project.id, pinnedCodex, selection, showPlan, draftRequest };
    return this.routePlanning(project, request);
  }

  async routePlanning(project, request) {
    if (await this.projectWindowRoot() === project.path) {
      return this.showPlanning(project, request);
    }
    try {
      const { agent = project.planningAgent, sessionId, replace } = request.selection;
      const id = sessionId || (!replace && project.planningSession);
      if (agent === 'claude' && id) {
        const { sessions } = await this.runner.call('board');
        if (sessions[`claude:${id}`]?.launcher === 'claude-vscode') return this.showPlanning(project, request);
      }
      await this.openProjectFolder(project, 'planning', request);
    } catch (error) {
      return this.planningLaunchError(error.message, () => this.routePlanning(project, request));
    }
  }

  async openProjectFolder(project, kind, request) {
    // VS Code focuses an existing folder window or opens it in a new extension host.
    await this.runner.queueWindowOpen(kind, project.path, { ...request, projectId: project.id });
    return this.openFolder(project.path);
  }

  async watchWindowOpens() {
    const root = await this.projectWindowRoot();
    if (!root) return;
    if (!vscode.workspace.workspaceFile) {
      for (const kind of windowOpenKinds) {
        const request = this.runner.windowRequestPath(kind, root);
        const directory = path.dirname(request);
        // The project window can open before the first request creates this directory.
        await fs.mkdir(directory, { recursive: true, mode: 0o700 });
        const watcher = vscode.workspace.createFileSystemWatcher(
          new vscode.RelativePattern(directory, path.basename(request)), false, false, true);
        const resume = () => void this.guard(() => this.resumeWindowOpens());
        this.context.subscriptions.push(watcher, watcher.onDidCreate(resume), watcher.onDidChange(resume));
      }
    }
    const planning = this.context.workspaceState.get('planningReload');
    if (planning) {
      await this.context.workspaceState.update('planningReload', undefined);
      if (planning.path === root) await this.showPlanning({ path: root }, planning.request);
    }
    for (const [kind, key] of Object.entries(taskSessionReloadKeys)) {
      const pending = this.context.workspaceState.get(key);
      if (!pending) continue;
      await this.context.workspaceState.update(key, undefined);
      if (pending.path === root) await this.showTaskCodexSession(kind, root, pending.request);
    }
    await this.resumeWindowOpens();
  }

  async resumeWindowOpens() {
    if (vscode.workspace.workspaceFile) return;
    const root = await this.projectWindowRoot();
    if (!root) return;
    for (const kind of windowOpenKinds) {
      await this.guard(() => this.resumeWindowOpen(kind, root));
    }
  }

  async resumeWindowOpen(kind, root) {
    const request = await this.runner.takeWindowOpen(kind, root);
    if (!request) return;
    if (kind === 'project-settings') {
      if (!projectPreferenceSettings.includes(request.setting)) return;
      await this.resolveRegisteredProject(root, request.projectId);
      return vscode.commands.executeCommand('workbench.action.openWorkspaceSettings', projectSettingsSearch(request.setting));
    }
    if (kind === 'board') {
      const project = await this.resolveRegisteredProject(root, request.projectId);
      return this.showProjectBoard(project, request.taskKey);
    }
    if (Object.hasOwn(taskSessionReloadKeys, kind)) return this.showTaskCodexSession(kind, root, request, true);
    if (kind === 'claude-session') return this.resumeClaudeSession(root, request);
    await this.showPlanning({ path: root }, request);
  }

  watchProjectPreferences() {
    const sync = () => void this.syncProjectPreferences();
    const reconnect = setInterval(sync, 4000);
    this.context.subscriptions.push({ dispose: () => clearInterval(reconnect) },
      vscode.workspace.onDidChangeConfiguration(event => {
        if (event.affectsConfiguration(reviewSetting) || event.affectsConfiguration(agentLimitSetting)) sync();
      }),
      vscode.workspace.onDidChangeWorkspaceFolders(sync));
    sync();
  }

  syncProjectPreferences() {
    this.projectPreferencesPending = true;
    return this.projectPreferencesSync ??= this.flushProjectPreferences();
  }

  async flushProjectPreferences() {
    try {
      // Configuration can change while health checks and previous writes are in flight.
      while (this.projectPreferencesPending) {
        this.projectPreferencesPending = false;
        try {
          await this.syncCurrentProjectPreferences();
        } catch {
          this.syncedProjectPreferences = undefined;
        }
      }
    } finally {
      this.projectPreferencesSync = undefined;
    }
  }

  async syncCurrentProjectPreferences() {
    const runtime = await this.runner.health();
    if (!runtime) {
      this.syncedProjectPreferences = undefined;
      return;
    }
    const config = vscode.workspace.getConfiguration();
    const review = config.inspect(reviewSetting);
    const agentLimit = config.inspect(agentLimitSetting);
    // VS Code exposes invalid JSON setting values to extensions as well as flagging them in the editor.
    const validReview = value => typeof value === 'boolean' ? value : null;
    const validLimit = value => Number.isSafeInteger(value) && value >= 0 ? value : null;
    const reviewWorkspace = vscode.workspace.workspaceFile?.toString() || '';
    const reviewFolders = await Promise.all((vscode.workspace.workspaceFolders || []).filter(folder => folder.uri.scheme === 'file').map(async folder => {
      const scoped = vscode.workspace.getConfiguration(undefined, folder.uri);
      const review = scoped.inspect(reviewSetting);
      const limit = scoped.inspect(agentLimitSetting);
      const directory = await fs.realpath(folder.uri.fsPath).catch(() => folder.uri.fsPath);
      return { path: directory, folder: validReview(reviewWorkspace ? review.workspaceFolderValue : review.workspaceValue),
        workspace: reviewWorkspace ? validReview(review.workspaceValue) : null,
        agentLimitFolder: validLimit(reviewWorkspace ? limit.workspaceFolderValue : limit.workspaceValue),
        agentLimitWorkspace: reviewWorkspace ? validLimit(limit.workspaceValue) : null };
    }));
    const preferences = { reviewDefault: validReview(review.globalValue) ?? review.defaultValue, reviewWorkspace, reviewFolders,
      projectAgentLimitDefault: validLimit(agentLimit.globalValue) ?? agentLimit.defaultValue };
    if (this.projectPreferencesPending) return;
    const signature = JSON.stringify([runtime.pid, runtime.version, preferences]);
    if (signature !== this.syncedProjectPreferences) {
      await this.runner.call('reviewPolicy', preferences, 4000);
      this.syncedProjectPreferences = signature;
    }
  }

  async openProjectPreference(project, setting) {
    const search = projectSettingsSearch(setting);
    for (const folder of vscode.workspace.workspaceFolders || []) {
      if (folder.uri.scheme !== 'file' || await fs.realpath(folder.uri.fsPath).catch(() => folder.uri.fsPath) !== project.path) continue;
      if (!vscode.workspace.workspaceFile) return vscode.commands.executeCommand('workbench.action.openWorkspaceSettings', search);
      // The native folder command selects a resource and keeps the Settings search in the same editor.
      await vscode.commands.executeCommand('workbench.action.openSettings2', search);
      return vscode.commands.executeCommand('_workbench.action.openFolderSettings', folder.uri);
    }
    return this.openProjectFolder(project, 'project-settings', { setting });
  }

  async resolveRegisteredProject(directory, id) {
    const project = await this.runner.call('resolveProject', { path: directory });
    if (project?.id !== id || project.path !== directory) throw new Error('The registered project folder is unavailable.');
    return project;
  }

  async showPlanning(project, request, terminal = false) {
    const { selection, showPlan, draftRequest, pinnedCodex } = request;
    const retry = () => this.showPlanning(project, request, terminal);
    try {
      const runtime = await this.runner.health();
      if (!runtime) throw new Error('Start the runner and retry.');
      project = await this.resolveRegisteredProject(project.path, request.projectId);
      if (draftRequest) this.requireSavedPlan(project);
      const instructions = await this.planningInstructions(project.path);
      request.session ??= pinnedCodex ? { agent: 'codex', id: pinnedCodex } :
        await this.runner.call('planning', { ...selection, projectId: project.id, instructions });
      let session = request.session;
      if (session.agent === 'codex') {
        session = await this.runner.call('codexPlanningSession', { projectId: project.id, sessionId: session.id });
        if (session?.id !== request.session.id) {
          return this.planningLaunchError(`The pinned Codex chat ${request.session.id} is unavailable.`, retry, async () => {
            const current = await this.resolveRegisteredProject(project.path, project.id);
            const choice = await this.choosePlanning(current, { confirm: true, unavailableSession: request.session.id });
            if (choice) await this.openPlanning(current, choice, { showPlan, draftRequest });
          });
        }
      }
      if (showPlan) await this.openFile(path.join(project.path, 'PLAN.md'), { preview: false });
      if (showPlan || session.id !== project.planningSession || selection.sessionId) await this.showPlanningInstructions(project);
      if (draftRequest) await vscode.env.clipboard.writeText(`${draftRequest}\n\n${instructions}`);
      const options = { planning: true, terminal, projectPath: project.path, planningInstructions: instructions };
      const opened = session.agent === 'codex' ? await this.openCodexSession(session, runtime, {
        ...options, label: 'Planning Chat',
        retry: (terminalChoice = terminal) => this.showPlanning(project, request, terminalChoice),
        save: () => this.context.workspaceState.update('planningReload', { path: project.path, request }),
        onLaunchFailure: reason => this.guard(() => this.planningLaunchError(reason, retry))
      }) : await this.openClaudeSession(session, runtime, { ...options, planningProjectId: project.id, draft: Boolean(draftRequest) });
      if (opened !== undefined) this.planningOpened(session, opened, draftRequest);
    } catch (error) {
      return this.planningLaunchError(error.message, retry);
    }
  }

  prefersCodexTerminal() {
    return vscode.workspace.getConfiguration('agentDashboard').inspect('openCodexSessionsIn')?.globalValue === 'terminal';
  }

  async openCodexSession(session, runtime, { label, terminal, retry, save, ...options }) {
    if (terminal || this.prefersCodexTerminal()) return this.sessions.open(session, runtime, { ...options, terminal: true });
    const openTerminal = this.sessions.canOpenCodexTerminal(session, options) ? () => retry(true) : undefined;
    try {
      if (session.owned && !vscode.extensions.getExtension('openai.chatgpt')) {
        throw new Error('The Codex extension is unavailable in this window.');
      }
      if (await this.sessions.open(session, runtime, { ...options, sidebar: true })) return true;
      if (!session.owned && !openTerminal) return false;
      if (session.owned && codexBundle && save) {
        await this.reconnectCodexSidebar(runtime, label, openTerminal, save);
        return;
      }
      throw new Error(session.owned && !codexBundle ? 'The shared Codex sidebar connection is unavailable on this platform.' :
        'The Codex sidebar is unavailable for this session.');
    } catch (error) {
      return this.sessionLaunchError(label, error.message, retry, openTerminal);
    }
  }

  async sessionLaunchError(label, detail, retry, openTerminal) {
    const actions = openTerminal ? ['Retry', 'Open in Terminal'] : ['Retry'];
    const action = await vscode.window.showErrorMessage(`Could not open ${label}.`, { modal: true, detail }, ...actions);
    if (action === 'Retry') return retry();
    if (action === 'Open in Terminal' && openTerminal) return openTerminal();
  }

  async reconnectCodexSidebar(runtime, chat, openTerminal, save) {
    const configured = this.sessions.configuredCodexSidebar(runtime);
    const reload = configured ? 'Reload Window' : 'Connect Sidebar';
    const action = await vscode.window.showWarningMessage(
      'This window’s Codex sidebar is separate from the runner.',
      { modal: true, detail: `Connect the sidebar to the runner’s Codex App Server to open the ${chat} here.` },
      reload, 'Open in Terminal');
    if (action === 'Open in Terminal') return openTerminal();
    if (action !== reload) return;
    if (!configured) return this.configureCodexSidebar(save);
    await save();
    await vscode.commands.executeCommand('workbench.action.reloadWindow');
  }

  async planningLaunchError(reason, retry, chooseChat) {
    const actions = chooseChat ? ['Retry', 'Choose Chat'] : ['Retry'];
    const action = await vscode.window.showErrorMessage('Could not open Planning Chat.', { modal: true, detail: reason }, ...actions);
    if (action === 'Retry') return retry();
    if (action === 'Choose Chat') return chooseChat();
  }

  planningOpened(session, opened, draftRequest) {
    if (opened) {
      if (draftRequest) void vscode.window.showInformationMessage('Paste the copied request into the planning chat. After it saves the draft, open Review Plan in the project’s Review column.');
      return;
    }

    const agent = agents.find(item => item.id === session.agent).label;
    const chat = session.title ? `${session.title} (${session.id})` : session.id;
    const location = session.cwd ? ` Working directory ${session.cwd}.` : '';
    const live = ['active', 'waiting'].includes(session.status) || (session.fromHook && session.status === 'unknown');
    const client = session.launcher?.endsWith('-vscode') ? 'its original VS Code window' :
      session.launcher === 'codex-desktop' ? 'the Codex desktop app' : `its original ${agent} terminal`;
    const route = live
      ? `Continue ${chat} in ${client}.${location}`
      : `Open ${chat} in the ${agent} session picker.${location}`;
    void vscode.window.showInformationMessage(draftRequest
      ? `${route} Paste the copied request. After the chat saves the draft, open Review Plan in the project’s Review column.` : route);
  }

  async draftAdoption(connection, project, revision) {
    const plan = await this.updatePreview(connection, connection.preview);
    if (plan.revision !== revision) {
      await this.post(connection, { type: 'notice', message: 'The saved plan changed. Review the refreshed preview.' });
      return;
    }
    if (!plan.issues.length && plan.tasks.length) return;
    this.requireSavedPlan(project);
    project = await this.resolveRegisteredProject(project.path, project.id);
    const selection = project.planningSession ? {} : await this.choosePlanning(project, {
      confirm: true, title: 'Choose a planning chat for the draft'
    });
    if (!selection) return;
    const issues = plan.issues.map(issue => `- Line ${issue.line}${issue.task ? ` (${issue.task})` : ''}. ${issue.reason}`).join('\n');
    const request = [
      'Adopt this existing project in Agent Dashboard. Read the latest PLAN.md, the decisions and outstanding work in this chat, and relevant local planning documents such as roadmaps, backlogs, design notes, and README.md.',
      issues ? `Repair the saved plan using these diagnostics. Recheck them against the current file.\n${issues}` :
        'Draft the empty task list from concrete outstanding work found in those sources. Replace the dashboard starter text if the file has no project prose.',
      'Edit only PLAN.md. Keep existing project prose, decisions, and task IDs. Reuse IDs from the sources for the same work, combine overlapping proposals, and cite the document or chat decision behind each new item. Keep the rest of the project intact.',
      'If an item needs a decision or its status or scope is unclear, keep it visible with a specific Hold reason. Keep completed work in the project history and use only supported criteria and prerequisites. If you find no work to import, explain the gap in this chat and keep a valid empty Tasks section.',
      'On a retry, leave an already valid, populated task list intact. Save the draft and tell me to open Review Plan in the project’s Review column. Leave publication and dispatch to me.'
    ].join('\n\n');
    await this.openPlanning(project, selection, { draftRequest: request });
  }

  requireSavedPlan(project) {
    const filename = path.join(project.path, 'PLAN.md');
    if (vscode.workspace.textDocuments.some(doc => doc.uri.fsPath === filename && doc.isDirty)) {
      throw new Error('Save PLAN.md, then check the plan again.');
    }
  }

  async planningInstructions(directory) {
    const guide = await fs.readFile(path.join(this.context.extensionPath, 'templates', 'AGENTS.md'), 'utf8');
    return directory ? `The registered project folder is ${JSON.stringify(directory)}.\n` +
      `Use ${JSON.stringify(path.join(directory, 'PLAN.md'))} as the project plan.\n\n${guide}` : guide;
  }

  async showPlanningInstructions(project) {
    const uri = vscode.Uri.from({ scheme: planningGuideScheme, path: '/Planning Instructions.md', query: project?.path || '' });
    const document = await vscode.workspace.openTextDocument(uri);
    return vscode.window.showTextDocument(document, { viewColumn: vscode.ViewColumn.One });
  }

  async projectSettings(project) {
    const agent = await vscode.window.showQuickPick(agents.map(item => ({ ...item, description: item.id === project.defaultAgent ? 'Current' : '' })), { title: 'Default worker agent' });
    if (!agent) return;
    const branch = await vscode.window.showInputBox({ title: 'Local Git integration branch', value: project.integrationBranch || '', placeHolder: 'Use the project default' });
    if (branch === undefined) return;
    await this.runner.call('projectSettings', { projectId: project.id, agent: agent.id, branch: branch.trim() });
  }

  async projectCodexApprovals(project) {
    const modes = [
      { label: 'Match Planning Chat', reviewer: '', detail: 'Use the pinned Codex chat’s saved approval reviewer, or the project’s Codex default.' },
      { label: 'Auto-review', reviewer: 'auto_review', detail: 'Let Codex review eligible tool requests and the runner integrate verified work when repository rules allow it.' },
      { label: 'Manual approval', reviewer: 'user', detail: 'Send tool approval requests and verified results to Review for approval.' }
    ];
    for (const mode of modes) {
      if (mode.reviewer === project.codexApprovalReviewer) mode.description = 'Current';
    }
    const mode = await vscode.window.showQuickPick(modes, { title: `Codex approvals for ${project.name}` });
    if (mode) await this.runner.call('projectCodexApprovals', { projectId: project.id, codexApprovalReviewer: mode.reviewer });
  }

  async discoverySetup() {
    if (!(await this.requireRunner())) return;
    const config = await this.runner.call('discoveryConfig');
    const document = await vscode.workspace.openTextDocument({ language: 'json', content: JSON.stringify(config, null, 2) + '\n' });
    await vscode.window.showTextDocument(document);
    void vscode.window.showInformationMessage('Merge these hooks into your Codex hooks.json to observe sessions from other Codex clients.');
  }

  async configureChatIntake() {
    const status = await this.chatIntake.status();
    const action = await vscode.window.showQuickPick(['Enable', 'Verify', 'Disable'], {
      title: 'Codex Chat Intake', placeHolder: `User skill is ${status}`
    });
    if (action === 'Disable') {
      await this.chatIntake.disable();
      void vscode.window.showInformationMessage('Codex Chat Intake is disabled.');
    }
    if (action === 'Enable' || action === 'Verify') {
      if (action === 'Verify' && status !== 'enabled') throw new Error(`The Codex Chat Intake skill is ${status}.`);
      const runtime = await this.requireRunner();
      if (!runtime) return;
      try {
        await this.runner.call('chatIntake', { path: this.runner.dataDir });
      } catch (error) {
        if (error.message !== 'unknown Agent Dashboard action') throw error;
        throw new Error('Use Stop Runner and Start Runner to load the version with Codex Chat Intake.');
      }
      if (action === 'Enable') {
        const executable = await this.runner.installBundledRunner(runtime.dataDir);
        await this.chatIntake.enable(executable, runtime.dataDir);
      }
      void vscode.window.showInformationMessage('Codex Chat Intake is ready. Use $agent-dashboard-intake in your Codex chat.');
    }
  }

  async configureCodexSidebar(beforeReload) {
    if (!codexBundle) throw new Error('On Windows, open managed Codex sessions with Open in Terminal or Review.');
    const codex = vscode.extensions.getExtension('openai.chatgpt');
    if (!codex) throw new Error('Install the official Codex VS Code extension to connect its sidebar.');
    const directory = path.dirname(await this.runner.workspaceFile());
    const launcher = path.join(directory, 'bin', 'codex-sidebar');
    const config = vscode.workspace.getConfiguration('chatgpt');
    const previous = config.inspect('cliExecutable')?.globalValue;
    const enabled = previous === launcher;
    const action = enabled ? 'Disconnect and Reload' : 'Connect and Reload';
    const message = enabled
      ? 'Restore your previous Codex CLI setting in VS Code.'
      : 'Use Codex’s experimental CLI setting to share one App Server. All VS Code windows pick up the setting when they reload.';
    const choice = await vscode.window.showQuickPick([{ label: action, description: message }], {
      title: 'Codex Sidebar Connection', ignoreFocusOut: true
    });
    if (!choice) return;
    const restoreKey = 'previousCodexSidebarExecutable';
    if (enabled) {
      await config.update('cliExecutable', this.context.globalState.get(restoreKey), vscode.ConfigurationTarget.Global);
      await this.context.globalState.update(restoreKey, undefined);
    } else {
      await this.runner.start();
      const runner = await this.runner.installBundledRunner(directory);
      const executable = previous || path.join(codex.extensionPath, 'bin', codexBundle, 'codex');
      const args = [runner, 'codex-sidebar', '--data-dir', directory, '--codex', executable, '--'];
      const command = args.map(arg => "'" + arg.replaceAll("'", "'\\''") + "'").join(' ');
      const temporary = `${launcher}.${crypto.randomUUID()}`;
      try {
        await fs.writeFile(temporary, `#!/bin/sh\nexec ${command} "$@"\n`, { mode: 0o700, flag: 'wx' });
        await fs.rename(temporary, launcher);
      } finally {
        await fs.rm(temporary, { force: true });
      }
      await this.context.globalState.update(restoreKey, previous);
      await config.update('cliExecutable', launcher, vscode.ConfigurationTarget.Global);
    }
    await beforeReload?.();
    await vscode.commands.executeCommand('workbench.action.reloadWindow');
  }

  async showDetails(connection, key, open = true) {
    const task = connection.state?.tasks[key];
    if (!task || (connection.fetchingDetail && !open)) return;
    const detail = open ? { key, drawerId: crypto.randomUUID() } : connection.detail;
    const { drawerId } = detail;
    connection.detail = detail;
    connection.preview = null;
    const run = connection.state.runs[task.runId];
    connection.fetchingDetail = detail;
    try {
      const session = run?.sessionId ? connection.state.sessions[`${run.agent}:${run.sessionId}`] : null;
      if (open) await this.post(connection, { type: 'details', open: true, key, drawerId, task, run, details: { session } });
      const refreshCost = open && Object.values(connection.state.runs).some(attempt =>
        attempt.taskKey === key && attempt.agent === 'codex' && !attempt.imported && attempt.sessionId);
      const details = run?.sessionId || refreshCost
        ? await this.runner.call('details', { taskKey: key, refreshCost }).catch(error =>
          ({ session, importedReview: run?.imported ? { blocker: error.message } : undefined })) : {};
      if (connection.detail === detail) await this.post(connection, { type: 'details', key, drawerId, task, run, details });
    } finally {
      if (connection.fetchingDetail === detail) connection.fetchingDetail = false;
    }
  }

  async openSession(connection, task, terminal = false) {
    const run = connection.state?.runs[task.runId];
    const session = run?.sessionId && connection.state.sessions[`${run.agent}:${run.sessionId}`];
    const runtime = await this.runner.health();
    if (await this.openNativeSession(connection, task, session, runtime, { terminal }) !== false) return;
    if (run && task.reviewKind === 'trust' && runtime) return this.sessions.trust(run, runtime);
    return this.showDetails(connection, task.key);
  }

  async openNativeSession(connection, task, session, runtime, { terminal = false, retrying = false } = {}) {
    if (!session || !runtime) return false;
    if (session.agent === 'claude') {
      return this.openClaudeSession(session, runtime, { terminal, boardColumn: connection.panel.viewColumn });
    }
    const run = connection.state?.runs[task.runId];
    const project = connection.state?.projects[task.projectId];
    const options = { terminal, projectPath: run?.imported ? project?.path : undefined, boardColumn: connection.panel.viewColumn };
    // An outside client can start a turn between a board refresh and a launch or retry.
    if (retrying || (!session.owned && (terminal || this.prefersCodexTerminal() ||
        session.launcher === 'codex-desktop' || vscode.extensions.getExtension('openai.chatgpt')))) {
      const { sessions } = await this.runner.call('board', { projectId: connection.projectId }, 3000);
      session = sessions[`codex:${session.id}`];
      if (!session) return false;
    }
    if (session.owned && project) {
      await this.openTaskCodexSession(project, 'worker-session', { taskKey: task.key, sessionId: session.id, terminal }, run?.worktree);
      return true;
    }
    const opened = await this.openCodexSession(session, runtime, {
      ...options, label: 'Codex Session', retry: async (terminalChoice = terminal) =>
        this.openNativeSession(connection, task, session, await this.runner.health(), { terminal: terminalChoice, retrying: true })
    });
    return opened !== false;
  }

  async openReviewSession(project, taskKey, sessionId) {
    return this.openTaskCodexSession(project, 'review-session', { taskKey, sessionId });
  }

  async openTaskCodexSession(project, kind, request, worktree) {
    const root = await this.projectWindowRoot();
    if (root && (root === project.path || (worktree && root === await fs.realpath(worktree).catch(() => undefined)))) {
      return this.showTaskCodexSession(kind, root, { ...request, projectId: project.id });
    }
    return this.openProjectFolder(project, kind, request);
  }

  async showTaskCodexSession(kind, directory, request, showBoard = false) {
    const reviewer = kind === 'review-session';
    const label = reviewer ? 'Review Session' : 'Worker Session';
    const retry = (terminal = request.terminal) => this.showTaskCodexSession(kind, directory, { ...request, terminal });
    try {
      const runtime = await this.runner.health();
      if (!runtime) throw new Error('Start the Agent Dashboard runner and retry.');
      const project = await this.runner.call('resolveProject', { path: directory });
      if (project?.id !== request.projectId) throw new Error('The project folder or worktree is unavailable.');
      if (showBoard) await this.open(project.id);
      const { taskKey, sessionId } = request;
      const session = await this.runner.call('watchCodex', reviewer ? { taskKey, sessionId } : { taskKey });
      if (session?.id !== sessionId) throw new Error(`The saved ${label.toLowerCase()} changed. Reopen the current session from the board.`);
      const cwd = session.cwd && await fs.stat(session.cwd).then(info => info.isDirectory() ? session.cwd : undefined, () => undefined);
      return await this.openCodexSession({ ...session, cwd: cwd || project.path }, runtime, {
        label, terminal: request.terminal, retry,
        save: () => this.context.workspaceState.update(taskSessionReloadKeys[kind], { path: directory, request })
      });
    } catch (error) {
      return this.sessionLaunchError(label, error.message, retry);
    }
  }

  async openClaudeSession(session, runtime, options) {
    const cwd = session.cwd && path.isAbsolute(session.cwd) && await fs.realpath(session.cwd).catch(() => undefined);
    if (!cwd || !await fs.stat(cwd).then(info => info.isDirectory(), () => false)) {
      throw new Error(`Restore the original Claude Code working directory${session.cwd ? ` (${session.cwd})` : ''}, then reopen session ${session.id}.`);
    }
    const request = {
      id: session.id, terminal: options.terminal,
      planningProjectId: options.planningProjectId, draft: options.draft
    };
    const refreshSession = async () => (await this.resolveClaudeSession(cwd, request)).session;
    const current = await refreshSession();
    // Claude can reveal an existing editor only in the VS Code window that owns it.
    if (current.launcher === 'claude-vscode' || await this.projectWindowRoot() === cwd) {
      const opened = await this.sessions.open(current, runtime, { ...options, refreshSession });
      if (opened !== false) return opened;
    }
    await this.runner.queueWindowOpen('claude-session', cwd, request);
    await this.openFolder(cwd);
  }

  async resolveClaudeSession(root, request) {
    const { sessions, projects } = await this.runner.call('board');
    const session = sessions[`claude:${request.id}`] || Object.values(sessions).find(candidate =>
      candidate.agent === 'claude' && candidate.launcher === 'claude-background' && candidate.token === request.id);
    if (!session?.cwd || await fs.realpath(session.cwd).catch(() => undefined) !== root) {
      throw new Error(`Claude Code session ${request.id} is unavailable in this folder. Reopen it from the board.`);
    }
    const project = projects[request.planningProjectId];
    if (request.planningProjectId && (project?.planningAgent !== session.agent || project.planningSession !== session.id)) {
      throw new Error('The Planning Chat pin changed. Reopen Planning Chat from the board.');
    }
    return { session: { ...session, cwd: root }, project };
  }

  async resumeClaudeSession(root, request) {
    const runtime = await this.runner.health();
    if (!runtime) throw new Error('Start the runner, then reopen the Claude Code session.');
    const { session, project } = await this.resolveClaudeSession(root, request);
    const options = { terminal: request.terminal, refreshSession: async () => (await this.resolveClaudeSession(root, request)).session };
    if (project) {
      options.planning = true;
      options.planningInstructions = await this.planningInstructions(project.path);
    }
    const opened = await this.sessions.open(session, runtime, options);
    if (opened && request.draft) this.planningOpened(session, true, true);
  }

  async openOriginatingChat(connection, task) {
    const id = task.spec.originSession;
    if (!id) return;
    const projectPath = connection.state.projects[task.projectId]?.path;
    const session = connection.state.sessions[`codex:${id}`] || { id, agent: 'codex', cwd: projectPath, status: 'unknown' };
    const runtime = await this.runner.health();
    if (runtime && await this.sessions.open(session, runtime, { planning: true, projectPath }).catch(() => false)) return;
    void vscode.window.showInformationMessage(`Open originating Codex chat ${id} in its original client${session.cwd ? ` in ${session.cwd}` : ''}.`);
  }

  async showChanges(connection, task) {
    const run = connection.state.runs[task.runId];
    if (!run?.worktree) throw new Error('No worktree is recorded for this task.');
    const files = await this.runner.call('changes', { taskKey: task.key });
    if (!files?.length) return vscode.window.showInformationMessage('There are no Git changes in this checkout.');
    const selected = await vscode.window.showQuickPick(files.map(file => ({ label: file.path, description: file.status, file })), { title: 'Changes in ' + task.spec.id });
    if (!selected) return;
    const file = selected.file;
    const virtual = empty => vscode.Uri.from({ scheme: 'agent-dashboard-base', path: `/${file.path}`, query: JSON.stringify({ taskKey: task.key, path: file.path, empty, runId: run.id }) });
    const before = virtual(['A', '?'].includes(file.status));
    const after = file.status === 'D' ? virtual(true) : vscode.Uri.file(path.join(run.worktree, file.path));
    await vscode.commands.executeCommand('vscode.diff', before, after, `${file.path} · ${task.spec.id}`, { viewColumn: vscode.ViewColumn.One });
  }

  async accept(connection, task, { runId, runUpdated, handoff, resultId, verificationOnly, drawerId }) {
    await this.savingReviewDraft;
    const result = await this.runner.call('accept', { taskKey: task.key, runId, runUpdated, handoff, resultId, verificationOnly, approve: true });
    if (result?.repairId) await this.post(connection, { type: 'notice', message: result.reason });
    else await this.post(connection, { type: 'approved', taskKey: task.key, drawerId });
  }

  async saveReviewDraft(task, { runId, handoff }) {
    if (task.runId !== runId || typeof handoff !== 'string') return;
    const saved = (this.savingReviewDraft || Promise.resolve()).catch(() => {}).then(() =>
      this.runner.call('reviewDraft', { taskKey: task.key, runId, handoff }));
    this.savingReviewDraft = saved;
    try { await saved; } finally { if (this.savingReviewDraft === saved) this.savingReviewDraft = undefined; }
  }

  async showReviewedPatch(task, resultId) {
    const uri = vscode.Uri.from({ scheme: reviewedPatchScheme, path: `/${task.spec.id}.diff`,
      query: JSON.stringify({ taskKey: task.key, resultId }) });
    const document = await vscode.workspace.openTextDocument(uri);
    await vscode.window.showTextDocument(document, { viewColumn: vscode.ViewColumn.Beside, preview: true });
  }

  async prepareResult(connection, task, runId) {
    const result = await this.runner.call('prepareResult', { taskKey: task.key, runId });
    if (!result.prompt) {
      await this.post(connection, { type: 'notice', message: 'Sent the preparation request to the original session.' });
      return;
    }
    await this.openSessionWithPrompt(connection, task, result, 'preparation request');
  }

  async openSessionWithPrompt(connection, task, result, label) {
    await vscode.env.clipboard.writeText(result.prompt);
    const opened = await this.openNativeSession(connection, task, result.session, await this.runner.health()).catch(() => false);
    const location = result.session.cwd ? ` in ${result.session.cwd}` : '';
    const message = opened ? `Paste the copied ${label} in the original session.` :
      `Paste the copied ${label} in session ${result.session.id}${location}.`;
    await this.post(connection, { type: 'notice', message: `${result.reason.replace(/[.!?]$/, '')}. ${message}` });
  }

  async recordCompleted(task) {
    const commit = await vscode.window.showInputBox({ title: `Integration commit for ${task.spec.id}`, ignoreFocusOut: true });
    if (!commit?.trim()) return;
    const evidence = await vscode.window.showInputBox({ title: 'How was the previous work verified?', ignoreFocusOut: true });
    if (!evidence?.trim()) return;
    await this.runner.call('recordCompleted', { taskKey: task.key, revision: task.revision, commit, deliverable: evidence });
  }

  async link(task) {
    const state = await this.runner.call('board');
    const candidates = Object.values(state.tasks).filter(candidate => candidate.published && candidate.status === 'todo' && !candidate.runId && (!task.projectId || candidate.projectId === task.projectId));
    if (!candidates.length) throw new Error('There are no unclaimed published tasks available to link.');
    const target = await vscode.window.showQuickPick(candidates.map(candidate => ({
      label: `${candidate.spec.id} ${candidate.spec.title}`, description: state.projects[candidate.projectId]?.name, key: candidate.key
    })), { title: 'Link session to a published task' });
    if (target) await this.runner.call('link', { taskKey: task.key, targetKey: target.key });
  }

  async onMessage(connection, msg) {
    const task = connection.state?.tasks[msg.taskKey];
    const project = connection.state?.projects[msg.projectId];
    switch (msg.type) {
      case 'ready':
        connection.ready = true;
        connection.lastState = undefined;
        await this.refresh(connection);
        if (connection.preview) await this.updatePreview(connection, connection.preview);
        return;
      case 'start': await this.start(); break;
      case 'globalPlan': await this.openFile(path.join(this.runner.dataDir, 'GLOBAL_PLAN.md')); break;
      case 'global': await this.open(''); break;
      case 'newProject': await this.newProject(); break;
      case 'adoptProject': await this.adoptProject(); break;
      case 'close':
        if (!msg.drawerId || msg.drawerId === connection.preview?.drawerId || msg.drawerId === connection.detail?.drawerId) {
          connection.preview = null;
          connection.detail = null;
        }
        break;
      case 'plan':
      case 'editPlan': if (project) await this.openProjectPlan(project, msg.type === 'editPlan'); break;
      case 'projectBoard': if (project) await this.openProjectBoard(project); break;
      case 'planning': if (project) await this.planning(project); break;
      case 'planningInstructions': if (project) await this.showPlanningInstructions(project); break;
      case 'projectSettings': if (project) await this.projectSettings(project); break;
      case 'projectRunState':
        if (project && typeof msg.paused === 'boolean') {
          await this.runner.call('projectRunState', { projectId: project.id, paused: msg.paused });
        }
        break;
      case 'completeProject':
        if (project && !connection.projectId) await this.runner.call('completeProject', { projectId: project.id });
        break;
      case 'projectPreference':
        if (project && projectPreferenceSettings.includes(msg.setting)) await this.openProjectPreference(project, msg.setting);
        return;
      case 'projectCodexApprovals': if (project) await this.projectCodexApprovals(project); break;
      case 'preview': if (project) await this.preview(connection, project.id); break;
      case 'refreshPreview':
        if (connection.preview && connection.preview.drawerId === msg.drawerId) await this.updatePreview(connection, connection.preview);
        break;
      case 'draftAdoption': if (project && connection.preview?.projectId === project.id) await this.draftAdoption(connection, project, msg.revision); break;
      case 'publish': {
        const preview = connection.preview;
        const { drawerId, projectId, revision, start } = msg;
        if (!preview || preview.projectId !== projectId || preview.drawerId !== drawerId || typeof start !== 'boolean') break;
        try {
          if (connection.state && !connection.state.plans) throw new Error('Restart the Agent Dashboard runner to publish this draft.');
          await this.runner.call('publish', { projectId, revision, start });
        } catch (error) {
          if (connection.preview === preview) await this.updatePreview(connection, preview).catch(() => {});
          await this.post(connection, { type: 'publication', drawerId, error: error.message });
          break;
        }
        // A newer preview load may hold this opening as its fallback.
        preview.plan = null;
        if (connection.preview === preview) connection.preview = null;
        await this.post(connection, { type: 'publication', drawerId });
        break;
      }
      case 'details': {
        if (!task) return;
        const owner = connection.state.projects[task.projectId];
        if (!connection.projectId && owner) return this.openProjectBoard(owner, task.key);
        await this.showDetails(connection, task.key);
        break;
      }
      case 'session': if (task) await this.openSession(connection, task, msg.terminal === true); break;
      case 'reviewSession': {
        const owner = task && connection.state.projects[task.projectId];
        if (owner && typeof msg.sessionId === 'string' && msg.sessionId) return this.openReviewSession(owner, task.key, msg.sessionId);
        return;
      }
      case 'originatingChat': if (task) await this.openOriginatingChat(connection, task); break;
      case 'worktree': if (task && connection.state.runs[task.runId]?.worktree) await this.openFolder(connection.state.runs[task.runId].worktree); break;
      case 'changes': if (task) await this.showChanges(connection, task); break;
      case 'reply': {
        const { taskKey, reviewerSession: sessionId, reply, drawerId } = msg;
        if (!task && !drawerId) break;
        try {
          if (!task) throw new Error('This task is no longer on the board. Reopen the current card to reply.');
          await this.runner.call('reply', { taskKey, sessionId, reply });
        } catch (error) {
          if (!drawerId) throw error;
          await this.post(connection, { type: 'replyResult', taskKey, drawerId, error: error.message });
          break;
        }
        if (drawerId) await this.post(connection, { type: 'replyResult', taskKey, drawerId });
        break;
      }
      case 'reviewDraft': if (task) await this.saveReviewDraft(task, msg); return;
      case 'accept': if (task) await this.accept(connection, task, msg); break;
      case 'reviewedPatch': if (task) await this.showReviewedPatch(task, msg.resultId); break;
      case 'prepareResult': if (task) await this.prepareResult(connection, task, msg.runId); break;
      case 'prepareRepair':
        if (task) await this.openSessionWithPrompt(connection, task,
          await this.runner.call('prepareRepair', { taskKey: task.key, repairId: msg.repairId }), 'repair request');
        break;
      case 'recordCompleted': if (task) await this.recordCompleted(task); break;
      case 'retry': if (task) await this.runner.call('retry', { taskKey: task.key }); break;
      case 'link': if (task) await this.link(task); break;
      case 'rename':
        if (task?.source === 'imported') {
          const title = await vscode.window.showInputBox({ title: 'Card title', value: task.spec.title });
          if (title) await this.runner.call('rename', { taskKey: task.key, title });
        }
        break;
      case 'settings': {
        const current = (await this.runner.call('board', { projectId: connection.projectId })).settings;
        const limit = msg.settings.tokenLimit ?? current.tokenLimit;
        const allowsCredits = limit > 0 && (msg.settings.allowCodexWorkspaceCredits ?? current.allowCodexWorkspaceCredits);
        const enablingCredits = allowsCredits && !(current.tokenLimit > 0 && current.allowCodexWorkspaceCredits);
        if (enablingCredits) {
          const confirm = await vscode.window.showInformationMessage(
            `Managed Codex tasks will use your ChatGPT workspace billing with a shared ${limit.toLocaleString()}-token limit. Eligible usage can draw from shared workspace credits.`,
            { modal: true }, 'Save Token Limit');
          if (!confirm) { await this.post(connection, { type: 'notice', message: 'Kept previous settings.' }); break; }
        }
        await this.runner.call('settings', { settings: msg.settings });
        break;
      }
      case 'resetBudget': {
        const confirm = await vscode.window.showInformationMessage(
          'Reset the shared token counter? Queued work can resume under your current billing settings.', { modal: true }, 'Reset Token Counter');
        if (confirm) await this.runner.call('resetBudget');
        break;
      }
    }
    this.refreshAll();
  }
}

module.exports = { activate };
