// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

'use strict';

const vscode = require('vscode');
const { execFile } = require('node:child_process');
const { constants } = require('node:fs');
const fs = require('node:fs/promises');
const os = require('node:os');
const path = require('node:path');
const { promisify } = require('node:util');

const run = promisify(execFile);

async function workspaceContains(directory) {
  if (!directory) return false;
  for (const { uri } of vscode.workspace.workspaceFolders || []) {
    if (uri.scheme !== 'file') continue;
    const root = await fs.realpath(uri.fsPath).catch(() => uri.fsPath);
    const relative = path.relative(root, directory);
    if (relative === '' || (!relative.startsWith(`..${path.sep}`) && relative !== '..' && !path.isAbsolute(relative))) return true;
  }
  return false;
}

async function ownsClaudeProcess(pid) {
  if (!Number.isSafeInteger(pid) || pid <= 1) return false;
  const options = { timeout: 2500, windowsHide: true };
  try {
    const { stdout } = process.platform === 'win32'
      ? await run(path.join(process.env.SystemRoot || 'C:\\Windows', 'System32', 'WindowsPowerShell', 'v1.0', 'powershell.exe'),
        ['-NoProfile', '-NonInteractive', '-Command', `(Get-CimInstance Win32_Process -Filter "ProcessId = ${pid}").ParentProcessId`], options)
      : await run('/bin/ps', ['-p', String(pid), '-o', 'ppid='], options);
    return stdout.trim() === String(process.pid);
  } catch {
    return false;
  }
}

const claudeExtension = 'anthropic.claude-code';
const claudeSessionId = /^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$/i;
const claudeLocalCommand = /^<command-name>\/[^<\r\n]+<\/command-name>\s*<command-message>[^<]*<\/command-message>\s*<command-args>.*<\/command-args>$/s;

async function claudeTranscriptHasConversation(filename, id, cwd) {
  const file = await fs.open(filename, 'r').catch(() => undefined);
  if (!file) return false;
  try {
    if (!(await file.stat()).isFile()) return false;
    for await (const line of file.readLines()) {
      let entry;
      try { entry = JSON.parse(line); } catch { continue; }
      if (!entry || entry.isSidechain || entry.isMeta || entry.isVirtual) continue;
      const voice = entry.type === 'system' && entry.subtype === 'voice_call_talk' && entry.origin?.kind === 'voice-call';
      if (entry.type !== 'user' && entry.type !== 'assistant' && !voice) continue;
      const content = voice ? entry.blocks ?? entry.content : entry.message?.content;
      const text = typeof content === 'string' ? content.trim() : '';
      if (entry.type === 'user' && claudeLocalCommand.test(text)) continue;
      const hasContent = text.length > 0 || (Array.isArray(content) && content.some(block => typeof block?.type === 'string'));
      const matchesId = typeof entry.sessionId === 'string' && entry.sessionId.toLowerCase() === id;
      if (!hasContent || ((cwd || entry.sessionId) && !matchesId)) continue;
      if (!cwd) return true;
      if (typeof entry.cwd !== 'string' || !path.isAbsolute(entry.cwd)) continue;
      if (entry.cwd === cwd || await fs.realpath(entry.cwd).catch(() => undefined) === cwd) return true;
    }
    return false;
  } catch {
    return false;
  } finally {
    await file.close();
  }
}

function outsideCodexMayBeLive(session, { planning } = {}) {
  const savedPlanningChat = planning && !session.fromHook;
  return ['active', 'waiting'].includes(session.status) || !!session.input?.question ||
    (!savedPlanningChat && !['idle', 'done', 'failed'].includes(session.status));
}

class Sessions {
  constructor(context) {
    this.terminals = new Map();
    this.planningLaunches = new WeakMap();
    context.subscriptions.push(vscode.window.onDidCloseTerminal(terminal => {
      for (const [key, value] of this.terminals) {
        if (value === terminal) this.terminals.delete(key);
      }
      const launch = this.planningLaunches.get(terminal);
      this.planningLaunches.delete(terminal);
      if (!launch) return;
      const { code, reason } = terminal.exitStatus || {};
      const starting = Date.now() - launch.started < 5000;
      if ((reason === vscode.TerminalExitReason.Process && (starting || code !== 0)) ||
          (reason === vscode.TerminalExitReason.Unknown && starting)) {
        const status = code === undefined ? '' : ` (exit code ${code})`;
        launch.failed(`The Codex terminal exited${starting ? ' during startup' : ''}${status}.`);
      }
    }));
  }

