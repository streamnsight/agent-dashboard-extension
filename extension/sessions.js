// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

'use strict';

const vscode = require('vscode');
const { constants } = require('node:fs');
const fs = require('node:fs/promises');
const path = require('node:path');

function workspaceContains(directory) {
  return directory && vscode.workspace.workspaceFolders?.some(folder => {
    if (folder.uri.scheme !== 'file') return false;
    const relative = path.relative(folder.uri.fsPath, directory);
    return relative === '' || (!relative.startsWith(`..${path.sep}`) && relative !== '..' && !path.isAbsolute(relative));
  });
}

function supportsClaudeWorktreeLinks(version) {
  const parts = /^(\d+)\.(\d+)\.(\d+)$/.exec(version || '');
  if (!parts) return false;
  const [, major, minor, patch] = parts.map(Number);
  return major > 2 || (major === 2 && (minor > 1 || (minor === 1 && patch >= 300)));
}

function outsideCodexLive(session) {
  return ['active', 'waiting'].includes(session.status) || !!session.input?.question ||
    (session.fromHook && session.status === 'unknown');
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
    const live = session.agent === 'codex' ? outsideCodexLive(session) : ['active', 'waiting'].includes(session.status);
    let cwd = session.cwd;
    if (options.planning && !options.sidebar) {
      const key = `${session.agent}:${session.id}`;
      const terminal = this.terminals.get(key) || vscode.window.terminals?.find(candidate => {
        const launch = candidate.creationOptions;
        return !candidate.exitStatus && session.agent === 'claude' && launch?.shellPath === runtime.claude &&
          ['--session-id', '--resume'].includes(launch.shellArgs?.[0]) && launch.shellArgs[1] === session.id;
      });
      if (terminal && !terminal.exitStatus) {
        terminal.show();
        return true;
      }
    }
    if (session.launcher?.endsWith('-vscode') && (options.sidebar || (options.planning && cwd))) {
      cwd = cwd && await fs.realpath(cwd).catch(() => cwd);
      if (live && !workspaceContains(cwd)) return false;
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
      // Commencing a second client for an outside live Codex CLI thread can contend with the original.
      if (live || options.sidebar) return false;
      if (options.terminal || ['done', 'failed', 'idle'].includes(session.status) || (options.planning && !session.fromHook)) {
        return this.codexTerminal(session, runtime.codex, options);
      }
      return false;
    }
    if (session.agent === 'claude') {
      if (session.launcher === 'claude-new') {
        const args = ['--session-id', session.id, '--permission-mode', 'manual'];
        if (options.planningInstructions) args.push('--append-system-prompt', options.planningInstructions);
        return this.terminal(session, runtime.claude, args);
      }
      if (session.launcher === 'claude-background' && (session.managed || ['active', 'waiting'].includes(session.status))) {
        const jobId = session.token || session.id;
        return this.terminal({ ...session, id: jobId }, runtime.claude, ['attach', jobId]);
      }
      if (live && session.launcher !== 'claude-vscode') return false;
      // Claude can rebuild its system prompt after compaction or when snapshots are disabled.
      const planningGuide = !live && options.planning && session.planningGuidePending && options.planningInstructions;
      const native = !planningGuide && !options.terminal && vscode.extensions.getExtension('anthropic.claude-code');
      const saved = ['done', 'idle'].includes(session.status);
      const hasNativeId = /^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$/i.test(session.id);
      if (native && hasNativeId) {
        const inRelatedCheckout = saved && workspaceContains(options.projectPath) &&
          supportsClaudeWorktreeLinks(native.packageJSON.version);
        if (workspaceContains(cwd) || inRelatedCheckout) {
          if (saved && options.boardColumn && options.boardColumn === vscode.window.tabGroups.activeTabGroup.viewColumn) {
            const beside = options.boardColumn === vscode.ViewColumn.One ?
              'workbench.action.focusSecondEditorGroup' : 'workbench.action.focusFirstEditorGroup';
            await vscode.commands.executeCommand(beside);
          }
          const uri = vscode.Uri.parse(`${vscode.env.uriScheme}://anthropic.claude-code/open?session=${encodeURIComponent(session.id)}`);
          if (await vscode.env.openExternal(await vscode.env.asExternalUri(uri))) return true;
        }
      }
      if (live) return false;
      const args = ['--resume', session.id, '--permission-mode', 'manual'];
      if (planningGuide) args.push('--append-system-prompt', planningGuide);
      return this.terminal(session, runtime.claude, args);
    }
    return false;
  }

  canOpenCodexTerminal(session) {
    return session.owned || session.launcher === 'codex-daemon' || !outsideCodexLive(session);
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

  terminal(session, shellPath, shellArgs, onLaunchFailure) {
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
