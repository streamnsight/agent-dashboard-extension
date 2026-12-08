'use strict';

const vscode = require('vscode');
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

class Sessions {
  constructor(context) {
    this.terminals = new Map();
    context.subscriptions.push(vscode.window.onDidCloseTerminal(terminal => {
      for (const [key, value] of this.terminals) {
        if (value === terminal) this.terminals.delete(key);
      }
    }));
  }

  async open(session, runtime, options = {}) {
    if (!session?.id) return false;
    const live = ['active', 'waiting'].includes(session.status);
    let cwd = session.cwd;
    if (options.planning) {
      const key = `${session.agent}:${session.id}`;
      const terminal = this.terminals.get(key) || vscode.window.terminals?.find(candidate => {
        const launch = candidate.creationOptions;
        return !candidate.exitStatus && session.agent === 'claude' && launch?.shellPath === runtime.claude &&
          launch.shellArgs?.[0] === '--session-id' && launch.shellArgs[1] === session.id;
      });
      if (terminal && !terminal.exitStatus) {
        terminal.show();
        return true;
      }
      if (cwd && session.launcher?.endsWith('-vscode')) {
        cwd = await fs.realpath(cwd).catch(() => cwd);
        if (live && !workspaceContains(cwd)) return false;
      }
    }
    if (session.agent === 'codex') {
      if (session.owned) {
        if (!options.terminal) {
          if (await this.sharedCodex(runtime)) {
            await options.watchCodex?.();
            return this.codexSidebar(session.id);
          }
          if (options.card) return false;
        }
        return this.terminal(session, runtime.codex, ['resume', '--remote', `unix://${runtime.codexSocket}`, session.id]);
      }
      if (!options.terminal && session.launcher === 'codex-vscode' && vscode.extensions?.getExtension('openai.chatgpt')) {
        return this.codexSidebar(session.id);
      }
      if (session.launcher === 'codex-daemon' && runtime.codexDaemonSocket) {
        const endpoint = await fs.realpath(runtime.codexDaemonSocket).catch(() => null);
        if (endpoint && await fs.stat(endpoint).then(info => info.isSocket(), () => false)) {
          return this.terminal(session, runtime.codex, ['resume', '--remote', `unix://${endpoint}`, session.id]);
        }
      }
      if (!options.terminal && session.launcher === 'codex-desktop') {
        const uri = vscode.Uri.parse(`codex://threads/${encodeURIComponent(session.id)}`);
        if (await vscode.env.openExternal(uri)) return true;
      }
      // Commencing a second client for an outside live Codex CLI thread can contend with the original.
      if (live) return false;
      if (options.terminal || ['done', 'failed', 'idle'].includes(session.status) || (options.planning && !session.fromHook)) {
        return this.terminal(session, runtime.codex, ['resume', session.id]);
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
      const native = !options.terminal && vscode.extensions.getExtension('anthropic.claude-code');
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
      return this.terminal(session, runtime.claude, ['--resume', session.id, '--permission-mode', 'manual']);
    }
    return false;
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

  async codexSidebar(id) {
    const uri = vscode.Uri.parse(`${vscode.env.uriScheme}://openai.chatgpt/local/${encodeURIComponent(id)}`);
    await vscode.commands.executeCommand('chatgpt.openSidebar');
    await vscode.commands.executeCommand('vscode.open', await vscode.env.asExternalUri(uri));
    return true;
  }

  trust(run, runtime) {
    return this.terminal({ agent: 'claude', id: `trust:${run.id}`, cwd: run.worktree, title: 'Claude Code workspace trust' },
      runtime.claude, ['--permission-mode', 'manual']);
  }

  terminal(session, shellPath, shellArgs) {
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
    }
    this.terminals.set(key, terminal);
    terminal.show();
    return true;
  }
}

module.exports = { Sessions };