  async open(session, runtime, options = {}) {
    if (!session?.id) return false;
    if (session.agent === 'claude') return this.openClaude(session, runtime, options);
    const live = outsideCodexMayBeLive(session, options);
    let cwd = session.cwd;
    if (options.planning && !options.sidebar) {
      const key = `${session.agent}:${session.id}`;
      const terminal = this.terminals.get(key);
      if (terminal && !terminal.exitStatus) {
        terminal.show();
        return true;
      }
    }
    if (session.launcher?.endsWith('-vscode') && (options.sidebar || (options.planning && cwd))) {
      cwd = cwd && await fs.realpath(cwd).catch(() => cwd);
      if (live && !await workspaceContains(cwd)) return false;
    }
    if (session.agent === 'codex') {
      if (session.owned) {
        if (options.sidebar) return this.openManagedCodexSidebar(session.id, runtime);
        if (!options.terminal && await this.sharedCodex(runtime)) return this.codexSidebar(session.id);
        return this.codexTerminal(session, runtime.codex, options, runtime.codexSocket);
      }
      const savedChat = !live && session.launcher !== 'codex-daemon' && (options.sidebar || (options.planning && !session.fromHook));
      if (!options.terminal && vscode.extensions?.getExtension('openai.chatgpt') && (session.launcher === 'codex-vscode' || savedChat)) {
        try {
          return await this.codexSidebar(session.id);
        } catch (error) {
          if (options.sidebar || !options.planning || live) throw error;
        }
      }
      if (session.launcher === 'codex-daemon') {
        if (options.sidebar) return false;
        const endpoint = runtime.codexDaemonSocket && await fs.realpath(runtime.codexDaemonSocket).catch(() => null);
        if (endpoint && await fs.stat(endpoint).then(info => info.isSocket(), () => false)) {
          return this.codexTerminal(session, runtime.codex, options, endpoint);
        }
        if (options.planning || options.terminal) throw new Error('The Codex daemon connection is unavailable.');
      }
      if (!options.terminal && session.launcher === 'codex-desktop') {
        const uri = vscode.Uri.parse(`codex://threads/${encodeURIComponent(session.id)}`);
        if (await vscode.env.openExternal(uri)) return true;
      }
      // A second client can contend with an outside thread whose activity is live or unconfirmed.
      if (live || options.sidebar) return false;
      return this.codexTerminal(session, runtime.codex, options);
    }
    return false;
  }

  async openClaude(session, runtime, options) {
    const reserved = session.launcher === 'claude-new';
    const background = session.launcher === 'claude-background';
    const live = session.pid > 0 || (!session.agentViewMissing &&
      (['active', 'waiting'].includes(session.status) || (session.status === 'unknown' && (background || session.fromHook))));
    if (session.launcher === 'claude-vscode') {
      // Multiple windows can share a folder. Only the host that spawned the live process can reveal its panel.
      if (live && !await ownsClaudeProcess(session.pid)) {
        void vscode.window.showWarningMessage(`Continue Claude Code session ${session.id} in its original VS Code window to keep its pending requests.`);
        return;
      }
      if (!live) {
        // A saved-session link resolves history in the receiving window's project context.
        const folders = vscode.workspace.workspaceFolders;
        const root = folders?.length === 1 ? folders[0].uri : undefined;
        if (root?.scheme !== 'file' || await fs.realpath(root.fsPath).catch(() => undefined) !== session.cwd) return false;
      }
    }
    const historyEnv = this.claudeHistoryEnvironment();
    const legacy = background && !claudeSessionId.test(session.id);
    const recoveredId = legacy && !live && await this.legacyClaudeSessionId(session, historyEnv);
    if (legacy && !live && session.agentViewMissing && !recoveredId) {
      void vscode.window.showWarningMessage(`Claude Code no longer lists job ${session.token || session.id}, and Dashboard could not identify its saved UUID. Check Claude Code session history in the original worktree for the saved conversation.`);
      return;
    }
    const id = recoveredId || session.id;
    const useAttach = background && (live || (legacy && !recoveredId));
    const terminalId = useAttach ? session.token || session.id : id;
    const terminalKey = useAttach ? `attach:${terminalId}` : terminalId;
    const existing = this.terminals.get(`claude:${terminalKey}`) || vscode.window.terminals?.find(candidate => {
      const launch = candidate.creationOptions;
      return !candidate.exitStatus && launch?.shellPath === runtime.claude && launch.shellArgs?.[1] === terminalId &&
        (useAttach ? launch.shellArgs[0] === 'attach' : ['--resume', '--session-id'].includes(launch.shellArgs[0]));
    });
    if (existing && !existing.exitStatus) {
      existing.show();
      return true;
    }

    const canUseTerminal = background || !live;
    const native = !options.terminal && vscode.extensions.getExtension(claudeExtension);
    const canOpenHistory = !live || session.launcher === 'claude-vscode';
    const history = canOpenHistory && !recoveredId ? await this.claudeHistory(session, historyEnv) : {};
    const recorded = Boolean(recoveredId) || history.exists;
    const saved = Boolean(recoveredId) || history.resumable;
    // Even a metadata-only transcript can occupy the reserved ID.
    const fresh = reserved && options.allowNewSession !== false && !recorded && !await this.hasClaudeHistory(session, process.env);
    // Claude can rebuild its system prompt after compaction or when snapshots are disabled.
    const planningGuide = !live && options.planning && session.planningGuidePending && options.planningInstructions;
    let reason;
    if (background && live) {
      reason = 'The Claude Code chat panel cannot attach to a live Agent View job. Open in Terminal to attach to the original job and see any pending requests.';
    } else if (live && session.launcher !== 'claude-vscode') {
      reason = 'Continue this session in its original Claude Code terminal to keep its pending requests.';
    } else if (options.terminal && live) {
      reason = 'This Claude Code session is still running.';
    } else if (!native) {
      reason = 'Install or enable the official Claude Code extension in this workspace to open saved chats in its chat panel.';
    } else if (fresh) {
      reason = 'The Claude Code extension assigns its own ID to new chats. Open in Terminal to start the reserved Planning Chat with its pinned ID and planning instructions.';
    } else if (planningGuide && saved) {
      reason = 'Open in Terminal to resume the pinned Planning Chat with its planning instructions. The Claude Code chat panel cannot pass those instructions on resume.';
    } else {
      // The extension can start a fresh conversation if the requested history is missing.
      if (saved) {
        try {
          if (options.boardColumn && options.boardColumn === vscode.window.tabGroups.activeTabGroup.viewColumn) {
            const beside = options.boardColumn === vscode.ViewColumn.One ?
              'workbench.action.focusSecondEditorGroup' : 'workbench.action.focusFirstEditorGroup';
            await vscode.commands.executeCommand(beside);
          }
          const uri = vscode.Uri.parse(`${vscode.env.uriScheme}://${claudeExtension}/open?session=${encodeURIComponent(id)}`);
          await vscode.commands.executeCommand('vscode.open', await vscode.env.asExternalUri(uri));
          return true;
        } catch {
          reason = 'VS Code could not open this session in Claude Code. Check that the extension is enabled in this workspace and try again.';
        }
      } else {
        reason = 'Claude Code could not find resumable saved history for this session in the open folder. Check the original checkout and the extension’s Claude configuration.';
      }
    }

    if (!canUseTerminal) {
      if (session.launcher === 'claude-vscode') reason = `${reason || 'This Claude Code session is still running.'} Continue in its original VS Code window.`;
      void vscode.window.showWarningMessage(`${reason} Session ${session.id}.`);
      return;
    }
    if (!options.terminal) {
      const action = await vscode.window.showWarningMessage(reason, 'Open in Terminal');
      if (action !== 'Open in Terminal') return;
      const current = options.refreshSession ? await options.refreshSession() : session;
      // Keep the guide if the reserved Planning Chat was saved while the warning was open.
      const terminalSession = fresh && options.planning ? { ...current, planningGuidePending: true } : current;
      return this.openClaude(terminalSession, runtime, { ...options, terminal: true, allowNewSession: fresh });
    }

    const args = useAttach ? ['attach', terminalId] :
      [fresh ? '--session-id' : '--resume', id, '--permission-mode', 'manual'];
    const instructions = fresh ? options.planningInstructions : planningGuide;
    if (instructions) args.push('--append-system-prompt', instructions);
    return this.terminal({ ...session, id: terminalKey }, runtime.claude, args, undefined, recorded ? historyEnv : undefined);
  }

  claudeHistoryEnvironment() {
    const settings = vscode.workspace.getConfiguration('claudeCode').get('environmentVariables');
    const value = name => Array.isArray(settings) ? settings.find(variable => variable?.name === name)?.value : settings?.[name];
    const projectDirectory = value('CLAUDE_CODE_PROJECT_DIR_NAME');
    return {
      CLAUDE_CONFIG_DIR: [value('CLAUDE_CONFIG_DIR'), process.env.CLAUDE_CONFIG_DIR]
        .find(directory => typeof directory === 'string' && path.isAbsolute(directory)) ?? null,
      CLAUDE_CODE_PROJECT_DIR_NAME: typeof projectDirectory === 'string' ? projectDirectory : process.env.CLAUDE_CODE_PROJECT_DIR_NAME ?? null
    };
  }

  async hasClaudeHistory(session, env) {
    return (await this.claudeHistory(session, env)).exists;
  }

  async claudeHistory(session, env = this.claudeHistoryEnvironment()) {
    if (!claudeSessionId.test(session.id) || !session.cwd) return { exists: false, resumable: false };
    const id = session.id.toLowerCase();
    let exists = false;
    for await (const directory of this.claudeHistoryDirectories(session.cwd, env)) {
      const filename = path.join(directory, `${id}.jsonl`);
      if (!await fs.stat(filename).then(info => info.isFile(), () => false)) continue;
      exists = true;
      if (await claudeTranscriptHasConversation(filename, id)) return { exists, resumable: true };
    }
    return { exists, resumable: false };
  }

  async legacyClaudeSessionId(session, env) {
    const token = (session.token || session.id).toLowerCase();
    if (!/^[0-9a-f]{8}$/.test(token) || !session.cwd) return;
    const cwd = await fs.realpath(session.cwd).catch(() => undefined);
    if (!cwd) return;
    let candidate;
    let confirmed = false;
    for await (const directory of this.claudeHistoryDirectories(cwd, env)) {
      const entries = await fs.readdir(directory, { withFileTypes: true }).catch(() => []);
      for (const entry of entries) {
        if (!entry.isFile() || !entry.name.endsWith('.jsonl')) continue;
        const id = entry.name.slice(0, -6);
        if (!id.startsWith(token) || id !== id.toLowerCase() || !claudeSessionId.test(id)) continue;
        if (candidate && candidate !== id) return;
        candidate = id;
        confirmed ||= await claudeTranscriptHasConversation(path.join(directory, entry.name), id, cwd);
      }
    }
    return confirmed ? candidate : undefined;
  }

  async *claudeHistoryDirectories(cwd, env) {
    const config = env.CLAUDE_CONFIG_DIR;
    const configured = config && path.isAbsolute(config);
    const projects = path.join(configured ? config : path.join(os.homedir(), '.claude'), 'projects');
    const name = env.CLAUDE_CODE_PROJECT_DIR_NAME;
    if (configured && typeof name === 'string' && /^[A-Za-z0-9_-]{1,64}$/.test(name) && !/^(?:con|prn|aux|nul|com[0-9]|lpt[0-9])$/i.test(name)) {
      yield path.join(projects, name);
      return;
    }
    let directories;
    const checkoutDirectories = async function* (checkout) {
      const bucket = checkout.replace(/[^a-zA-Z0-9]/g, '-');
      yield path.join(projects, bucket);
      // Claude shortens long project directory names and appends a hash.
      if (bucket.length <= 200) return;
      const prefix = `${bucket.slice(0, 200)}-`;
      directories ??= await fs.readdir(projects).catch(() => []);
      for (const directory of directories) {
        if (directory.startsWith(prefix)) yield path.join(projects, directory);
      }
    };
    yield* checkoutDirectories(cwd);

    // Claude can save a worktree session under a related checkout's project directory.
    const gitEnv = { ...process.env };
    for (const name of ['GIT_DIR', 'GIT_WORK_TREE', 'GIT_COMMON_DIR', 'GIT_CONFIG_COUNT']) delete gitEnv[name];
    const { stdout } = await run('git', ['worktree', 'list', '--porcelain', '-z'], {
      cwd, env: gitEnv, timeout: 5000, windowsHide: true
    }).catch(() => ({ stdout: '' }));
    for (const field of stdout.split('\0')) {
      if (!field.startsWith('worktree ')) continue;
      const checkout = field.slice('worktree '.length);
      if (checkout !== cwd) yield* checkoutDirectories(checkout);
    }
  }

  canOpenCodexTerminal(session, options) {
    return session.owned || session.launcher === 'codex-daemon' || !outsideCodexMayBeLive(session, options);
  }

  async sharedCodex(runtime) {
    if (!runtime?.codexSocket || !vscode.extensions?.getExtension('openai.chatgpt')) return false;
    try {
      const marker = path.join(path.dirname(runtime.codexSocket), `codex-sidebar-${process.pid}`);
      const info = await fs.stat(marker);
      if (info.mtimeMs < Date.now() - process.uptime() * 1000 - 1000) return false;
      const pid = Number(await fs.readFile(marker, 'utf8'));
      if (!Number.isSafeInteger(pid) || pid <= 0) return false;
      process.kill(pid, 0);
      return true;
    } catch {
      return false;
    }
  }

  async openManagedCodexSidebar(id, runtime) {
    if (await this.sharedCodex(runtime)) return this.codexSidebar(id);
    if (!this.configuredCodexSidebar(runtime)) return false;
    // In a newly opened project window, revealing the sidebar can start the configured bridge.
    await vscode.commands.executeCommand('chatgpt.openSidebar');
    for (let attempt = 0; attempt < 15; attempt++) {
      if (await this.sharedCodex(runtime)) return this.codexSidebar(id, false);
      await new Promise(resolve => setTimeout(resolve, 100));
    }
    return false;
  }

  configuredCodexSidebar(runtime) {
    return runtime.dataDir &&
      vscode.workspace.getConfiguration('chatgpt').get('cliExecutable') === path.join(runtime.dataDir, 'bin', 'codex-sidebar');
  }

  async codexSidebar(id, reveal = true) {
    const uri = vscode.Uri.parse(`${vscode.env.uriScheme}://openai.chatgpt/local/${encodeURIComponent(id)}`);
    if (reveal) await vscode.commands.executeCommand('chatgpt.openSidebar');
    await vscode.commands.executeCommand('vscode.open', await vscode.env.asExternalUri(uri));
    return true;
  }

  async codexTerminal(session, executable, options, endpoint) {
    const remote = session.owned || endpoint !== undefined;
    if (remote && !endpoint) throw new Error('The Codex App Server socket is unavailable.');
    if (options.planning) {
      if (!session.cwd || !path.isAbsolute(session.cwd) ||
          !await fs.stat(session.cwd).then(info => info.isDirectory(), () => false) ||
          !await fs.access(session.cwd, constants.X_OK).then(() => true, () => false)) {
        throw new Error(`The planning chat working directory is unavailable${session.cwd ? ` (${session.cwd})` : ''}.`);
      }
      if (!executable || !await fs.stat(executable).then(info => info.isFile(), () => false) ||
          !await fs.access(executable, constants.X_OK).then(() => true, () => false)) {
        throw new Error(`The configured Codex executable is unavailable${executable ? ` (${executable})` : ''}. Check Agent Dashboard settings.`);
      }
      if (remote && !await fs.stat(endpoint).then(info => info.isSocket(), () => false)) {
        throw new Error('The Codex App Server socket is unavailable.');
      }
    }
    const args = remote ? ['resume', '--remote', `unix://${endpoint}`, session.id] : ['resume', session.id];
    return this.terminal(session, executable, args, options.onLaunchFailure);
  }

  trust(run, runtime) {
    return this.terminal({ agent: 'claude', id: `trust:${run.id}`, cwd: run.worktree, title: 'Claude Code workspace trust' },
      runtime.claude, ['--permission-mode', 'manual']);
  }

  terminal(session, shellPath, shellArgs, onLaunchFailure, historyEnv) {
    const key = `${session.agent}:${session.id}`;
    let terminal = this.terminals.get(key);
    if (!terminal || terminal.exitStatus) {
      terminal = vscode.window.terminals?.find(candidate => {
        const launch = candidate.creationOptions;
        return !candidate.exitStatus && launch?.shellPath === shellPath && Array.isArray(launch.shellArgs) &&
          launch.shellArgs.length === shellArgs.length && launch.shellArgs.every((arg, index) => arg === shellArgs[index]);
      });
    }
    if (!terminal) {
      const env = session.agent === 'claude' ? {
        ...historyEnv,
        ANTHROPIC_API_KEY: null, ANTHROPIC_AUTH_TOKEN: null, ANTHROPIC_BASE_URL: null, CLAUDE_CODE_OAUTH_TOKEN: null,
        CLAUDE_CODE_USE_BEDROCK: null, CLAUDE_CODE_USE_VERTEX: null, CLAUDE_CODE_USE_FOUNDRY: null, CLAUDECODE: null
      } : { OPENAI_API_KEY: null, CODEX_API_KEY: null, OPENAI_BASE_URL: null };
      terminal = vscode.window.createTerminal({
        name: session.title || (session.agent === 'codex' ? 'Codex' : 'Claude Code'), shellPath, shellArgs,
        cwd: session.cwd || undefined, env, location: { viewColumn: vscode.ViewColumn.Beside, preserveFocus: false }
      });
      if (onLaunchFailure) this.planningLaunches.set(terminal, { started: Date.now(), failed: onLaunchFailure });
    }
    this.terminals.set(key, terminal);
    terminal.show();
    return true;
  }
}

module.exports = { Sessions };
